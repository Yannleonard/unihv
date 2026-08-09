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

// maxInventoryFrameBytes is the largest inventory frame this agent will put on the
// wire. It MUST stay at or below the gateway's WebSocket read limit (maxAgentFrame,
// server/internal/agentgateway/gateway.go), because a frame ABOVE that limit is not
// rejected with an error: it makes the gateway's read fail, and the whole session is
// dropped. A host with more VMs than one frame could carry therefore reconnected,
// pushed, and was dropped again, forever, with nothing anywhere naming the size as
// the cause. The 64 KiB of headroom absorbs the difference between the payload
// measured here and the bytes the WebSocket layer actually frames.
const maxInventoryFrameBytes = (8 << 20) - (64 << 10)

// maxGatewayFrameBytes caps what the agent will READ from the gateway. RPC requests
// are small typed structures (the largest is a VMSpec), so this stays deliberately
// tighter than what the agent may send: this process runs as SYSTEM on a customer
// host, and the size of what it is willing to buffer for a peer is part of that.
const maxGatewayFrameBytes = 1 << 20

// maxConsoleFrameBytes bounds ONE console framebuffer PNG. The frame leaves this agent
// base64-encoded inside a JSON response, so it has to stay clear of the gateway's 8 MiB
// WebSocket read limit (maxAgentFrame, server/internal/agentgateway/gateway.go) AFTER the
// ~4/3 base64 expansion: 4 MiB of PNG is roughly 5.4 MiB on the wire. An oversized frame
// is not a rendering glitch — it makes the gateway's read fail and drops the whole
// session, the same trap maxInventoryFrameBytes exists for.
//
// Over the cap the frame is REFUSED with its real size in the message. It is never
// truncated: half a PNG decodes to nothing, and a partially decoded screen would be a
// picture of something that is not on that screen.
const maxConsoleFrameBytes = 4 << 20

// consoleCallTimeout is the deadline put on one console operation. The server side asks
// for a frame with a 15 s deadline and for input with 10 s
// (server/internal/vprovider/hypervagent/provider.go), so a console call that has not
// finished by then has already lost its caller.
//
// It is a deadline the PROVIDER must observe, not a guarantee this agent can enforce:
// hyperv's liveBackend.withCOM (server/internal/vprovider/hyperv/live_windows.go) runs
// the SWbem call synchronously and never looks at ctx, so a wedged WMI call is bounded
// by WMI, not by this value. Saying otherwise here would be a comment that lies.
const consoleCallTimeout = 12 * time.Second

var safeISOName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ ()+-]{0,159}\.iso$`)
var safeVMID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// safeSnapshotName bounds a checkpoint name. No parameter of any script in this file
// is ever concatenated into command text — the scripts are compile-time constants and
// every value crosses as JSON on stdin, then travels as a cmdlet ARGUMENT — so this is
// a shape contract rather than an escaping mechanism: a checkpoint the operator cannot
// find again in Hyper-V Manager is worse than a refused request.
var safeSnapshotName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ ()+-]{0,99}$`)

