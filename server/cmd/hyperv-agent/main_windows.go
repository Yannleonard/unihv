//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/hyperv"
)

const (
	serviceName = "UniHVHyperVAgent"
	configFile  = "agent.json"
)

var safeISOName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ ()+-]{0,159}\.iso$`)
var safeVMID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type enrollmentBundle struct {
	AgentID   string    `json:"agentId"`
	Token     string    `json:"token"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
	CACert    string    `json:"caCert"`
}

type enrollResponse struct {
	AgentID     string    `json:"agentId"`
	Certificate string    `json:"certificate"`
	CACert      string    `json:"caCert"`
	GatewayURL  string    `json:"gatewayUrl"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

type agentConfig struct {
	AgentID     string `json:"agentId"`
	GatewayURL  string `json:"gatewayUrl"`
	CACert      string `json:"caCert"`
	Certificate string `json:"certificate"`
	PrivateKey  string `json:"privateKey"`
}

type rpcRequest struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type windowsService struct{}

func main() {
	isService, err := svc.IsWindowsService()
	if err == nil && isService {
		if err := svc.Run(serviceName, windowsService{}); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) < 2 {
		fatal("usage: UniHV-HyperV-Agent.exe enroll <bundle.json> | install | uninstall | run")
	}
	switch strings.ToLower(os.Args[1]) {
	case "enroll":
		if len(os.Args) != 3 {
			fatal("usage: UniHV-HyperV-Agent.exe enroll <bundle.json>")
		}
		if err := enroll(os.Args[2]); err != nil {
			fatal(err.Error())
		}
	case "install":
		if err := installService(); err != nil {
			fatal(err.Error())
		}
	case "uninstall":
		if err := uninstallService(); err != nil {
			fatal(err.Error())
		}
	case "run":
		if err := runAgent(context.Background()); err != nil {
			fatal(err.Error())
		}
	default:
		fatal("unknown command")
	}
}

func (windowsService) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // ensure the run context is released on every exit path (go vet: context leak)
	done := make(chan error, 1)
	go func() { done <- runAgent(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case req := <-requests:
			switch req.Cmd {
			case svc.Interrogate:
				status <- req.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				<-done
				return false, 0
			}
		case err := <-done:
			if err != nil {
				return true, 1
			}
			return false, 0
		}
	}
}

func enroll(bundlePath string) error {
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		return err
	}
	var bundle enrollmentBundle
	if err := json.Unmarshal(data, &bundle); err != nil {
		return fmt.Errorf("invalid enrollment bundle: %w", err)
	}
	if bundle.Token == "" || bundle.URL == "" || bundle.CACert == "" || time.Now().After(bundle.ExpiresAt) {
		return fmt.Errorf("incomplete or expired enrollment bundle")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "UniHV Hyper-V Agent"},
	}, key)
	if err != nil {
		return err
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	body, _ := json.Marshal(map[string]string{"token": bundle.Token, "csr": string(csrPEM)})
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(bundle.CACert)) {
		return fmt.Errorf("invalid enrollment CA")
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: pool,
	}}}
	req, err := http.NewRequest(http.MethodPost, bundle.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("enrollment request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("enrollment denied (HTTP %d)", resp.StatusCode)
	}
	var result enrollResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	cfg := agentConfig{
		AgentID: result.AgentID, GatewayURL: result.GatewayURL, CACert: result.CACert,
		Certificate: result.Certificate,
		PrivateKey:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
	}
	if err := saveConfig(cfg); err != nil {
		return err
	}
	// The invitation contains the one-time secret and is no longer needed.
	if err := os.Remove(bundlePath); err != nil {
		return fmt.Errorf("enrolled, but failed to delete enrollment bundle: %w", err)
	}
	return nil
}

func runAgent(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	cert, err := tls.X509KeyPair([]byte(cfg.Certificate), []byte(cfg.PrivateKey))
	if err != nil {
		return fmt.Errorf("load client identity: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(cfg.CACert)) {
		return fmt.Errorf("invalid configured CA")
	}
	p, err := hyperv.NewLive(cfg.AgentID, "")
	if err != nil {
		return fmt.Errorf("connect local Hyper-V WMI: %w", err)
	}
	defer p.Close()
	if _, err := p.HealthCheck(ctx); err != nil {
		return fmt.Errorf("Hyper-V health check: %w", err)
	}

	backoff := time.Second
	for ctx.Err() == nil {
		err = connectAndServe(ctx, cfg, cert, pool, p)
		if ctx.Err() != nil {
			return nil
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	return nil
}

func connectAndServe(ctx context.Context, cfg agentConfig, cert tls.Certificate, pool *x509.CertPool, p vprovider.HypervisorProvider) error {
	gatewayURL, err := url.Parse(cfg.GatewayURL)
	if err != nil {
		return err
	}
	if gatewayURL.Scheme == "https" {
		gatewayURL.Scheme = "wss"
	}
	httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{cert},
	}}}
	conn, _, err := websocket.Dial(ctx, gatewayURL.String(), &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	var writeMu sync.Mutex
	write := func(writeCtx context.Context, value any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsjson.Write(writeCtx, conn, value)
	}
	if err := write(ctx, map[string]any{
		// 0.6.0: console.mouse takes a NORMALIZED position (x/y in 0..absMax) instead of
		// frame pixels, and expands it with the guest resolution from Msvm_VideoHead.
		// An older agent rejects the new params with a clear error rather than pointing
		// somewhere wrong, so a version skew is visible in the logs instead of silent.
		"type": "hello", "version": "0.6.0", "capabilities": []string{"inventory.read", "vm.power", "vm.create", "vm.delete", "iso.cache", "console.native"},
	}); err != nil {
		return err
	}
	if err := sendInventory(ctx, write, p); err != nil {
		return err
	}
	requestErrors := make(chan error, 1)
	go func() { requestErrors <- serveRequests(ctx, cfg, httpClient, conn, write, p) }()
	heartbeat := time.NewTicker(30 * time.Second)
	inventory := time.NewTicker(60 * time.Second)
	defer heartbeat.Stop()
	defer inventory.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-requestErrors:
			return err
		case <-heartbeat.C:
			writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := write(writeCtx, map[string]string{"type": "heartbeat"})
			cancel()
			if err != nil {
				return err
			}
		case <-inventory.C:
			if err := sendInventory(ctx, write, p); err != nil {
				return err
			}
		}
	}
}

func sendInventory(ctx context.Context, write func(context.Context, any) error, p vprovider.HypervisorProvider) error {
	queryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	hosts, err := p.ListHosts(queryCtx)
	if err != nil {
		return err
	}
	vms, err := p.ListVMs(queryCtx, vprovider.ListOptions{})
	if err != nil {
		return err
	}
	storage, err := p.ListStorage(queryCtx)
	if err != nil {
		return err
	}
	networks, err := p.ListNetworks(queryCtx)
	if err != nil {
		return err
	}
	return write(queryCtx, map[string]any{"type": "inventory", "hosts": hosts, "vms": vms, "storage": storage, "networks": networks})
}

func serveRequests(ctx context.Context, cfg agentConfig, httpClient *http.Client, conn *websocket.Conn, write func(context.Context, any) error, p vprovider.HypervisorProvider) error {
	for {
		var req rpcRequest
		if err := wsjson.Read(ctx, conn, &req); err != nil {
			return err
		}
		if req.Type != "request" || req.ID == "" {
			return errors.New("invalid gateway frame")
		}
		result, callErr := dispatchRequest(ctx, cfg, httpClient, p, req)
		response := map[string]any{"type": "response", "id": req.ID}
		if callErr != nil {
			response["error"] = callErr.Error()
		} else {
			response["result"] = result
		}
		writeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := write(writeCtx, response)
		cancel()
		if err != nil {
			return err
		}
		if callErr == nil && (req.Method == "vm.power" || req.Method == "vm.create" || req.Method == "vm.delete") {
			if err := sendInventory(ctx, write, p); err != nil {
				return fmt.Errorf("refresh inventory after %s: %w", req.Method, err)
			}
		}
	}
}

func dispatchRequest(ctx context.Context, cfg agentConfig, httpClient *http.Client, p vprovider.HypervisorProvider, req rpcRequest) (any, error) {
	switch req.Method {
	case "vm.power":
		var params struct {
			VMID string            `json:"vmId"`
			Op   vprovider.PowerOp `json:"op"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.VMID == "" || !params.Op.Valid() {
			return nil, errors.New("invalid vm.power parameters")
		}
		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		return p.PowerOp(callCtx, params.VMID, params.Op)
	case "vm.create":
		var spec vprovider.VMSpec
		if err := json.Unmarshal(req.Params, &spec); err != nil {
			return nil, errors.New("invalid vm.create specification")
		}
		if spec.ClusterID != "" {
			return nil, errors.New("clusters are not supported by this standalone Hyper-V agent")
		}
		if spec.HostID != "" {
			hosts, err := p.ListHosts(ctx)
			if err != nil {
				return nil, fmt.Errorf("verify target host: %w", err)
			}
			if len(hosts) != 1 || hosts[0].ID != spec.HostID {
				return nil, errors.New("the requested Hyper-V host does not match this agent")
			}
		}
		return createVMOnHost(ctx, p.ID(), spec)
	case "vm.delete":
		var params struct {
			VMID        string `json:"vmId"`
			Force       bool   `json:"force"`
			DeleteDisks bool   `json:"deleteDisks"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.VMID == "" {
			return nil, errors.New("invalid vm.delete parameters")
		}
		return deleteVMOnHost(ctx, p.ID(), params.VMID, params.Force, params.DeleteDisks)
	case "iso.cache":
		var params struct {
			StorageID string              `json:"storageId"`
			ISO       vprovider.SharedISO `json:"iso"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.StorageID == "" || params.ISO.ID == "" {
			return nil, errors.New("invalid iso.cache parameters")
		}
		return cacheSharedISO(ctx, cfg, httpClient, params.StorageID, params.ISO)
	case "console.frame":
		var params struct {
			VMID          string `json:"vmId"`
			Width, Height int
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || params.Width < 320 || params.Width > 1280 || params.Height < 240 || params.Height > 1024 {
			return nil, errors.New("invalid console.frame parameters")
		}
		var encoded struct {
			MIMEType string `json:"mimeType"`
			Width    int    `json:"width"`
			Height   int    `json:"height"`
			Data     string `json:"data"`
		}
		if err := runConsolePowerShell(ctx, hyperVConsoleFrameScript, params, &encoded); err != nil {
			return nil, err
		}
		data, err := base64.StdEncoding.DecodeString(encoded.Data)
		if err != nil || len(data) == 0 || len(data) > 1<<20 {
			return nil, errors.New("Hyper-V returned an invalid console frame")
		}
		return &vprovider.NativeConsoleFrame{MIMEType: encoded.MIMEType, Width: encoded.Width, Height: encoded.Height, Data: data}, nil
	case "console.key":
		var params struct {
			VMID    string `json:"vmId"`
			KeyCode uint32 `json:"keyCode"`
			Down    bool   `json:"down"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || params.KeyCode == 0 || params.KeyCode > 255 {
			return nil, errors.New("invalid console.key parameters")
		}
		return map[string]bool{"ok": true}, runConsolePowerShell(ctx, hyperVConsoleKeyScript, params, nil)
	case "console.mouse":
		// x/y are normalized to 0..absMax (device-independent absolute pointer space),
		// NOT frame pixels — the script expands them with the guest's real resolution.
		var params struct {
			VMID    string `json:"vmId"`
			X       int    `json:"x"`
			Y       int    `json:"y"`
			AbsMax  int    `json:"absMax"`
			Buttons uint8  `json:"buttons"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || params.Buttons > 7 {
			return nil, errors.New("invalid console.mouse parameters")
		}
		if params.AbsMax <= 0 || params.AbsMax > 65535 {
			return nil, errors.New("invalid console.mouse absolute range (gateway older than this agent?)")
		}
		if params.X < 0 || params.X > params.AbsMax || params.Y < 0 || params.Y > params.AbsMax {
			return nil, errors.New("console.mouse position out of the normalized range")
		}
		return map[string]bool{"ok": true}, runConsolePowerShell(ctx, hyperVConsoleMouseScript, params, nil)
	case "console.ctrl_alt_del":
		var params struct {
			VMID string `json:"vmId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) {
			return nil, errors.New("invalid console.ctrl_alt_del parameters")
		}
		return map[string]bool{"ok": true}, runConsolePowerShell(ctx, hyperVConsoleCtrlAltDelScript, params, nil)
	default:
		return nil, fmt.Errorf("unsupported RPC method %q", req.Method)
	}
}

func runConsolePowerShell(ctx context.Context, script string, input any, output any) error {
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return fmt.Errorf("native Hyper-V console failed: %s", message)
	}
	if output != nil {
		if err := json.Unmarshal(stdout.Bytes(), output); err != nil {
			return fmt.Errorf("decode native Hyper-V console response: %w", err)
		}
	}
	return nil
}

const hyperVConsoleFrameScript = `$ErrorActionPreference='Stop'
Add-Type -AssemblyName System.Drawing
$p=[Console]::In.ReadToEnd() | ConvertFrom-Json
$ns='root/virtualization/v2'
$vm=Get-CimInstance -Namespace $ns -ClassName Msvm_ComputerSystem -Filter ("Name='"+$p.vmId+"'") -ErrorAction Stop
if($null -eq $vm){throw 'VM not found'}
$setting=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_VirtualSystemSettingData -ErrorAction Stop | Where-Object {$_.VirtualSystemType -eq 'Microsoft:Hyper-V:System:Realized'} | Select-Object -First 1
if($null -eq $setting){throw 'realized VM settings unavailable'}
$svc=Get-CimInstance -Namespace $ns -ClassName Msvm_VirtualSystemManagementService -ErrorAction Stop | Select-Object -First 1
$w=[uint16]$p.width; $h=[uint16]$p.height
$result=Invoke-CimMethod -InputObject $svc -MethodName GetVirtualSystemThumbnailImage -Arguments @{TargetSystem=$setting;WidthPixels=$w;HeightPixels=$h} -ErrorAction Stop
if([uint32]$result.ReturnValue -ne 0){throw ('thumbnail WMI error '+$result.ReturnValue)}
$raw=[byte[]]$result.ImageData
if($raw.Length -ne ([int]$w*[int]$h*2)){throw 'invalid RGB565 framebuffer length'}
$bitmap=New-Object System.Drawing.Bitmap([int]$w,[int]$h,[System.Drawing.Imaging.PixelFormat]::Format16bppRgb565)
$rect=New-Object System.Drawing.Rectangle(0,0,[int]$w,[int]$h)
$bits=$bitmap.LockBits($rect,[System.Drawing.Imaging.ImageLockMode]::WriteOnly,[System.Drawing.Imaging.PixelFormat]::Format16bppRgb565)
try {
  $rowBytes=[int]$w*2
  for($y=0;$y -lt [int]$h;$y++){
    $dest=[IntPtr]::Add($bits.Scan0,$y*$bits.Stride)
    [Runtime.InteropServices.Marshal]::Copy($raw,$y*$rowBytes,$dest,$rowBytes)
  }
} finally {$bitmap.UnlockBits($bits)}
$stream=New-Object IO.MemoryStream
try {
  $bitmap.Save($stream,[System.Drawing.Imaging.ImageFormat]::Png)
  @{mimeType='image/png';width=[int]$w;height=[int]$h;data=[Convert]::ToBase64String($stream.ToArray())} | ConvertTo-Json -Compress
} finally {$stream.Dispose();$bitmap.Dispose()}`

const hyperVConsoleKeyScript = `$ErrorActionPreference='Stop'
$p=[Console]::In.ReadToEnd() | ConvertFrom-Json
$ns='root/virtualization/v2'
$vm=Get-CimInstance -Namespace $ns -ClassName Msvm_ComputerSystem -Filter ("Name='"+$p.vmId+"'") -ErrorAction Stop
$keyboard=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_Keyboard -ErrorAction Stop | Select-Object -First 1
if($null -eq $keyboard){throw 'virtual keyboard unavailable'}
$method=if([bool]$p.down){'PressKey'}else{'ReleaseKey'}
$r=Invoke-CimMethod -InputObject $keyboard -MethodName $method -Arguments @{keyCode=[uint32]$p.keyCode} -ErrorAction Stop
if([uint32]$r.ReturnValue -ne 0){throw ('keyboard WMI error '+$r.ReturnValue)}`

// hyperVConsoleMouseScript expects x/y normalized to 0..$p.absMax (the gateway sends
// them that way: the console frame is a SCALED thumbnail, so its pixels are not a
// pointer position). Msvm_SyntheticMouse.SetAbsolutePosition documents its arguments
// as "the new position of the mouse cursor, IN PIXELS", so the normalized position is
// expanded here using the guest's CURRENT resolution from Msvm_VideoHead.
const hyperVConsoleMouseScript = `$ErrorActionPreference='Stop'
$p=[Console]::In.ReadToEnd() | ConvertFrom-Json
$ns='root/virtualization/v2'
$vm=Get-CimInstance -Namespace $ns -ClassName Msvm_ComputerSystem -Filter ("Name='"+$p.vmId+"'") -ErrorAction Stop
$mouse=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_SyntheticMouse -ErrorAction Stop | Select-Object -First 1
if($null -eq $mouse){throw 'synthetic mouse unavailable'}
$head=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_VideoHead -ErrorAction SilentlyContinue | Select-Object -First 1
if($null -eq $head){$head=Get-CimInstance -Namespace $ns -ClassName Msvm_VideoHead -Filter ("SystemName='"+$p.vmId+"'") -ErrorAction SilentlyContinue | Select-Object -First 1}
if($null -eq $head -or [uint32]$head.CurrentHorizontalResolution -eq 0 -or [uint32]$head.CurrentVerticalResolution -eq 0){throw 'guest video resolution unavailable (the VM may be off or have no display head)'}
$absMax=[int]$p.absMax
if($absMax -le 0){throw 'invalid absolute pointer range'}
$sw=[int]$head.CurrentHorizontalResolution; $sh=[int]$head.CurrentVerticalResolution
$px=[int][Math]::Round(([int]$p.x*($sw-1))/$absMax); $py=[int][Math]::Round(([int]$p.y*($sh-1))/$absMax)
$r=Invoke-CimMethod -InputObject $mouse -MethodName SetAbsolutePosition -Arguments @{horizontalPosition=[int]$px;verticalPosition=[int]$py} -ErrorAction Stop
if([uint32]$r.ReturnValue -ne 0){throw ('mouse position WMI error '+$r.ReturnValue)}
for($i=1;$i -le 3;$i++){
  $down=(([int]$p.buttons -band (1 -shl ($i-1))) -ne 0)
  $r=Invoke-CimMethod -InputObject $mouse -MethodName SetButtonState -Arguments @{buttonIndex=[uint32]$i;isDown=$down} -ErrorAction Stop
  if([uint32]$r.ReturnValue -ne 0){throw ('mouse button WMI error '+$r.ReturnValue)}
}`

const hyperVConsoleCtrlAltDelScript = `$ErrorActionPreference='Stop'
$p=[Console]::In.ReadToEnd() | ConvertFrom-Json
$ns='root/virtualization/v2'
$vm=Get-CimInstance -Namespace $ns -ClassName Msvm_ComputerSystem -Filter ("Name='"+$p.vmId+"'") -ErrorAction Stop
$keyboard=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_Keyboard -ErrorAction Stop | Select-Object -First 1
if($null -eq $keyboard){throw 'virtual keyboard unavailable'}
$r=Invoke-CimMethod -InputObject $keyboard -MethodName TypeCtrlAltDel -ErrorAction Stop
if([uint32]$r.ReturnValue -ne 0){throw ('Ctrl+Alt+Del WMI error '+$r.ReturnValue)}`

func cacheSharedISO(ctx context.Context, cfg agentConfig, httpClient *http.Client, storageID string, iso vprovider.SharedISO) (*vprovider.Volume, error) {
	if storageID != "local-1" || !safeISOName.MatchString(iso.Name) || iso.SizeBytes <= 0 || len(iso.SHA256) != 64 {
		return nil, errors.New("invalid shared ISO metadata or destination storage")
	}
	base, err := url.Parse(cfg.GatewayURL)
	if err != nil {
		return nil, err
	}
	base.Path, base.RawQuery, base.Fragment = "/agent/isos/"+url.PathEscape(iso.ID), "", ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download shared ISO: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download shared ISO: gateway returned HTTP %d", resp.StatusCode)
	}
	rootBytes, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "(Get-VMHost -ErrorAction Stop).VirtualHardDiskPath").Output()
	if err != nil {
		return nil, fmt.Errorf("resolve Hyper-V storage: %w", err)
	}
	dir := filepath.Join(strings.TrimSpace(string(rootBytes)), "ISO Library")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create ISO cache: %w", err)
	}
	finalPath := filepath.Join(dir, strings.ToLower(iso.SHA256[:12])+"-"+iso.Name)
	if existing, err := os.Open(finalPath); err == nil {
		h := sha256.New()
		n, copyErr := io.Copy(h, existing)
		_ = existing.Close()
		if copyErr == nil && n == iso.SizeBytes && hex.EncodeToString(h.Sum(nil)) == strings.ToLower(iso.SHA256) {
			return &vprovider.Volume{ID: finalPath, Name: iso.Name, StorageID: storageID, Format: vprovider.DiskRaw, CapacityGB: float64(n) / (1024 * 1024 * 1024), AllocGB: float64(n) / (1024 * 1024 * 1024), IsISO: true, Path: finalPath}, nil
		}
	}
	tmp, err := os.CreateTemp(dir, ".iso-*.part")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, iso.SizeBytes+1))
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil || n != iso.SizeBytes || hex.EncodeToString(h.Sum(nil)) != strings.ToLower(iso.SHA256) {
		return nil, errors.New("shared ISO size or SHA-256 verification failed")
	}
	_ = os.Remove(finalPath)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return nil, fmt.Errorf("commit shared ISO: %w", err)
	}
	gb := float64(n) / (1024 * 1024 * 1024)
	return &vprovider.Volume{ID: finalPath, Name: iso.Name, StorageID: storageID, Format: vprovider.DiskRaw, CapacityGB: gb, AllocGB: gb, IsISO: true, Path: finalPath}, nil
}

// deleteVMOnHost is deliberately identity-based and accepts no paths or script
// text from the gateway. Disk paths are discovered locally from Hyper-V and a
// disk is removed only when no other registered VM references it.
func deleteVMOnHost(ctx context.Context, providerID, vmID string, force, deleteDisks bool) (*vprovider.Task, error) {
	payload, err := json.Marshal(map[string]any{"vmId": vmID, "force": force, "deleteDisks": deleteDisks})
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", hyperVDeleteScript)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return nil, fmt.Errorf("Hyper-V deletion failed: %s", message)
	}
	var result struct {
		ID           string   `json:"id"`
		DeletedDisks []string `json:"deletedDisks"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &result); err != nil || result.ID == "" {
		return nil, errors.New("Hyper-V deletion returned no authoritative VM identity")
	}
	now := time.Now().UTC()
	message := "VM removed and absence verified on Hyper-V"
	if len(result.DeletedDisks) > 0 {
		message = fmt.Sprintf("VM and %d unshared disk(s) removed and verified on Hyper-V", len(result.DeletedDisks))
	}
	return &vprovider.Task{ID: store.NewUUID(), Kind: "deleteVM", ProviderID: providerID, EntityID: result.ID,
		State: vprovider.TaskSucceeded, Progress: 100, Message: message,
		StartedAt: now, UpdatedAt: now, FinishedAt: now}, nil
}

// createVMOnHost is a fixed, typed provisioning operation. The caller supplies
// only a VMSpec; no script or command text crosses the mTLS RPC boundary. The
// local script uses signed Windows Hyper-V cmdlets and rolls back every artifact
// it created if any mandatory step fails.
func createVMOnHost(ctx context.Context, providerID string, spec vprovider.VMSpec) (*vprovider.Task, error) {
	if spec.Name == "" || spec.VCPUs < 1 || spec.VCPUs > 256 || spec.MemoryMB < 512 || spec.MemoryMB > 24*1024*1024 {
		return nil, errors.New("invalid name, CPU, or memory specification")
	}
	if len(spec.Disks) == 0 {
		return nil, errors.New("at least one VHDX disk is required")
	}
	if spec.CloudInit != nil || spec.Sysprep != nil || spec.CPU != nil || spec.IsTemplate || spec.GuestOS != "" || len(spec.Labels) > 0 {
		return nil, errors.New("guest customization, CPU topology, templates, guest OS metadata, and labels are not supported by this Hyper-V agent version")
	}
	for _, disk := range spec.Disks {
		if disk.QoS != nil || disk.Discard {
			return nil, errors.New("disk QoS and discard are not supported by this Hyper-V agent version")
		}
		if disk.Provisioning != "" && disk.Provisioning != "thin" && disk.Provisioning != "thick" {
			return nil, errors.New("disk provisioning must be thin or thick")
		}
	}
	for _, nic := range spec.NICs {
		if nic.Model != "" {
			return nil, errors.New("custom NIC models are not supported by Hyper-V")
		}
	}
	payload, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", hyperVCreateScript)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return nil, fmt.Errorf("Hyper-V provisioning failed: %s", message)
	}
	var result struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &result); err != nil || result.ID == "" {
		return nil, errors.New("Hyper-V created the VM but returned no authoritative VM identity")
	}
	now := time.Now().UTC()
	return &vprovider.Task{ID: store.NewUUID(), Kind: "createVM", ProviderID: providerID, EntityID: result.ID,
		State: vprovider.TaskSucceeded, Progress: 100, Message: "VM provisioned and verified on Hyper-V",
		StartedAt: now, UpdatedAt: now, FinishedAt: now}, nil
}

const hyperVCreateScript = `$ErrorActionPreference='Stop'
$spec=[Console]::In.ReadToEnd() | ConvertFrom-Json
$createdDisks=New-Object System.Collections.Generic.List[string]
$vm=$null
try {
	if($spec.name -notmatch '^[A-Za-z0-9][A-Za-z0-9._ -]{0,63}$'){ throw 'VM name must contain 1-64 safe characters' }
	if(Get-VM -Name $spec.name -ErrorAction SilentlyContinue){ throw "A VM named '$($spec.name)' already exists" }
	$generation=if($spec.firmware -eq 'bios' -and -not $spec.secureBoot -and -not $spec.tpm){1}else{2}
	$memory=[uint64]$spec.memoryMb * 1MB
	$vm=New-VM -Name $spec.name -Generation $generation -MemoryStartupBytes $memory -NoVHD -ErrorAction Stop
	Set-VMProcessor -VMName $spec.name -Count ([int]$spec.vcpus) -ErrorAction Stop
	Set-VMMemory -VMName $spec.name -DynamicMemoryEnabled $false -StartupBytes $memory -ErrorAction Stop

	$root=(Get-VMHost -ErrorAction Stop).VirtualHardDiskPath
	$vmDir=Join-Path $root $spec.name
	New-Item -ItemType Directory -Path $vmDir -Force -ErrorAction Stop | Out-Null
	$index=0
	foreach($disk in @($spec.disks)){
		if($disk.storageId -and $disk.storageId -ne 'local-1'){ throw "Unsupported Hyper-V storage '$($disk.storageId)'" }
		if($disk.format -and $disk.format -ne 'vhdx'){ throw 'Hyper-V provisioning supports VHDX disks only' }
		if([double]$disk.capacityGb -lt 1 -or [double]$disk.capacityGb -gt 65536){ throw 'Disk capacity must be between 1 GB and 64 TB' }
		if($disk.sourcePath){
			if(-not (Test-Path -LiteralPath $disk.sourcePath -PathType Leaf)){ throw "Source VHDX not found: $($disk.sourcePath)" }
			Add-VMHardDiskDrive -VMName $spec.name -Path $disk.sourcePath -ErrorAction Stop
		} else {
			$path=Join-Path $vmDir ("disk-{0}.vhdx" -f $index)
			$size=[uint64]([double]$disk.capacityGb * 1GB)
			if($disk.provisioning -eq 'thick'){ New-VHD -Path $path -SizeBytes $size -Fixed -ErrorAction Stop | Out-Null }
			else { New-VHD -Path $path -SizeBytes $size -Dynamic -ErrorAction Stop | Out-Null }
			$createdDisks.Add($path)
			Add-VMHardDiskDrive -VMName $spec.name -Path $path -ErrorAction Stop
		}
		$index++
	}

	foreach($nic in @($spec.nics)){
		$switch=Get-VMSwitch -ErrorAction Stop | Where-Object { $_.Id.Guid -eq $nic.networkId -or $_.Name -eq $nic.networkId } | Select-Object -First 1
		if(-not $switch){ throw "Virtual switch not found: $($nic.networkId)" }
		Add-VMNetworkAdapter -VMName $spec.name -SwitchName $switch.Name -ErrorAction Stop | Out-Null
		if($nic.mac){ Set-VMNetworkAdapter -VMName $spec.name -StaticMacAddress ($nic.mac -replace '[:-]','') -ErrorAction Stop }
	}
	if($spec.bootIso){
		if(-not (Test-Path -LiteralPath $spec.bootIso -PathType Leaf)){ throw "Boot ISO not found: $($spec.bootIso)" }
		Add-VMDvdDrive -VMName $spec.name -Path $spec.bootIso -ErrorAction Stop | Out-Null
	}
	if($spec.secureBoot){ Set-VMFirmware -VMName $spec.name -EnableSecureBoot On -ErrorAction Stop }
	if($spec.tpm){
		Set-VMKeyProtector -VMName $spec.name -NewLocalKeyProtector -ErrorAction Stop
		Enable-VMTPM -VMName $spec.name -ErrorAction Stop
	}
	$verified=Get-VM -Name $spec.name -ErrorAction Stop
	if([int]$verified.ProcessorCount -ne [int]$spec.vcpus){ throw 'vCPU verification failed' }
	if([uint64]$verified.MemoryStartup -ne $memory){ throw 'memory verification failed' }
	[PSCustomObject]@{id=[string]$verified.VMId.Guid;name=[string]$verified.Name} | ConvertTo-Json -Compress
} catch {
	if($vm){ Remove-VM -Name $spec.name -Force -ErrorAction SilentlyContinue }
	foreach($path in $createdDisks){ Remove-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue }
	[Console]::Error.WriteLine($_.Exception.Message)
	exit 1
}`

const hyperVDeleteScript = `$ErrorActionPreference='Stop'
$request=[Console]::In.ReadToEnd() | ConvertFrom-Json
try {
	$id=[guid]::Empty
	if(-not [guid]::TryParse([string]$request.vmId,[ref]$id)){ throw 'VM identity must be a Hyper-V GUID' }
	$vm=Get-VM -Id $id -ErrorAction SilentlyContinue
	if(-not $vm){ throw "VM '$id' was not found" }
	if($request.deleteDisks -and @(Get-VMSnapshot -VM $vm -ErrorAction Stop).Count -gt 0){
		throw 'Remove checkpoints before deleting VM disks'
	}
	$diskPaths=@(Get-VMHardDiskDrive -VM $vm -ErrorAction Stop | ForEach-Object { $_.Path } | Where-Object { $_ } | Select-Object -Unique)
	if($vm.State -ne 'Off'){
		if(-not $request.force){ throw 'VM is running; enable force removal to power it off first' }
		Stop-VM -VM $vm -TurnOff -Force -ErrorAction Stop
	}
	$shared=New-Object System.Collections.Generic.List[string]
	if($request.deleteDisks){
		foreach($path in $diskPaths){
			$extension=[IO.Path]::GetExtension($path)
			if($extension -notin @('.vhd','.vhdx','.avhd','.avhdx')){ throw "Refusing to delete unsupported disk type: $path" }
			$otherReference=Get-VM -ErrorAction Stop | Where-Object { $_.VMId -ne $id } | Get-VMHardDiskDrive -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $path } | Select-Object -First 1
			if($otherReference){ $shared.Add($path) }
		}
		if($shared.Count -gt 0){ throw "Refusing to delete disk(s) referenced by another VM: $($shared -join ', ')" }
	}
	Remove-VM -VM $vm -Force -ErrorAction Stop
	if(Get-VM -Id $id -ErrorAction SilentlyContinue){ throw 'VM deletion verification failed' }
	$deleted=New-Object System.Collections.Generic.List[string]
	if($request.deleteDisks){
		foreach($path in $diskPaths){
			if(Test-Path -LiteralPath $path -PathType Leaf){ Remove-Item -LiteralPath $path -Force -ErrorAction Stop }
			if(Test-Path -LiteralPath $path){ throw "Disk deletion verification failed: $path" }
			$deleted.Add($path)
		}
	}
	[PSCustomObject]@{id=[string]$id;deletedDisks=@($deleted)} | ConvertTo-Json -Compress
} catch {
	[Console]::Error.WriteLine($_.Exception.Message)
	exit 1
}`

func installService() error {
	if _, err := loadConfig(); err != nil {
		return fmt.Errorf("enroll before installing: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.CreateService(serviceName, exe, mgr.Config{
		DisplayName: "UniHV Hyper-V Agent", Description: "Outbound mTLS agent for local Hyper-V management", StartType: mgr.StartAutomatic,
	})
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Start()
}

func uninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return err
	}
	defer s.Close()
	_, _ = s.Control(svc.Stop)
	return s.Delete()
}

func configPath() (string, error) {
	base := os.Getenv("ProgramData")
	if base == "" {
		return "", errors.New("ProgramData is not defined")
	}
	return filepath.Join(base, "UniHV", "Agent", configFile), nil
}

func saveConfig(cfg agentConfig) error {
	path, err := configPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := protectDirectory(dir); err != nil {
		return fmt.Errorf("secure agent directory: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func loadConfig() (agentConfig, error) {
	path, err := configPath()
	if err != nil {
		return agentConfig{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return agentConfig{}, err
	}
	var cfg agentConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return agentConfig{}, err
	}
	if cfg.AgentID == "" || cfg.GatewayURL == "" || cfg.CACert == "" || cfg.Certificate == "" || cfg.PrivateKey == "" {
		return agentConfig{}, errors.New("incomplete agent configuration")
	}
	return cfg, nil
}

func protectDirectory(path string) error {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
}

func fatal(message string) {
	fmt.Fprintln(os.Stderr, message)
	os.Exit(1)
}