// safeSwitchName bounds a virtual-switch ElementName, under the same rule.
var safeSwitchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ ()+-]{0,63}$`)

// safeNodeName bounds a host / cluster-node identifier: a NetBIOS or DNS label, which
// is what MSCluster_Node.Name and the agent's own host id are. These do reach a WQL
// filter inside the provider (which escapes them); this refuses the shapes that are
// obviously not a hostname before they get there.
var safeNodeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)

// zeroGUID is what Hyper-V reports for "no parent checkpoint" when the property is a
// non-nullable Guid; an empty string is what it reports when the property is nullable.
// Both mean the same thing, and neither is a real parent id.
const zeroGUID = "00000000-0000-0000-0000-000000000000"

// --- RPC error codes -------------------------------------------------------
//
// These are the MACHINE-READABLE classifications the gateway maps onto typed
// vprovider sentinels (agentErrorSentinel, server/internal/agentgateway/gateway.go),
// which is what makes an agent refusal reach the operator as 404 / 409 / 422 / 405 /
// 503 carrying the agent's own sentence, instead of the blanket
// "An internal error occurred." 500 that used to swallow every diagnostic coming off
// the customer host. The gateway treats a code it does not know as UNCLASSIFIED (it
// does not fall back to text), so these strings must match its table exactly.
const (
	codeNotFound    = "not_found"
	codeConflict    = "conflict"
	codeInvalidSpec = "invalid_spec"
	codeUnsupported = "unsupported"
	codeUnavailable = "unavailable"
)

// rpcError is a failure this agent can classify ITSELF, with the code travelling
// alongside the message. Errors that cannot be classified here stay plain errors:
// the gateway then applies its documented message-text table, which is deliberately
// conservative. Inventing a code for an unknown failure would turn "something went
// wrong on the host" into a confident, wrong HTTP status.
type rpcError struct {
	code    string
	message string
}

func (e *rpcError) Error() string { return e.message }

// rpcInvalidParams and rpcUnsupported are the two classifications this Go code can
// make on its own: a request whose parameters this agent refuses, and an operation
// this agent version genuinely does not perform. not_found and conflict are produced
// by the host itself, inside the checkpoint scripts, which are the only place that
// knows whether an object exists or is in the wrong state (see psEnvelope).
func rpcInvalidParams(message string) error {
	return &rpcError{code: codeInvalidSpec, message: message}
}
func rpcUnsupported(message string) error { return &rpcError{code: codeUnsupported, message: message} }

// agentErrorCode resolves the code to put in a response frame. It knows two sources
// of truth and no heuristics: an rpcError this file built, and the vprovider
// sentinels the LOCAL Hyper-V provider returns (p.GetMetrics, p.GetVM, p.NodeState,
// CreateNetwork/DeleteNetwork all answer with ErrNotFound / ErrUnsupported /
// ErrInvalidSpec / ErrConflict). Anything else returns "" on purpose.
func agentErrorCode(err error) string {
	var typed *rpcError
	if errors.As(err, &typed) {
		return normalizeRPCCode(typed.code)
	}
	switch {
	case errors.Is(err, vprovider.ErrNotFound):
		return codeNotFound
	case errors.Is(err, vprovider.ErrConflict):
		return codeConflict
	case errors.Is(err, vprovider.ErrInvalidSpec):
		return codeInvalidSpec
	case errors.Is(err, vprovider.ErrUnsupported):
		return codeUnsupported
	}
	return ""
}

// normalizeRPCCode keeps only the codes the gateway models. A value it does not know
// becomes "" so the gateway falls back to its message table instead of dropping an
// unrecognized classification on the floor — which is what would happen to a typo in
// one of the local PowerShell scripts.
func normalizeRPCCode(code string) string {
	lowered := strings.ToLower(strings.TrimSpace(code))
	switch lowered {
	case codeNotFound, codeConflict, codeInvalidSpec, codeUnsupported, codeUnavailable:
		return lowered
	}
	return ""
}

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

	// ONE type assertion for the whole process. hyperv.NewLive returns the COM/WMI
	// backed Provider, and on the windows build that Provider implements
	// vprovider.NativeConsoleProvider directly
	// (server/internal/vprovider/hyperv/live_windows_console.go): the framebuffer is
	// Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage, the keys are
	// Msvm_Keyboard.PressKey / ReleaseKey / TypeCtrlAltDel, and the pointer is
	// Msvm_SyntheticMouse.SetAbsolutePosition / SetButtonState — the SAME WMI calls the
	// console used to reach by spawning powershell.exe once per frame and TWICE per
	// keystroke (press and release are separate RPCs).
	//
	// Measured on the customer's Windows Server 2022 host, VM "W2022": the WMI work is
	// 135 ms for a 1024x768 thumbnail and 43 ms for a key press+release, while starting
	// an EMPTY powershell.exe costs 536 ms and 657 ms once System.Drawing is loaded. The
	// spawn, not Hyper-V, was the "1 to 2 seconds for a keystroke to show" the operator
	// reported; it is gone from this path.
	var provider vprovider.HypervisorProvider = p
	console, _ := provider.(vprovider.NativeConsoleProvider)

	backoff := time.Second
	for ctx.Err() == nil {
		err = connectAndServe(ctx, cfg, cert, pool, provider, console)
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

func connectAndServe(ctx context.Context, cfg agentConfig, cert tls.Certificate, pool *x509.CertPool, p vprovider.HypervisorProvider, console vprovider.NativeConsoleProvider) error {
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
	conn.SetReadLimit(maxGatewayFrameBytes)
	var writeMu sync.Mutex
	write := func(writeCtx context.Context, value any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsjson.Write(writeCtx, conn, value)
	}
	// console.native is advertised only when the local provider really exposes the
	// native console. It always does on this build (live_windows_console.go asserts the
	// interface at compile time), but deriving the token from the same assertion the
	// handlers use means the agent can never claim a console it would then refuse.
	capabilities := []string{
		"inventory.read", "vm.power", "vm.create", "vm.delete", "iso.cache",
		"metrics", "vm.snapshot", "network.write", "cluster.read",
	}
	if console != nil {
		capabilities = append(capabilities, "console.native")
	}
	if err := write(ctx, map[string]any{
		// 0.8.0 runs the console IN THIS PROCESS: console.frame / console.key /
		// console.mouse / console.ctrl_alt_del call the local provider's
		// NativeConsole* methods (direct COM/WMI) instead of spawning powershell.exe
		// per operation, and the request loop no longer serializes them behind
		// inventory reads or a multi-minute checkpoint. The wire protocol is
		// UNCHANGED — same methods, same params, same error codes — so an older
		// gateway keeps working and this is a pure latency change.
		//
		// 0.7.0 adds the RPCs whose absence left the customer host's VM page empty:
		//   metrics       -> metrics.get, the REAL Win32_PerfFormattedData_HyperV_*
		//                    counters this process can already read locally
		//   inventory.read-> now also serves vm.get, an ON-DEMAND Msvm_ComputerSystem
		//                    read with Raw, instead of a lookup in the 60 s push
		//   vm.snapshot   -> snapshot.list/create/revert/delete (real checkpoints)
		//   network.write -> net.create/net.delete (Msvm_VirtualEthernetSwitch...)
		//   cluster.read  -> cluster.list/node.state (MSCluster_Cluster/_Node)
		// It also puts a machine-readable "code" on error responses, so a refusal from
		// this host reaches the operator as 404/409/422/405 instead of a blanket 500.
		//
		// 0.6.0: console.mouse takes a NORMALIZED position (x/y in 0..absMax) instead of
		// frame pixels, and expands it with the guest resolution from Msvm_VideoHead.
		// An older agent rejects the new params with a clear error rather than pointing
		// somewhere wrong, so a version skew is visible in the logs instead of silent.
		"type": "hello", "version": "0.8.0",
		"capabilities": capabilities,
	}); err != nil {
		return err
	}
	if err := sendInventory(ctx, write, p); err != nil {
		return err
	}
	requestErrors := make(chan error, 1)
	go func() { requestErrors <- serveRequests(ctx, cfg, httpClient, conn, write, p, console) }()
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
	// Marshal ONCE and measure before writing. An oversized frame does not come back
	// as an error: it kills the gateway's read and the session with it (see
	// maxInventoryFrameBytes). Truncating the list to fit would be worse still — the
	// VMs left out would be indistinguishable from VMs that no longer exist — so the
	// agent reports the overflow and keeps the session, which leaves every RPC (power,
	// console, metrics, checkpoints) working while the inventory is unavailable.
	payload, err := json.Marshal(map[string]any{"type": "inventory", "hosts": hosts, "vms": vms, "storage": storage, "networks": networks})
	if err != nil {
		return err
	}
	if len(payload) > maxInventoryFrameBytes {
		return write(queryCtx, map[string]any{
			"type": "inventory_error",
			"code": codeUnavailable,
			"error": fmt.Sprintf("this host's inventory serializes to %d bytes, over the %d bytes one agent frame can carry (%d host(s), %d VM(s), %d storage pool(s), %d network(s)); the server has no inventory for this agent until the frame budget is raised on BOTH sides or the inventory is paginated",
				len(payload), maxInventoryFrameBytes, len(hosts), len(vms), len(storage), len(networks)),
		})
	}
	// json.RawMessage is re-emitted verbatim, so the frame that was measured is the
	// frame that is sent — no second marshal that could differ from the checked one.
	return write(queryCtx, json.RawMessage(payload))
}

// serveRequests reads RPC requests off the mTLS session and hands each one to a lane
// (see dispatcher). It only READS: every answer is written by the worker that ran the
// operation, or, for a request no lane could accept, by this loop itself.
//
// Nothing here waits for a hypervisor call any more. That is the whole point: this loop
// used to run each request inline, so a 135 ms framebuffer grab sat in front of the next
// keystroke and a checkpoint (minutes) stopped the socket from being read at all.
func serveRequests(ctx context.Context, cfg agentConfig, httpClient *http.Client, conn *websocket.Conn, write func(context.Context, any) error, p vprovider.HypervisorProvider, console vprovider.NativeConsoleProvider) error {
	// A failure of the ANSWER path — the socket broke while responding, or the
	// post-mutation inventory refresh failed — used to end the session by returning from
	// this loop, because the loop was the thing doing the writing. It still ends the
	// session: the first such failure is recorded and the connection is closed, which
	// makes the read below fail, and the recorded cause is returned instead of the bare
	// EOF that closing produces.
	var failOnce sync.Once
	failure := make(chan error, 1)
	fail := func(err error) {
		failOnce.Do(func() {
			failure <- err
			_ = conn.CloseNow()
		})
	}

	respond := func(req rpcRequest, result any, callErr error) {
		response := map[string]any{"type": "response", "id": req.ID}
		if callErr != nil {
			response["error"] = callErr.Error()
			// The code is what lets the server answer 404/409/422/405 with THIS
			// message instead of a generic 500. An empty code is a legitimate answer
			// (agentErrorCode classifies nothing it cannot prove); the gateway then
			// applies its own documented message-text table.
			if code := agentErrorCode(callErr); code != "" {
				response["code"] = code
			}
		} else {
			response["result"] = result
		}
		writeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := write(writeCtx, response)
		cancel()
		if err != nil {
			fail(err)
		}
	}

	d := newDispatcher(func(req rpcRequest) {
		result, callErr := dispatchRequest(ctx, cfg, httpClient, p, console, req)
		respond(req, result, callErr)
		if callErr == nil && mutatesInventory(req.Method) {
			if err := sendInventory(ctx, write, p); err != nil {
				fail(fmt.Errorf("refresh inventory after %s: %w", req.Method, err))
			}
		}
	})
	defer d.stop()

	for {
		var req rpcRequest
		if err := wsjson.Read(ctx, conn, &req); err != nil {
			select {
			case reason := <-failure:
				return reason
			default:
			}
			return err
		}
		if req.Type != "request" || req.ID == "" {
			return errors.New("invalid gateway frame")
		}
		if !d.submit(req) {
			// The lane is full, so this request was NOT attempted, and the answer says
			// exactly that. Blocking here instead would put the head-of-line stall back.
			//
			// It carries NO code on purpose. codeUnavailable is the tempting one, but the
			// gateway maps it to ErrAgentDisconnected and the API then replaces the text
			// with "The Hyper-V agent for this provider is disconnected" (see
			// agentUnavailableMessage in server/internal/api/vm.go) — which would be
			// false: the agent is connected and answering, it is saturated. Uncoded, the
			// gateway falls back to its message table, finds no match, and the operator
			// gets a logged failure rather than a confident wrong diagnosis.
			respond(req, nil, fmt.Errorf("this Hyper-V agent already has the maximum number of %s operations queued; the request was not attempted", laneName(req.Method)))
		}
	}
}

// --- request dispatch lanes -------------------------------------------------
//
// WHY LANES AND NOT ONE POOL. Out-of-order answers are safe: the gateway correlates a
// response purely by its request id — Gateway.Call registers session.pending[id] and
// handleConnect routes each "response" frame to that id's channel
// (server/internal/agentgateway/gateway.go) — and the agent's writer is mutex-protected,
// so several workers may answer concurrently. What is NOT safe is running console INPUT
// concurrently: a key press and its release are two separate RPCs, and applying the
// release first would leave the guest with a key held down forever.
//
// Hence three lanes, each with a fixed and small number of workers, because "concurrent"
// on a customer host running as SYSTEM has to stay a number one can name:
//
//	input   1 worker  — console.key / console.mouse / console.ctrl_alt_del, kept strictly
//	                    in arrival order for the press/release reason above.
//	frame   2 workers — console.frame, so the PNG encoding of one frame (which happens
//	                    OUTSIDE the provider's COM lock) overlaps the WMI grab of the next.
//	general 4 workers — everything else: inventory reads, power, create/delete, snapshots,
//	                    ISO cache, cluster reads. These are the multi-second to
//	                    multi-minute operations the console must never queue behind.
//
// The lanes decide who waits behind whom, not how much runs at once inside Hyper-V: the
// COM/WMI calls still serialize on liveBackend.withCOM's single mutex
// (server/internal/vprovider/hyperv/live_windows.go), so a keystroke can still wait for
// an inventory read to leave WMI. What it no longer waits for is a PowerShell child
// process, a frame's PNG encoding, or the socket read loop.
const (
	consoleInputWorkers = 1
	consoleFrameWorkers = 2
	generalWorkers      = 4

	// Queue depths. They are sized so that reaching them means something pathological
	// (a flood, or a wedged WMI call holding a lane), not ordinary load: the server
	// keeps at most ONE console input and ONE frame request in flight per console
	// session (server/internal/api/console.go serveNativeConsole runs one input
	// dispatcher and one capture loop per socket), and operator-driven RPCs arrive one
	// at a time.
	consoleInputQueue = 64
	consoleFrameQueue = 32
	generalQueue      = 32
)

type dispatcher struct {
	input    chan rpcRequest
	frame    chan rpcRequest
	general  chan rpcRequest
	done     chan struct{}
	wg       sync.WaitGroup
	stopOnce sync.Once
}

// newDispatcher starts every lane's workers. handle runs on a worker goroutine and must
// not return until it has answered the request it was given.
func newDispatcher(handle func(rpcRequest)) *dispatcher {
	d := &dispatcher{
		input:   make(chan rpcRequest, consoleInputQueue),
		frame:   make(chan rpcRequest, consoleFrameQueue),
		general: make(chan rpcRequest, generalQueue),
		done:    make(chan struct{}),
	}
	start := func(queue chan rpcRequest, workers int) {
		for i := 0; i < workers; i++ {
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				for {
					// done is checked FIRST on every iteration, so a stopped lane does
					// not work through its backlog: once the session is over the answer
					// can no longer be delivered, and running the operation would only
					// touch the host on behalf of a caller that is gone. (A request
					// already picked up by the second select when done closes still runs
					// to completion — it was accepted while the session was live.)
					select {
					case <-d.done:
						return
					default:
					}
					select {
					case <-d.done:
						return
					case req := <-queue:
						handle(req)
					}
				}
			}()
		}
	}
	start(d.input, consoleInputWorkers)
	start(d.frame, consoleFrameWorkers)
	start(d.general, generalWorkers)
	return d
}

// laneFor routes a method to its lane. An unknown method goes to the general lane and
// is refused there by dispatchRequest, which is where every other unsupported method is
// refused too.
func (d *dispatcher) laneFor(method string) chan rpcRequest {
	switch method {
	case "console.key", "console.mouse", "console.ctrl_alt_del":
		return d.input
	case "console.frame":
		return d.frame
	}
	return d.general
}

// laneName names a lane for the refusal message, so a saturated agent tells the operator
// WHICH kind of work is backed up.
func laneName(method string) string {
	switch method {
	case "console.key", "console.mouse", "console.ctrl_alt_del":
		return "console input"
	case "console.frame":
		return "console frame"
	}
	return "concurrent"
}

// submit queues req on its lane, or reports false when that lane is full. It never
// blocks: the caller is the socket read loop.
func (d *dispatcher) submit(req rpcRequest) bool {
	select {
	case d.laneFor(req.Method) <- req:
		return true
	default:
		return false
	}
}

// stop ends the lanes and waits for the operations already running, so no worker
// outlives serveRequests and the worker counts above are the real bound.
//
// An operation in flight is NOT interrupted: it is bounded by its own timeout (up to 5
// minutes for a checkpoint, seconds for a console call), and killing a half-applied host
// mutation because the control socket dropped would be worse than letting it finish.
// connectAndServe can still return through its heartbeat before this wait completes,
// exactly as it could before this change, so a reconnecting agent may briefly overlap
// one previous set of workers — bounded by the same constants.
func (d *dispatcher) stop() {
	d.stopOnce.Do(func() { close(d.done) })
	d.wg.Wait()
}

// mutatesInventory reports whether a SUCCESSFUL call changed something the pushed
// inventory describes, so the agent can refresh it at once instead of leaving the
// server's view wrong for up to 60 s. Checkpoint writes count: VM.SnapshotCount
// travels in the inventory frame, and a revert also changes the VM's power state.
// Switch writes change the network list. Reads (vm.get, metrics.get, snapshot.list,
// cluster.list, node.state) and console input change nothing in it.
func mutatesInventory(method string) bool {
	switch method {
	case "vm.power", "vm.create", "vm.delete",
		"snapshot.create", "snapshot.revert", "snapshot.delete",
		"net.create", "net.delete":
		return true
	}
	return false
}

func dispatchRequest(ctx context.Context, cfg agentConfig, httpClient *http.Client, p vprovider.HypervisorProvider, console vprovider.NativeConsoleProvider, req rpcRequest) (any, error) {
	switch req.Method {
	case "vm.power":
		var params struct {
			VMID string            `json:"vmId"`
			Op   vprovider.PowerOp `json:"op"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.VMID == "" || !params.Op.Valid() {
			return nil, rpcInvalidParams("invalid vm.power parameters")
		}
		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		return p.PowerOp(callCtx, params.VMID, params.Op)
	case "vm.create":
		var spec vprovider.VMSpec
		if err := json.Unmarshal(req.Params, &spec); err != nil {
			return nil, rpcInvalidParams("invalid vm.create specification")
		}
		if spec.ClusterID != "" {
			return nil, rpcUnsupported("clusters are not supported by this standalone Hyper-V agent")
		}
		if spec.HostID != "" {
			hosts, err := p.ListHosts(ctx)
			if err != nil {
				return nil, fmt.Errorf("verify target host: %w", err)
			}
			if len(hosts) != 1 || hosts[0].ID != spec.HostID {
				return nil, rpcInvalidParams("the requested Hyper-V host does not match this agent")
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
			return nil, rpcInvalidParams("invalid vm.delete parameters")
		}
		return deleteVMOnHost(ctx, p.ID(), params.VMID, params.Force, params.DeleteDisks)
	case "iso.cache":
		var params struct {
			StorageID string              `json:"storageId"`
			ISO       vprovider.SharedISO `json:"iso"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.StorageID == "" || params.ISO.ID == "" {
			return nil, rpcInvalidParams("invalid iso.cache parameters")
		}
		return cacheSharedISO(ctx, cfg, httpClient, params.StorageID, params.ISO)
	case "console.frame":
		// Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage, in THIS
		// process. The provider strips the 4-byte big-endian length prefix Hyper-V puts
		// ahead of the RGB565 pixels and encodes the PNG itself, so the base64 hop
		// through a powershell.exe child (657 ms of pure process start, per the
		// measurement in runAgent) is gone.
		var params struct {
			VMID          string `json:"vmId"`
			Width, Height int
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || params.Width < 320 || params.Width > 1280 || params.Height < 240 || params.Height > 1024 {
			return nil, rpcInvalidParams("invalid console.frame parameters")
		}
		if console == nil {
			return nil, errNoNativeConsole()
		}
		callCtx, cancel := context.WithTimeout(ctx, consoleCallTimeout)
		defer cancel()
		frame, err := console.NativeConsoleFrame(callCtx, params.VMID, params.Width, params.Height)
		if err != nil {
			return nil, err
		}
		// A frame with no pixels is not a frame. It is reported as a failure rather than
		// forwarded, because an empty image would render as a blank screen — a picture of
		// a guest that may well be showing something.
		if frame == nil || len(frame.Data) == 0 {
			return nil, errors.New("Hyper-V returned an empty console frame")
		}
		if len(frame.Data) > maxConsoleFrameBytes {
			return nil, fmt.Errorf("this console frame encodes to %d bytes, over the %d bytes one agent frame may carry; ask for a smaller console size", len(frame.Data), maxConsoleFrameBytes)
		}
		return frame, nil
	case "console.key":
		// Msvm_Keyboard.PressKey / ReleaseKey. Press and release arrive as two RPCs and
		// are executed in arrival order by the single console-input worker (see the lane
		// comment above): running them concurrently could apply the release first and
		// leave the guest with the key held down.
		var params struct {
			VMID    string `json:"vmId"`
			KeyCode uint32 `json:"keyCode"`
			Down    bool   `json:"down"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || params.KeyCode == 0 || params.KeyCode > 255 {
			return nil, rpcInvalidParams("invalid console.key parameters")
		}
		if console == nil {
			return nil, errNoNativeConsole()
		}
		callCtx, cancel := context.WithTimeout(ctx, consoleCallTimeout)
		defer cancel()
		if err := console.NativeConsoleKey(callCtx, params.VMID, params.KeyCode, params.Down); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	case "console.mouse":
		// x/y are normalized to 0..absMax (device-independent absolute pointer space),
		// NOT frame pixels. The provider expands them with the guest's real resolution
		// from Msvm_VideoHead before calling Msvm_SyntheticMouse.SetAbsolutePosition,
		// which documents its arguments as guest-screen PIXELS.
		var params struct {
			VMID    string `json:"vmId"`
			X       int    `json:"x"`
			Y       int    `json:"y"`
			AbsMax  int    `json:"absMax"`
			Buttons uint8  `json:"buttons"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || params.Buttons > 7 {
			return nil, rpcInvalidParams("invalid console.mouse parameters")
		}
		if params.AbsMax <= 0 || params.AbsMax > 65535 {
			return nil, rpcInvalidParams("invalid console.mouse absolute range (gateway older than this agent?)")
		}
		if params.X < 0 || params.X > params.AbsMax || params.Y < 0 || params.Y > params.AbsMax {
			return nil, rpcInvalidParams("console.mouse position out of the normalized range")
		}
		if console == nil {
			return nil, errNoNativeConsole()
		}
		callCtx, cancel := context.WithTimeout(ctx, consoleCallTimeout)
		defer cancel()
		// The RPC carries the CALLER's range in absMax; the provider's contract fixes it
		// at vprovider.NativeConsoleAbsMax. They are the same value today (the server
		// side sends that constant, see hypervagent.Provider.NativeConsoleMouse), but
		// they are two independent definitions, so convert instead of assuming: a
		// silently mismatched range would move the pointer somewhere the operator did
		// not click, which is worse than a refusal.
		x := scaleToNativeAbsMax(params.X, params.AbsMax)
		y := scaleToNativeAbsMax(params.Y, params.AbsMax)
		if err := console.NativeConsoleMouse(callCtx, params.VMID, x, y, params.Buttons); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	case "console.ctrl_alt_del":
		// Msvm_Keyboard.TypeCtrlAltDel — the one sequence a synthetic keyboard cannot
		// build out of individual key events.
		var params struct {
			VMID string `json:"vmId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) {
			return nil, rpcInvalidParams("invalid console.ctrl_alt_del parameters")
		}
		if console == nil {
			return nil, errNoNativeConsole()
		}
		callCtx, cancel := context.WithTimeout(ctx, consoleCallTimeout)
		defer cancel()
		if err := console.NativeConsoleCtrlAltDel(callCtx, params.VMID); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil

	case "vm.get":
		// ON-DEMAND read of ONE VM. The local provider's GetVM issues a targeted
		// "SELECT ... FROM Msvm_ComputerSystem WHERE Name='<guid>'" against
		// root\virtualization\v2 — it is NOT a lookup in the 60 s inventory push, which
		// is why the Inspect tab was empty even for a VM the list already showed.
		//
		// VMDetail.Raw is the provider's Msvm_ComputerSystem projection, built from the
		// fields that query actually returned. Those values are real; the object is not
		// the verbatim WMI instance, and this comment says so rather than letting the
		// panel imply a raw WMI dump.
		var params struct {
			VMID string `json:"vmId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) {
			return nil, rpcInvalidParams("invalid vm.get parameters")
		}
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return p.GetVM(callCtx, params.VMID)

	case "metrics.get":
		// REAL Hyper-V performance counters. The provider this agent constructs is
		// hyperv.NewLive, i.e. the COM/WMI build, whose metrics backend reads these
		// four root\cimv2 classes (names quoted EXACTLY as the code queries them,
		// live_windows_metrics.go:120,139,150,164 — note the doubled HyperV_HyperV_,
		// which is what the WMI provider actually registers):
		//
		//	Win32_PerfFormattedData_HyperV_HyperV_Hypervisor_Virtual_Processor (PercentGuestRunTime)
		//	Win32_PerfFormattedData_HyperV_HyperV_VM_Memory                    (PhysicalMemory)
		//	Win32_PerfFormattedData_HyperV_HyperV_Virtual_Network_Adapter
		//	Win32_PerfFormattedData_HyperV_HyperV_Virtual_Storage_Device
		//
		// These four names are still UNVERIFIED against a real host — the reading is
		// plan wave V2, item 10. Getting one wrong is not silent: perfQuery returning
		// nothing yields zero samples, never a fabricated idle load.
		//
		// Two outcomes are deliberately NOT samples: a VM that is not running yields
		// ZERO samples (never a fabricated idle load), and an unreachable root\cimv2
		// yields ErrUnsupported, which leaves here as code "unsupported".
		//
		// The window is validated and forwarded, but it narrows nothing today: the
		// FORMATTED perf counters are instantaneous, so the answer is at most ONE
		// sample stamped "now". Stating that here is cheaper than letting a reader
		// assume a history this host does not keep.
		var params struct {
			EntityID    string `json:"entityId"`
			SinceUnix   int64  `json:"sinceUnix"`
			StepSeconds int    `json:"stepSeconds"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeMetricEntity(params.EntityID) {
			return nil, rpcInvalidParams("invalid metrics.get parameters")
		}
		if params.StepSeconds < 0 || params.StepSeconds > 86400 {
			return nil, rpcInvalidParams("metrics.get step must be between 0 and 86400 seconds")
		}
		window := vprovider.MetricWindow{StepSecond: params.StepSeconds}
		if params.SinceUnix != 0 {
			// A start in the future cannot select any real sample; refuse it instead
			// of answering with a "now" sample that sits outside the asked window.
			// The 5-minute tolerance absorbs clock skew between server and host.
			if params.SinceUnix < 0 || params.SinceUnix > time.Now().Add(5*time.Minute).Unix() {
				return nil, rpcInvalidParams("metrics.get start time is out of range")
			}
			window.Since = time.Unix(params.SinceUnix, 0).UTC()
		}
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return p.GetMetrics(callCtx, params.EntityID, window)

	case "snapshot.list":
		var params struct {
			VMID string `json:"vmId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) {
			return nil, rpcInvalidParams("invalid snapshot.list parameters")
		}
		return listSnapshotsOnHost(ctx, params.VMID)

	case "snapshot.create":
		var params struct {
			VMID        string `json:"vmId"`
			Name        string `json:"name"`
			Description string `json:"description"`
			Memory      bool   `json:"memory"`
			Quiesce     bool   `json:"quiesce"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || !safeSnapshotName.MatchString(params.Name) {
			return nil, rpcInvalidParams("invalid snapshot.create parameters")
		}
		// Refusals, not silent drops. Accepting these fields and ignoring them would
		// report a checkpoint that has none of the properties that were asked for.
		if strings.TrimSpace(params.Description) != "" {
			return nil, rpcUnsupported("checkpoint descriptions are not supported by this Hyper-V agent version: Hyper-V ships no cmdlet that writes a checkpoint's Notes")
		}
		if params.Memory || params.Quiesce {
			return nil, rpcUnsupported("per-checkpoint memory and quiesce flags are not supported by this Hyper-V agent version: whether a Hyper-V checkpoint captures guest memory or uses VSS follows the VM's CheckpointType (Standard vs Production) and its power state, not the caller's request")
		}
		return createSnapshotOnHost(ctx, p.ID(), params.VMID, params.Name)

	case "snapshot.revert":
		var params struct {
			VMID       string `json:"vmId"`
			SnapshotID string `json:"snapshotId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || !safeVMID.MatchString(params.SnapshotID) {
			return nil, rpcInvalidParams("invalid snapshot.revert parameters")
		}
		return revertSnapshotOnHost(ctx, p.ID(), params.VMID, params.SnapshotID)

	case "snapshot.delete":
		var params struct {
			VMID       string `json:"vmId"`
			SnapshotID string `json:"snapshotId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeVMID.MatchString(params.VMID) || !safeVMID.MatchString(params.SnapshotID) {
			return nil, rpcInvalidParams("invalid snapshot.delete parameters")
		}
		return deleteSnapshotOnHost(ctx, p.ID(), params.VMID, params.SnapshotID)

	case "net.create":
		// Msvm_VirtualEthernetSwitchManagementService.DefineSystem, reached through the
		// LOCAL provider (hyperv/live_windows.go createSwitch), which checks the WMI
		// ReturnValue and resolves the created switch's real GUID.
		//
		// The spec is filtered hard on the way in, because that DefineSystem call
		// creates a switch with NO port connections — which is a PRIVATE switch. It
		// binds no physical NIC (external), adds no host vNIC (internal), configures no
		// NAT and tags no VLAN. Accepting those requests and quietly producing a private
		// switch is exactly the plausible lie this agent must not tell, so each one is
		// refused by name.
		var spec vprovider.NetworkSpec
		if json.Unmarshal(req.Params, &spec) != nil {
			return nil, rpcInvalidParams("invalid net.create specification")
		}
		spec.Name = strings.TrimSpace(spec.Name)
		if !safeSwitchName.MatchString(spec.Name) {
			return nil, rpcInvalidParams("virtual switch name must be 1-64 safe characters")
		}
		switch strings.ToLower(strings.TrimSpace(spec.Type)) {
		case "", "private", "isolated":
			// The only switch this agent can actually build. The value is rewritten to
			// the one that describes the result, so nothing downstream records a switch
			// kind the host does not have; the provider's create path derives no
			// behaviour from it either way.
			spec.Type = "private"
		default:
			return nil, rpcUnsupported(fmt.Sprintf("virtual switches of type %q are not supported by this Hyper-V agent version: it can only define a switch with no port connections, i.e. a private switch", spec.Type))
		}
		if spec.VLAN != 0 || strings.TrimSpace(spec.CIDR) != "" || strings.TrimSpace(spec.Bridge) != "" {
			return nil, rpcUnsupported("VLAN tagging, managed subnets and physical-NIC binding are not supported by this Hyper-V agent version")
		}
		if spec.HostID != "" && !isLocalMachine(spec.HostID) {
			return nil, rpcInvalidParams(fmt.Sprintf("virtual switch host %q is not the host this agent runs on", spec.HostID))
		}
		writer, ok := p.(vprovider.NetworkWriter)
		if !ok {
			return nil, rpcUnsupported("this Hyper-V agent build cannot create virtual switches")
		}
		callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		return writer.CreateNetwork(callCtx, spec)

	case "net.delete":
		// Msvm_VirtualEthernetSwitchManagementService.DestroySystem, again through the
		// local provider: it validates the ReturnValue and polls until the switch object
		// is really gone before reporting success.
		var params struct {
			NetworkID string `json:"networkId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeSwitchRef(params.NetworkID) {
			return nil, rpcInvalidParams("invalid net.delete parameters")
		}
		writer, ok := p.(vprovider.NetworkWriter)
		if !ok {
			return nil, rpcUnsupported("this Hyper-V agent build cannot delete virtual switches")
		}
		callCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		return writer.DeleteNetwork(callCtx, params.NetworkID)

	case "cluster.list":
		// MSCluster_Cluster + MSCluster_Node via the local provider. A host WITHOUT the
		// Failover Clustering feature has no root\MSCluster namespace and answers with
		// an EMPTY list: the provider synthesizes no single-node cluster, and neither
		// does this handler.
		callCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		clusters, err := p.ListClusters(callCtx)
		if err != nil {
			return nil, err
		}
		if clusters == nil {
			clusters = []vprovider.Cluster{}
		}
		return clusters, nil

	case "node.state":
		// MSCluster_Node state for a cluster member. On a standalone host the only
		// node is the machine this agent runs on, and the provider reports it Up —
		// which is a claim the answer itself substantiates: this reply was produced by
		// a process running on that node.
		var params struct {
			NodeID string `json:"nodeId"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !safeNodeName.MatchString(params.NodeID) {
			return nil, rpcInvalidParams("invalid node.state parameters")
		}
		callCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		return p.NodeState(callCtx, params.NodeID)

	default:
		return nil, rpcUnsupported(fmt.Sprintf("unsupported RPC method %q", req.Method))
	}
}

// errNoNativeConsole is what every console RPC answers when this agent's local provider
// does not expose the native console. It cannot happen with the provider hyperv.NewLive
// returns on this build — live_windows_console.go asserts the interface at compile time
// — and the hello frame does not advertise console.native in that case either. It exists
// so a future provider change degrades into a 405 the operator can read instead of a nil
// dereference in the middle of a customer's console session.
func errNoNativeConsole() error {
	return rpcUnsupported("this Hyper-V agent's local provider exposes no native console (the Msvm_* framebuffer and input path)")
}

// scaleToNativeAbsMax converts a pointer coordinate expressed in 0..absMax into the
// 0..vprovider.NativeConsoleAbsMax range the NativeConsoleProvider contract fixes.
// Rounds to nearest so both endpoints land exactly on 0 and NativeConsoleAbsMax; the
// arithmetic is int64 because value*65535 overflows a 32-bit int. The caller has already
// bounded value to 0..absMax and absMax to 1..65535; the clamp is what keeps this
// function correct on its own rather than only in that one call site.
func scaleToNativeAbsMax(value, absMax int) int {
	if absMax == vprovider.NativeConsoleAbsMax {
		return value
	}
	scaled := (int64(value)*int64(vprovider.NativeConsoleAbsMax) + int64(absMax)/2) / int64(absMax)
	if scaled < 0 {
		return 0
	}
	if scaled > vprovider.NativeConsoleAbsMax {
		return vprovider.NativeConsoleAbsMax
	}
	return int(scaled)
}

// safeMetricEntity accepts the two identifier shapes GetMetrics can resolve: a VM
// GUID (Msvm_ComputerSystem.Name) or a host/node name. Anything else is refused
// before it reaches the provider's WQL builder.
func safeMetricEntity(id string) bool {
	return safeVMID.MatchString(id) || safeNodeName.MatchString(id)
}

// safeSwitchRef accepts what DestroySystem resolves a switch by: its Name (a GUID)
// or its ElementName (the display name).
func safeSwitchRef(id string) bool {
	return safeVMID.MatchString(id) || safeSwitchName.MatchString(id)
}

// isLocalMachine reports whether id names the Windows machine this agent runs on. A
// virtual switch is defined through the LOCAL WMI namespace, so it can only ever
// appear on this node; accepting another node's id would report a switch as created
// somewhere it does not exist. The comparison tolerates the FQDN/short-name
// difference between what the caller read in the inventory and what Windows reports
// here, and fails CLOSED when the machine name cannot be read at all.
func isLocalMachine(id string) bool {
	local, err := os.Hostname()
	if err != nil || strings.TrimSpace(local) == "" {
		return false
	}
	shortOf := func(s string) string {
		s = strings.TrimSpace(s)
		if i := strings.Index(s, "."); i > 0 {
			return s[:i]
		}
		return s
	}
	return strings.EqualFold(shortOf(id), shortOf(local))
}

// --- checkpoints (Hyper-V snapshots) ---------------------------------------
//
// WHY THIS IS NOT A PROXY TO THE IN-PROCESS PROVIDER. hyperv.Provider.Snapshot and
// RevertSnapshot cannot be forwarded as they stand: the backend calls
// Msvm_VirtualSystemSnapshotService.CreateSnapshot with the affected system passed as
// a VT_DISPATCH object — the very marshalling the console code in the same package
// documents as rejected by WMI — throws the ReturnValue away, polls no
// Msvm_ConcreteJob, and then reports a task that always says "succeeded" with an id
// (checkpoint-N) that no checkpoint on the host bears. Proxying that would have
// turned a fabricated success into a fabricated success delivered over mTLS.
//
// These handlers therefore drive the host directly, in the same style as the agent's
// vm.create / vm.delete: signed Hyper-V cmdlets, which are SYNCHRONOUS (they wait for
// the underlying job and throw on failure under $ErrorActionPreference='Stop'), plus
// an explicit post-condition check against Get-VMSnapshot before anything is called a
// success, plus the REAL checkpoint GUID in the answer.
//
// The scripts also classify their own failures. Only the host knows whether the VM was
// missing (not_found), whether a checkpoint of that name already exists or checkpoints
// are disabled on the VM (conflict), or whether Hyper-V refused for a reason this agent
// does not model (no code — the gateway then applies its own message table).

// psEnvelope is the fixed answer shape of the checkpoint scripts. Unlike the older
// scripts, which signal failure only through a non-zero exit and free text on stderr,
// these always print one JSON object and exit 0 for outcomes they can classify.
type psEnvelope struct {
	OK      bool            `json:"ok"`
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Result  json.RawMessage `json:"result"`
}

// psSnapshot is one Get-VMSnapshot row as the list script emits it.
type psSnapshot struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ParentID    string `json:"parentId"`
	CreatedUnix int64  `json:"createdUnix"`
	IsCurrent   bool   `json:"isCurrent"`
}

// runHyperVPowerShell runs one of the fixed local scripts with the request as JSON on
// stdin and decodes its envelope. NOTHING from the gateway is concatenated into the
// script text: the script is a compile-time constant, every value crosses as JSON, and
// no script is ever accepted over the RPC channel.
//
// A script that exits non-zero (PowerShell itself failed, the Hyper-V module is absent,
// the process hit the deadline) produces an UNCODED error carrying stderr. That is the
// honest outcome: the classification would have to be guessed from opaque text here,
// and the gateway already has a documented, conservative table for that case.
func runHyperVPowerShell(ctx context.Context, script string, input any, timeout time.Duration, result any) error {
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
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
		return fmt.Errorf("Hyper-V command failed: %s", message)
	}
	var envelope psEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &envelope); err != nil {
		return fmt.Errorf("Hyper-V returned an undecodable response: %w", err)
	}
	if !envelope.OK {
		message := strings.TrimSpace(envelope.Message)
		if message == "" {
			message = "Hyper-V refused the operation without a message"
		}
		return &rpcError{code: normalizeRPCCode(envelope.Code), message: message}
	}
	if result != nil && len(bytes.TrimSpace(envelope.Result)) > 0 && string(bytes.TrimSpace(envelope.Result)) != "null" {
		if err := json.Unmarshal(envelope.Result, result); err != nil {
			return fmt.Errorf("decode Hyper-V response: %w", err)
		}
	}
	return nil
}

// listSnapshotsOnHost returns the VM's REAL checkpoints, read with Get-VMSnapshot.
//
// It is not a proxy to the in-process listSnapshots either, for a smaller but equally
// disqualifying reason: that one returns nil both when the VM has no checkpoints and
// when the WMI query failed, so a broken read is served as "no checkpoints", and it
// never fills ParentID or IsCurrent.
func listSnapshotsOnHost(ctx context.Context, vmID string) ([]vprovider.Snapshot, error) {
	var raw json.RawMessage
	if err := runHyperVPowerShell(ctx, hyperVSnapshotListScript, map[string]any{"vmId": vmID}, 45*time.Second, &raw); err != nil {
		return nil, err
	}
	items, err := decodePSSnapshots(raw)
	if err != nil {
		return nil, err
	}
	out := make([]vprovider.Snapshot, 0, len(items))
	for _, item := range items {
		id := normalizeSnapshotRef(item.ID)
		if id == "" {
			return nil, errors.New("Hyper-V listed a checkpoint without an identity")
		}
		snapshot := vprovider.Snapshot{
			ID:        id,
			VMID:      vmID,
			Name:      item.Name,
			ParentID:  normalizeSnapshotRef(item.ParentID),
			IsCurrent: item.IsCurrent,
			// HasMemory stays false for EVERY checkpoint, and that is a known gap
			// rather than a measurement: whether a Hyper-V checkpoint captured guest
			// memory follows the VM's CheckpointType (Standard captures it when the VM
			// is running, Production never does) and Get-VMSnapshot exposes no property
			// this agent can read to decide it truthfully. Answering true would be a
			// guess about whether a restore brings the VM back running.
		}
		if item.CreatedUnix > 0 {
			snapshot.CreatedAt = time.Unix(item.CreatedUnix, 0).UTC()
		}
		out = append(out, snapshot)
	}
	return out, nil
}

// decodePSSnapshots turns the script's result field into rows.
//
// Windows PowerShell 5.1 keeps a NESTED array an array whatever its length (measured:
// zero checkpoints serialize as [], one as a one-element array), so the array branch is
// the normal path. The single-object and null branches exist because ConvertTo-Json's
// documented unwrapping of a single-element array is a real behaviour of that cmdlet at
// the top of a pipeline, and if it ever applied to this field the failure would be
// silent: one checkpoint would decode as "this VM has no checkpoints". Accepting the
// other shape costs four lines; guessing wrong costs the operator a checkpoint.
func decodePSSnapshots(raw json.RawMessage) ([]psSnapshot, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	var many []psSnapshot
	if err := json.Unmarshal(trimmed, &many); err == nil {
		return many, nil
	}
	var one psSnapshot
	if err := json.Unmarshal(trimmed, &one); err != nil {
		return nil, fmt.Errorf("decode Hyper-V checkpoint list: %w", err)
	}
	return []psSnapshot{one}, nil
}

// normalizeSnapshotRef turns Hyper-V's two spellings of "no checkpoint" (empty and
// the all-zero GUID) into one empty string, so an absent parent is never published as
// a reference to a checkpoint that does not exist.
func normalizeSnapshotRef(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.EqualFold(id, zeroGUID) {
		return ""
	}
	return id
}

// createSnapshotOnHost takes a checkpoint and returns a task carrying the REAL
// checkpoint GUID Hyper-V assigned, verified present before the task is called done.
func createSnapshotOnHost(ctx context.Context, providerID, vmID, name string) (*vprovider.Task, error) {
	var created struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := runHyperVPowerShell(ctx, hyperVSnapshotCreateScript, map[string]any{"vmId": vmID, "name": name}, 5*time.Minute, &created); err != nil {
		return nil, err
	}
	if normalizeSnapshotRef(created.ID) == "" {
		return nil, errors.New("Hyper-V reported a checkpoint but returned no authoritative checkpoint identity")
	}
	now := time.Now().UTC()
	message := fmt.Sprintf("checkpoint %q (%s) created and verified on Hyper-V", created.Name, created.ID)
	return &vprovider.Task{ID: store.NewUUID(), Kind: "snapshot", ProviderID: providerID, EntityID: vmID,
		State: vprovider.TaskSucceeded, Progress: 100, Message: message,
		StartedAt: now, UpdatedAt: now, FinishedAt: now}, nil
}

// revertSnapshotOnHost applies a checkpoint and verifies afterwards that the VM is
// really based on it (Get-VM .ParentSnapshotId), which is the only evidence that
// Restore-VMSnapshot did what it was asked.
func revertSnapshotOnHost(ctx context.Context, providerID, vmID, snapshotID string) (*vprovider.Task, error) {
	var applied struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		State string `json:"state"`
	}
	if err := runHyperVPowerShell(ctx, hyperVSnapshotRevertScript, map[string]any{"vmId": vmID, "snapshotId": snapshotID}, 5*time.Minute, &applied); err != nil {
		return nil, err
	}
	if normalizeSnapshotRef(applied.ID) == "" {
		return nil, errors.New("Hyper-V reported a checkpoint restore but named no checkpoint")
	}
	now := time.Now().UTC()
	message := fmt.Sprintf("VM restored to checkpoint %q (%s) and verified on Hyper-V; the VM is now %s", applied.Name, applied.ID, applied.State)
	return &vprovider.Task{ID: store.NewUUID(), Kind: "revertSnapshot", ProviderID: providerID, EntityID: vmID,
		State: vprovider.TaskSucceeded, Progress: 100, Message: message,
		StartedAt: now, UpdatedAt: now, FinishedAt: now}, nil
}

// deleteSnapshotOnHost removes ONE checkpoint and verifies Hyper-V no longer lists it.
// The message is explicit that the differencing-disk merge continues afterwards: the
// checkpoint is gone from the tree, the disk chain is not yet collapsed, and claiming
// otherwise would misrepresent when the space comes back.
func deleteSnapshotOnHost(ctx context.Context, providerID, vmID, snapshotID string) (*vprovider.Task, error) {
	var removed struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := runHyperVPowerShell(ctx, hyperVSnapshotDeleteScript, map[string]any{"vmId": vmID, "snapshotId": snapshotID}, 3*time.Minute, &removed); err != nil {
		return nil, err
	}
	if normalizeSnapshotRef(removed.ID) == "" {
		return nil, errors.New("Hyper-V reported a checkpoint removal but named no checkpoint")
	}
	now := time.Now().UTC()
	message := fmt.Sprintf("checkpoint %q (%s) removed and its absence verified on Hyper-V; the differencing-disk merge continues in the background", removed.Name, removed.ID)
	return &vprovider.Task{ID: store.NewUUID(), Kind: "deleteSnapshot", ProviderID: providerID, EntityID: vmID,
		State: vprovider.TaskSucceeded, Progress: 100, Message: message,
		StartedAt: now, UpdatedAt: now, FinishedAt: now}, nil
}

// hyperVSnapshotListScript reads the checkpoint tree with Get-VMSnapshot and marks the
// one the VM is currently based on from Get-VM .ParentSnapshotId.
//
// The four checkpoint scripts share one shape: exactly ONE envelope on stdout for every
// outcome, exit 0, and no early exit inside the try, so the envelope is always the last
// thing written. $code carries the classification of a failure the script itself can
// name — it stays empty for anything Hyper-V throws that this agent does not model, and
// the empty code is what makes the gateway fall back to its message table instead of
// receiving a guess.
//
// They also never answer not_found on the strength of a silenced error: the lookup uses
// -ErrorAction SilentlyContinue for speed, and an empty result is only turned into
// not_found after a plain Get-VM has SUCCEEDED. Without that second call, "access
// denied" and "the VM management service is not running" both surfaced as a confident
// 404 about a VM that may exist.
const hyperVSnapshotListScript = `$ErrorActionPreference='Stop'
$p=[Console]::In.ReadToEnd() | ConvertFrom-Json
$out=$null
$code=''
try {
	foreach($c in @('Get-VM','Get-VMSnapshot')){ if(-not (Get-Command $c -ErrorAction SilentlyContinue)){ $code='unsupported'; throw "checkpoint management needs the Hyper-V PowerShell module, which is not available on this host (missing cmdlet: $c)" } }
	$id=[guid]::Empty
	if(-not [guid]::TryParse([string]$p.vmId,[ref]$id)){ throw 'VM identity must be a Hyper-V GUID' }
	$vm=Get-VM -Id $id -ErrorAction SilentlyContinue
	if(-not $vm){
		$null=Get-VM -ErrorAction Stop
		$out=@{ok=$false;code='not_found';message="VM '$id' was not found"}
	} else {
		$current=[string]$vm.ParentSnapshotId
		$items=New-Object System.Collections.Generic.List[object]
		foreach($s in @(Get-VMSnapshot -VM $vm -ErrorAction Stop)){
			$parent=[string]$s.ParentSnapshotId
			$items.Add([PSCustomObject]@{
				id=[string]$s.Id
				name=[string]$s.Name
				parentId=$parent
				createdUnix=[int64]([DateTimeOffset]$s.CreationTime).ToUnixTimeSeconds()
				isCurrent=(($current -ne '') -and ([string]$s.Id -eq $current))
			})
		}
		$out=@{ok=$true;result=@($items)}
	}
} catch {
	$out=@{ok=$false;code=$code;message=$_.Exception.Message}
}
$out | ConvertTo-Json -Compress -Depth 5`

// hyperVSnapshotCreateScript takes a checkpoint with Checkpoint-VM, which is
// synchronous and throws on failure, then verifies the new checkpoint is actually
// listed before reporting success and returns its REAL GUID.
const hyperVSnapshotCreateScript = `$ErrorActionPreference='Stop'
$p=[Console]::In.ReadToEnd() | ConvertFrom-Json
$out=$null
$code=''
try {
	foreach($c in @('Get-VM','Get-VMSnapshot','Checkpoint-VM')){ if(-not (Get-Command $c -ErrorAction SilentlyContinue)){ $code='unsupported'; throw "checkpoint management needs the Hyper-V PowerShell module, which is not available on this host (missing cmdlet: $c)" } }
	$id=[guid]::Empty
	if(-not [guid]::TryParse([string]$p.vmId,[ref]$id)){ throw 'VM identity must be a Hyper-V GUID' }
	$name=[string]$p.name
	if($name.Length -lt 1 -or $name.Length -gt 100){ throw 'checkpoint name must be 1-100 characters' }
	$vm=Get-VM -Id $id -ErrorAction SilentlyContinue
	if(-not $vm){
		$null=Get-VM -ErrorAction Stop
		$out=@{ok=$false;code='not_found';message="VM '$id' was not found"}
	} elseif(@(Get-VMSnapshot -VM $vm -ErrorAction Stop | Where-Object { $_.Name -eq $name }).Count -gt 0){
		$out=@{ok=$false;code='conflict';message="a checkpoint named '$name' already exists on this VM"}
	} elseif([string]$vm.CheckpointType -eq 'Disabled'){
		$out=@{ok=$false;code='conflict';message='checkpoints are disabled on this VM (Set-VM -CheckpointType)'}
	} else {
		$snap=Checkpoint-VM -VM $vm -SnapshotName $name -Passthru -ErrorAction Stop
		if(-not $snap){ throw 'Hyper-V returned no checkpoint object' }
		$verified=@(Get-VMSnapshot -VM $vm -ErrorAction Stop | Where-Object { [string]$_.Id -eq [string]$snap.Id }) | Select-Object -First 1
		if(-not $verified){ throw 'checkpoint creation verification failed: Hyper-V does not list the new checkpoint' }
		$out=@{ok=$true;result=@{id=[string]$verified.Id;name=[string]$verified.Name}}
	}
} catch {
	$out=@{ok=$false;code=$code;message=$_.Exception.Message}
}
$out | ConvertTo-Json -Compress -Depth 5`

// hyperVSnapshotRevertScript applies a checkpoint with Restore-VMSnapshot and then
// re-reads the VM: the restore counts as done only when the VM's ParentSnapshotId is
// the checkpoint that was asked for.
const hyperVSnapshotRevertScript = `$ErrorActionPreference='Stop'
$p=[Console]::In.ReadToEnd() | ConvertFrom-Json
$out=$null
$code=''
try {
	foreach($c in @('Get-VM','Get-VMSnapshot','Restore-VMSnapshot')){ if(-not (Get-Command $c -ErrorAction SilentlyContinue)){ $code='unsupported'; throw "checkpoint management needs the Hyper-V PowerShell module, which is not available on this host (missing cmdlet: $c)" } }
	$id=[guid]::Empty
	if(-not [guid]::TryParse([string]$p.vmId,[ref]$id)){ throw 'VM identity must be a Hyper-V GUID' }
	$snapId=[guid]::Empty
	if(-not [guid]::TryParse([string]$p.snapshotId,[ref]$snapId)){ throw 'checkpoint identity must be a Hyper-V GUID' }
	$vm=Get-VM -Id $id -ErrorAction SilentlyContinue
	if(-not $vm){
		$null=Get-VM -ErrorAction Stop
		$out=@{ok=$false;code='not_found';message="VM '$id' was not found"}
	} else {
		$snap=@(Get-VMSnapshot -VM $vm -ErrorAction Stop | Where-Object { [string]$_.Id -eq [string]$snapId }) | Select-Object -First 1
		if(-not $snap){
			$out=@{ok=$false;code='not_found';message="checkpoint '$snapId' was not found on this VM"}
		} else {
			Restore-VMSnapshot -VMSnapshot $snap -Confirm:$false -ErrorAction Stop
			$after=Get-VM -Id $id -ErrorAction Stop
			if([string]$after.ParentSnapshotId -ne [string]$snap.Id){ throw 'checkpoint restore verification failed: the VM is not based on the requested checkpoint' }
			$out=@{ok=$true;result=@{id=[string]$snap.Id;name=[string]$snap.Name;state=[string]$after.State}}
		}
	}
} catch {
	$out=@{ok=$false;code=$code;message=$_.Exception.Message}
}
$out | ConvertTo-Json -Compress -Depth 5`

// hyperVSnapshotDeleteScript removes ONE checkpoint with Remove-VMSnapshot (children
// are re-parented by Hyper-V) and verifies it is no longer listed. The differencing
// disk merge Hyper-V starts afterwards is NOT waited for; the caller's message says so.
const hyperVSnapshotDeleteScript = `$ErrorActionPreference='Stop'
$p=[Console]::In.ReadToEnd() | ConvertFrom-Json
$out=$null
$code=''
try {
	foreach($c in @('Get-VM','Get-VMSnapshot','Remove-VMSnapshot')){ if(-not (Get-Command $c -ErrorAction SilentlyContinue)){ $code='unsupported'; throw "checkpoint management needs the Hyper-V PowerShell module, which is not available on this host (missing cmdlet: $c)" } }
	$id=[guid]::Empty
	if(-not [guid]::TryParse([string]$p.vmId,[ref]$id)){ throw 'VM identity must be a Hyper-V GUID' }
	$snapId=[guid]::Empty
	if(-not [guid]::TryParse([string]$p.snapshotId,[ref]$snapId)){ throw 'checkpoint identity must be a Hyper-V GUID' }
	$vm=Get-VM -Id $id -ErrorAction SilentlyContinue
	if(-not $vm){
		$null=Get-VM -ErrorAction Stop
		$out=@{ok=$false;code='not_found';message="VM '$id' was not found"}
	} else {
		$snap=@(Get-VMSnapshot -VM $vm -ErrorAction Stop | Where-Object { [string]$_.Id -eq [string]$snapId }) | Select-Object -First 1
		if(-not $snap){
			$out=@{ok=$false;code='not_found';message="checkpoint '$snapId' was not found on this VM"}
		} else {
			$snapName=[string]$snap.Name
			Remove-VMSnapshot -VMSnapshot $snap -Confirm:$false -ErrorAction Stop
			$still=@(Get-VMSnapshot -VM $vm -ErrorAction Stop | Where-Object { [string]$_.Id -eq [string]$snapId })
			if($still.Count -gt 0){ throw 'checkpoint deletion verification failed: Hyper-V still lists the checkpoint' }
			$out=@{ok=$true;result=@{id=[string]$snapId;name=$snapName}}
		}
	}
} catch {
	$out=@{ok=$false;code=$code;message=$_.Exception.Message}
}
$out | ConvertTo-Json -Compress -Depth 5`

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
	if(-not $vm){
		# Prove the VM is really ABSENT before saying so. -ErrorAction SilentlyContinue
		# swallows every reason Get-VM can fail, so "access denied" and "the VM
		# management service is not running" used to be reported as "not found", i.e. a
		# 404 about a VM that may well exist. Enumerating must succeed for the absence
		# to be a fact; when it does not, the real failure is what propagates.
		$null=Get-VM -ErrorAction Stop
		throw "VM '$id' was not found"
	}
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
