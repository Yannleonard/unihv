//go:build !windows

// live_winrm.go is the REMOTE Hyper-V transport for the cross-platform (non-Windows)
// UniHV build — i.e. the build that runs inside the UniHV Docker (Linux) container.
// Instead of the Windows-only COM/WMI transport in live_windows.go (which requires a
// Windows UniHV node and the root\virtualization\v2 WMI namespace), this backend drives
// a REMOTE Windows Hyper-V host over WinRM (Windows Remote Management, port 5985 HTTP
// or 5986 HTTPS) by running PowerShell remotely. Inventory (hosts/VMs/switches/snapshots)
// uses CIM/WMI queries against the root\virtualization\v2 namespace (Msvm_ComputerSystem,
// Msvm_VirtualEthernetSwitch, Msvm_VirtualSystemSettingData, ...) plus Win32_* classes,
// which are ALWAYS available whenever the Hyper-V role is installed — even when the
// Hyper-V PowerShell module (Get-VM/Get-VMHost/...) is registered but its files are
// missing (a known Azure Windows Server issue). Lifecycle ops (power/snapshot/destroy)
// prefer the cmdlets when present and fall back to the CIM methods otherwise:
//
//	Get-CimInstance / Get-CimAssociatedInstance / Invoke-CimMethod
//
// It is pure Go and CGO-free: it uses github.com/masterzen/winrm (which only needs the
// standard library + golang.org/x/text for the PowerShell command encoding). It therefore
// compiles and runs on Linux/alpine, letting a UniHV container manage an external
// Hyper-V host (e.g. an Azure Windows VM with the Hyper-V role) without a Windows node.
//
// The backend implements the SAME wmiBackend seam as the Windows live backend, so the
// Provider's normalization core (hyperv.go / provider.go) is reused unchanged: every
// PowerShell result is mapped into the Hyper-V-native structs (hypervVM with an
// enabledState int, hypervHost, hypervSwitch, ...) and normalized exactly like the WMI
// path. Inventory reads return empty on failure. Writes reach the caller whenever an
// optional error-returning seam exists — resetVM (resetBackend) and setStateErr
// (powerBackend) both do, so a refused reset or a refused start/stop/save fails the task
// instead of being parked in lastErr. The writes still bound to the void core seam
// (createVM, destroyVM, createSnapshot) remain silent: their failure is only recorded in
// lastErr, which nothing reads, and the Provider still returns a succeeded task for them.
package hyperv

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/masterzen/winrm"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// liveFullCaps is the WinRM (non-Windows) live capability set. Both this file and
// live_windows.go define the constant under mutually-exclusive build tags, so exactly
// one definition exists per build — but the two sets are deliberately NOT identical.
//
// A capability bit is a PROMISE that the code behind it exists on THIS build. The API
// gates every extension on BOTH the interface assertion and the bit
// (server/internal/api/vm_ext.go, console.go); a bit whose implementation is
// windows-only therefore lights up the UI affordance and then fails the type assertion
// with an HTTP 405 — the user clicks an enabled button and is told "method not allowed".
// This constant used to be a copy of the windows one and did exactly that.
//
// NOT advertised here (each implementation is //go:build windows only):
//   - CapExport — cleared from FullCaps below. The real VHDX streamer is installed into
//     liveExportHook by live_windows.go; on this build ExportVM's live path hard-errors
//     (provider.go), so the bit promised a backup/V2V that can never run.
//   - CapNetworkWrite — never added (the windows set adds it): vp.NetworkWriter
//     (CreateNetwork/DeleteNetwork via Msvm_VirtualEthernetSwitchManagementService)
//     exists only in live_windows.go.
//   - CapStorageWrite — never added: vp.StorageProvider (ListVolumes/CreateVolume/
//     DeleteVolume/UploadISO via Msvm_ImageManagementService + host FS) exists only in
//     live_windows.go, and its host-filesystem access is meaningless from a container.
//
// KEPT deliberately:
//   - CapConsole, even though vp.ConsoleProvider is windows-only. The UI derives the
//     entire Console TAB from the "console" token (ui/src/lib/rbac.ts gateVMConsole,
//     consumed by ui/src/views/VirtualMachineDetail.tsx), and the console that really
//     works on this build is the NATIVE one (live_winrm_console.go): the WebSocket
//     handler prefers NativeConsoleProvider whenever CapNativeConsole is set
//     (server/internal/api/console.go). Dropping "console" would hide the tab and kill a
//     REAL, working console. The only casualty is the REST GET /vms/{id}/console
//     endpoint, which 405s here — the native panel never calls it.
//
// NOT advertised:
//   - CapMetrics. The synthetic series this path used to return is gone, and GetMetrics
//     now hard-errors here — but keeping the bit only to obtain a nicer error message
//     defeats the whole point of the capability model. The UI gates the Monitor tab on
//     the "metrics" token (ui/src/lib/rbac.ts gateVMMetrics) and polls it every 10s with
//     no enabled guard, so advertising it produced six errors a minute behind a chart
//     that can never draw. Grey the tab out BEFORE the click; the bit returns the day
//     winrmBackend implements metricsBackend (Get-CimInstance
//     Win32_PerfFormattedData_HyperV_* / Measure-VM over WinRM).
//   - CapExport, whose live implementation is windows-only.
//   - CapMigrate. There is no Move-VM and no
//     Msvm_VirtualSystemMigrationService.MigrateVirtualSystemToHost call in this backend.
//     Provider.MigrateVM used to assign the target host onto the throwaway *hypervVM that
//     listVMs rebuilds from CIM on every call and then report TaskSucceeded; it now
//     hard-errors on any live backend. Advertising "migrate" promised a move that never
//     happened, so the bit goes too. It returns when winrmBackend implements
//     migrateBackend (provider.go).
//   - CapReconfigureVM. Identical story: no ModifySystemSettings / ModifyResourceSettings
//     call exists here, so the vCPU/memory/disk/NIC edits were written to a discarded
//     struct. Returns when winrmBackend implements reconfigureBackend (provider.go).
//   - CapClone. createVM below is DefineSystem + AddResourceSettings for a NEW machine;
//     there is no Export-VM/Import-VM and not one byte of VHDX is ever copied. The old
//     Provider.Clone handed a deep copy of the in-memory *hypervVM to that method, so the
//     source's disks existed in the clone as Go struct fields and nowhere else: the
//     operator got "clone succeeded" and an EMPTY VM (audit finding §6). Returns when
//     winrmBackend implements cloneBackend (provider.go).
//   - CapEvents. There is no event source in this file at all: no
//     Register-CimIndicationEvent, no long-lived remote shell, no poller. Provider.
//     StreamEvents fell back to a one-shot snapshot that emitted each VM's current state
//     and closed the channel — every sample truthful, but a CLOSED channel is not a
//     stream, and the "events" token promised the UI live transitions it would never
//     receive. Returns when winrmBackend implements eventBackend (provider.go).
//
// CapMigrate, CapReconfigureVM and CapClone are ALSO cleared centrally by liveHonestCaps
// in New() for every live backend (that is what covers the windows build, whose
// liveFullCaps is a different constant). Clearing them here as well is deliberate
// defence-in-depth and documentation: this constant must never again promise something
// this file does not implement.
const liveFullCaps = (FullCaps &^ vp.CapExport &^ vp.CapMetrics &^ vp.CapMigrate &^
	vp.CapReconfigureVM &^ vp.CapClone &^ vp.CapEvents) |
	vp.CapConsole | vp.CapNativeConsole

// winrmCallTimeout is the per-cmdlet WinRM deadline used for inventory/lifecycle calls
// (the wmiBackend methods do not carry a context, so we create one internally).
const winrmCallTimeout = 90 * time.Second

// winrmBackend implements wmiBackend via WinRM + the Hyper-V PowerShell cmdlets against
// a REMOTE Windows host. The WinRM connection is stateless at the HTTP level (every
// cmdlet is an independent WinRM command), so there is nothing to keep alive or close.
type winrmBackend struct {
	endpoint string // host (no port) for logging
	user     string
	pass     string
	insecure bool
	client   *winrm.Client

	mu       sync.RWMutex
	hostName string // remote $env:COMPUTERNAME, cached at probe time
	ver      string // remote OS/Hyper-V version string, cached at probe time
	healthOK bool
	lastErr  error
}

// NewWinRM constructs a Hyper-V Provider that manages a REMOTE Windows Hyper-V host over
// WinRM. endpoint is "host", "host:port", or a URL ("http(s)://host[:port]"). user/pass
// are the WinRM credentials (plaintext; the API layer seals them with AES-GCM). insecure
// selects HTTPS with certificate verification disabled when no explicit scheme is given
// (the typical Azure self-signed-cert WinRM scenario); HTTP is used otherwise.
func NewWinRM(id, endpoint, user, pass string, insecure bool, opts ...Option) (*Provider, error) {
	ep, err := parseWinRMEndpoint(endpoint, insecure)
	if err != nil {
		return nil, err
	}
	params := winrm.NewParameters("PT60S", "en-US", 153600)
	// The default transport (negotiate/SPNEGO) works for Azure VMs and standalone
	// Windows hosts once WinRM is configured (Enable-PSRemoting + Auth + TrustedHosts).
	// No explicit transport decorator needed — the library handles NTLM via SPNEGO.
	client, err := winrm.NewClientWithParameters(ep, user, pass, params)
	if err != nil {
		return nil, fmt.Errorf("hyperv winrm: dial %s:%d: %w", ep.Host, ep.Port, err)
	}
	be := &winrmBackend{
		endpoint: ep.Host,
		user:     user,
		pass:     pass,
		insecure: insecure,
		client:   client,
	}
	// Probe once up front: confirm WinRM works and cache host name + version. A failed
	// probe (wrong creds, port closed, Hyper-V absent) fails the connection fast with a
	// clear error rather than the generic "Hyper-V requires a Windows node".
	ctx, cancel := context.WithTimeout(context.Background(), winrmCallTimeout)
	defer cancel()
	if err := be.probe(ctx); err != nil {
		return nil, fmt.Errorf("hyperv winrm: connection test to %s:%d failed: %w. Ensure WinRM is configured on the host (Enable-PSRemoting -Force; Set-Item WSMan:\\localhost\\Service\\Auth\\Basic $true; Set-Item WSMan:\\localhost\\Service\\AllowUnencrypted $true; Restart-Service WinRM)", ep.Host, ep.Port, err)
	}
	opts = append([]Option{WithCaps(liveFullCaps)}, opts...)
	opts = append(opts, WithBackend(be))
	return New(id, opts...), nil
}

// parseWinRMEndpoint turns an endpoint string (host / host:port / http(s)://host[:port])
// plus the connection's insecure flag into a *winrm.Endpoint. Scheme resolution:
//   - an explicit "https://" (or "winrms://") forces HTTPS;
//   - an explicit "http://" (or "winrm://") forces HTTP;
//   - otherwise the insecure flag selects HTTPS with Insecure (the common Azure
//     self-signed-cert WinRM setup); plain HTTP is used when insecure is false.
//
// Default ports are 5986 (HTTPS) and 5985 (HTTP) unless the endpoint specifies one.
func parseWinRMEndpoint(raw string, insecure bool) (*winrm.Endpoint, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("hyperv winrm: empty endpoint")
	}
	https := false
	host := raw
	low := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(low, "https://"):
		https, host = true, raw[len("https://"):]
	case strings.HasPrefix(low, "winrms://"):
		https, host = true, raw[len("winrms://"):]
	case strings.HasPrefix(low, "http://"):
		host = raw[len("http://"):]
	case strings.HasPrefix(low, "winrm://"):
		host = raw[len("winrm://"):]
	default:
		// No explicit scheme: default to HTTP (5985) — the most commonly available
		// WinRM transport (Azure VMs, standard Windows deployments). The insecure
		// flag only governs TLS verification when HTTPS is explicitly requested.
		https = false
	}
	host = strings.TrimSuffix(strings.TrimSuffix(host, "/"), `\`)
	port := 5985
	if https {
		port = 5986
	}
	// host may carry an explicit ":port".
	if h, p, err := net.SplitHostPort(host); err == nil {
		if pn, err2 := strconv.Atoi(strings.TrimSpace(p)); err2 == nil && pn > 0 {
			port = pn
		}
		host = h
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, fmt.Errorf("hyperv winrm: no host in endpoint %q", raw)
	}
	return winrm.NewEndpoint(host, port, https, https && insecure, nil, nil, nil, 60*time.Second), nil
}

// probe verifies the WinRM path works and caches the remote host name + version.
func (w *winrmBackend) probe(ctx context.Context) error {
	out, err := w.runPS(ctx, "Write-Output 'unihv-winrm-ok'")
	if err != nil {
		return err
	}
	if !strings.Contains(out, "unihv-winrm-ok") {
		return fmt.Errorf("unexpected probe reply %q", truncate(out, 120))
	}
	host, ver := w.detectHostAndVersion(ctx)
	if host == "" {
		return fmt.Errorf("could not read remote host name (Hyper-V module / WinRM permissions?)")
	}
	w.mu.Lock()
	w.hostName = host
	w.ver = ver
	w.healthOK = true
	w.lastErr = nil
	w.mu.Unlock()
	return nil
}

// detectHostAndVersion reads $env:COMPUTERNAME and the OS caption/version in two cheap
// PowerShell calls. Best-effort: a failure of the version call leaves a default string.
func (w *winrmBackend) detectHostAndVersion(ctx context.Context) (host, version string) {
	if out, err := w.runPS(ctx, "$env:COMPUTERNAME"); err == nil {
		host = strings.TrimSpace(out)
	}
	vps := "$o=Get-CimInstance Win32_OperatingSystem; \"$($o.Caption) / $($o.Version)\""
	if out, err := w.runPS(ctx, vps); err == nil {
		if v := strings.TrimSpace(out); v != "" {
			version = v
		}
	}
	if version == "" {
		version = "Microsoft Hyper-V (via WinRM)"
	}
	return host, version
}

// runPS executes a PowerShell snippet on the remote host (the winrm client wraps it in
// powershell.exe -EncodedCommand, base64/UTF-16LE) and returns stdout. A non-zero exit
// code or a transport error is turned into a Go error carrying the trimmed stderr.
func (w *winrmBackend) runPS(ctx context.Context, script string) (string, error) {
	// Best-effort import of the Hyper-V PowerShell module so the lifecycle cmdlets
	// (Start-VM, Stop-VM, Checkpoint-VM, ...) work when the module is genuinely present.
	// The CIM/WMI inventory queries (Get-CimInstance root\virtualization\v2) do NOT need
	// this module and are the primary path — SilentlyContinue keeps simple probes alive.
	full := "$ErrorActionPreference='Stop'; Import-Module Hyper-V -ErrorAction SilentlyContinue; " + script
	stdout, stderr, exitCode, err := w.client.RunPSWithContext(ctx, full)
	if err != nil {
		return "", fmt.Errorf("hyperv winrm: %w (stderr: %s)", err, truncate(stderr, 300))
	}
	if exitCode != 0 {
		return "", fmt.Errorf("hyperv winrm: powershell exit %d: %s", exitCode, truncate(strings.TrimSpace(stderr), 500))
	}
	return stdout, nil
}

// ctx returns a per-call context with the standard WinRM timeout.
func (w *winrmBackend) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), winrmCallTimeout)
}

// host returns the cached remote computer name (read under the lock).
func (w *winrmBackend) host() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.hostName
}

// setErr records the last backend error under the lock. It is DIAGNOSTICS ONLY: nothing
// in the repository reads w.lastErr, so it must never be the sole report of a failure.
// Power writes no longer rely on it (setStateErr returns the error, and resetVM already
// did). What is still only recorded here — because those seam methods are void and their
// widening is a separate wave — is createVM, destroyVM and createSnapshot, plus the
// inventory reads, which return empty/nil on failure. Those three writes therefore STILL
// report a succeeded task on a failed remote call; that gap is real and untouched here.
func (w *winrmBackend) setErr(err error) {
	w.mu.Lock()
	w.lastErr = err
	w.mu.Unlock()
}

// --- wmiBackend: connection ---

func (w *winrmBackend) version() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.ver
}

func (w *winrmBackend) isLive() bool { return true }

func (w *winrmBackend) healthy() bool {
	if w.host() == "" {
		return false
	}
	ctx, cancel := w.ctx()
	defer cancel()
	if _, err := w.runPS(ctx, "Write-Output 'ok'"); err != nil {
		w.setErr(err)
		return false
	}
	return true
}

func (w *winrmBackend) close() error { return nil } // stateless WinRM HTTP transport

// --- wmiBackend: inventory ---

func (w *winrmBackend) listHosts() []*hypervHost {
	ctx, cancel := w.ctx()
	defer cancel()
	out, err := w.runPS(ctx, listHostsScript)
	if err != nil {
		w.setErr(err)
		return nil
	}
	raw, err := parsePSJSONList(out)
	if err != nil || len(raw) == 0 {
		// Get-VMHost failed (Hyper-V role absent?) — still surface the connected host.
		return []*hypervHost{w.singleHost()}
	}
	var hs []*hypervHost
	for _, r := range raw {
		var h psHost
		if err := json.Unmarshal(r, &h); err != nil {
			continue
		}
		name := strings.TrimSpace(h.ComputerName)
		if name == "" {
			name = w.host()
		}
		hs = append(hs, &hypervHost{
			HostID:      name,
			Name:        name,
			NodeState:   "Up",
			CPUCores:    h.LogicalProcessors,
			MemoryBytes: h.MemoryBytes,
			Version:     w.version(),
		})
	}
	return hs
}

// singleHost returns the connected host with no hardware details (fallback inventory).
func (w *winrmBackend) singleHost() *hypervHost {
	name := w.host()
	return &hypervHost{HostID: name, Name: name, NodeState: "Up", Version: w.version()}
}

func (w *winrmBackend) getHost(hostID string) (*hypervHost, bool) {
	for _, h := range w.listHosts() {
		if strings.EqualFold(h.HostID, hostID) || strings.EqualFold(h.Name, hostID) {
			return h, true
		}
	}
	return nil, false
}

func (w *winrmBackend) listVMs() []*hypervVM {
	ctx, cancel := w.ctx()
	defer cancel()
	host := w.host()
	out, err := w.runPS(ctx, listVMsScript)
	if err != nil {
		w.setErr(err)
		return nil
	}
	raw, err := parsePSJSONList(out)
	if err != nil {
		w.setErr(err)
		return nil
	}
	vms := make([]*hypervVM, 0, len(raw))
	for _, r := range raw {
		var p psVM
		if err := json.Unmarshal(r, &p); err != nil {
			continue
		}
		vms = append(vms, p.toNative(host))
	}
	return vms
}

func (w *winrmBackend) getVM(vmID string) (*hypervVM, bool) {
	for _, vm := range w.listVMs() {
		if strings.EqualFold(vm.VMID, vmID) || strings.EqualFold(vm.Name, vmID) {
			return vm, true
		}
	}
	return nil, false
}

func (w *winrmBackend) vmsOnHost(hostID string) int {
	host := w.host()
	if hostID != "" && !strings.EqualFold(hostID, host) {
		return 0
	}
	return len(w.listVMs())
}

func (w *winrmBackend) listClusters() []*hypervCluster {
	ctx, cancel := w.ctx()
	defer cancel()
	// Get-Cluster is only present with the Failover Clustering feature; on a standalone
	// host the cmdlet is absent -> SilentlyContinue -> empty stdout -> nil (no fake cluster).
	out, err := w.runPS(ctx, listClustersScript)
	if err != nil {
		// Failover Clustering cmdlets missing: standalone host, not an error.
		return nil
	}
	raw, err := parsePSJSONList(out)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var out2 []*hypervCluster
	for _, r := range raw {
		var c psCluster
		if err := json.Unmarshal(r, &c); err != nil {
			continue
		}
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		out2 = append(out2, &hypervCluster{
			ClusterID: name,
			Name:      name,
			NodeIDs:   c.Nodes,
			HAEnabled: true,
		})
	}
	return out2
}

func (w *winrmBackend) getCluster(clusterID string) (*hypervCluster, bool) {
	for _, c := range w.listClusters() {
		if strings.EqualFold(c.ClusterID, clusterID) || strings.EqualFold(c.Name, clusterID) {
			return c, true
		}
	}
	return nil, false
}

func (w *winrmBackend) listStorage() []*hypervStorage {
	ctx, cancel := w.ctx()
	defer cancel()
	host := w.host()
	out, err := w.runPS(ctx, listVolumesScript)
	if err != nil {
		w.setErr(err)
		return nil
	}
	raw, err := parsePSJSONList(out)
	if err != nil {
		w.setErr(err)
		return nil
	}
	var out2 []*hypervStorage
	for _, r := range raw {
		var v psVolume
		if err := json.Unmarshal(r, &v); err != nil {
			continue
		}
		drive := strings.TrimSpace(v.Drive)
		if drive == "" {
			continue
		}
		name := strings.TrimSpace(v.Label)
		if name == "" {
			name = drive + ":"
		}
		out2 = append(out2, &hypervStorage{
			StorageID:     "vol-" + strings.ToLower(drive),
			Name:          name,
			Type:          "local",
			Path:          drive + `:\`,
			CapacityBytes: v.SizeBytes,
			FreeBytes:     v.FreeBytes,
			HostIDs:       []string{host},
			Accessible:    true,
		})
	}
	return out2
}

func (w *winrmBackend) listSwitches() []*hypervSwitch {
	ctx, cancel := w.ctx()
	defer cancel()
	out, err := w.runPS(ctx, listSwitchesScript)
	if err != nil {
		w.setErr(err)
		return nil
	}
	raw, err := parsePSJSONList(out)
	if err != nil {
		w.setErr(err)
		return nil
	}
	var out2 []*hypervSwitch
	for _, r := range raw {
		var s psSwitch
		if err := json.Unmarshal(r, &s); err != nil {
			continue
		}
		name := strings.TrimSpace(s.Name)
		if name == "" {
			continue
		}
		out2 = append(out2, &hypervSwitch{
			SwitchID: name,
			Name:     name,
			Type:     strings.ToLower(strings.TrimSpace(s.Type)),
		})
	}
	return out2
}

// --- wmiBackend: lifecycle ---

func (w *winrmBackend) createVM(vm *hypervVM) {
	ctx, cancel := w.ctx()
	defer cancel()
	name := psQuote(vm.Name)
	mem := vm.MemoryMB
	if mem <= 0 {
		mem = 1024
	}
	vcpus := vm.VCPUs
	if vcpus <= 0 {
		vcpus = 1
	}
	gen := vm.Generation
	if gen == 0 {
		gen = 2
	}
	// Pure CIM/WMI VM creation (DefineSystem + AddResourceSettings on
	// Msvm_VirtualSystemManagementService) — does NOT use the Hyper-V PowerShell module
	// (New-VM), so it works on hosts where the module is registered-but-missing (the Azure
	// Windows Server 2022 scenario). Placeholders: 1=name, 2=MemoryMB, 3=generation, 4=vcpus.
	script := fmt.Sprintf(createVMScript, name, mem, gen, vcpus)
	if _, err := w.runPS(ctx, script); err != nil {
		w.setErr(err)
	}
}

func (w *winrmBackend) destroyVM(vmID string) {
	ctx, cancel := w.ctx()
	defer cancel()
	// destroyVMScript resolves the VM by GUID or friendly name via CIM itself (no separate
	// Get-VM lookup), then tries Remove-VM or Msvm_VirtualSystemManagementService.DestroySystem.
	// Does NOT delete the VHDX files on disk (only deregisters the VM).
	script := fmt.Sprintf(destroyVMScript, psQuote(vmID))
	if _, err := w.runPS(ctx, script); err != nil {
		w.setErr(err)
	}
}

// setState satisfies the CORE wmiBackend seam, which has no error return. Every caller in
// provider.go now goes through Provider.applyState, which prefers the optional
// powerBackend seam (setStateErr below) that this backend implements — so on the WinRM
// transport this void variant is effectively unreachable and no power failure is lost.
// It remains because the interface requires it, and it delegates rather than duplicating.
//
// The dropped error is still recorded in w.lastErr by setStateErr (diagnostics only, see
// setErr): the honest reporting path is the returned error, not that field.
func (w *winrmBackend) setState(vmID string, s enabledState) {
	_ = w.setStateErr(vmID, s)
}

// setStateErr applies a power state and RETURNS the failure, satisfying the optional
// powerBackend seam (provider.go) that Provider.PowerOp / DeleteVM prefer.
//
// This is the fix for the audit's "racine commune" finding: the void setState above used
// to park the failure in w.lastErr — a field read NOWHERE in the repository — so a
// Start-VM refused by the host (VM already running, insufficient memory, guest refusing
// the shutdown, expired WinRM credentials) still produced a TaskSucceeded and a green
// toast in the UI. setStateScript throws on a cmdlet exception AND on a CIM
// RequestStateChange ReturnValue outside {0, 4096}, runPS turns a PowerShell throw into a
// non-zero exit code, so a refusal genuinely reaches this return.
func (w *winrmBackend) setStateErr(vmID string, s enabledState) error {
	ctx, cancel := w.ctx()
	defer cancel()
	// Map the package enabledState to the cmdlet line + the CIM RequestStateChange
	// RequestedState value (used as a fallback when the Hyper-V module is absent).
	cmd := ""
	cimState := 0
	switch s {
	case enabledRunning:
		cmd = "Start-VM -Name $name" // resumes from Saved, starts from Off
		cimState = 2                 // Enabled
	case enabledStopped:
		cmd = "Stop-VM -Name $name -Force"
		cimState = 3 // Disabled
	case enabledSaved:
		cmd = "Save-VM -Name $name" // suspend: persist memory to disk (Saved/Suspended)
		cimState = 32769            // Saved
	case enabledPaused:
		cmd = "Suspend-VM -Name $name"
		cimState = 32768 // Paused
	default:
		// An unmapped target state is a programming error, not a host condition: say so
		// rather than returning nil, which would claim a power change was applied.
		return fmt.Errorf("hyperv winrm: unsupported target EnabledState %d for VM %s", int(s), vmID)
	}
	script := fmt.Sprintf(setStateScript, psQuote(vmID), cmd, cimState)
	if _, err := w.runPS(ctx, script); err != nil {
		w.setErr(err)
		return fmt.Errorf("hyperv winrm: set power state %d on VM %s: %w", int(s), vmID, err)
	}
	return nil
}

// resetVM hard-resets a VM (satisfies the resetBackend seam in provider.go, used by
// Provider.PowerOp for vp.PowerReset). It reuses setStateScript, which prefers the
// cmdlet and falls back to CIM: `Restart-VM -Name $name -Force` when the Hyper-V
// PowerShell module is present, otherwise
// Msvm_ComputerSystem.RequestStateChange(RequestedState=10 /* Reboot = hard reset */).
//
// Like setStateErr above, the error is RETURNED rather than parked in w.lastErr: a reset
// requested on a VM that is off is refused by Hyper-V (the cmdlet throws, the CIM
// fallback returns 32775 "Invalid state for this operation") and the script's `throw`
// makes runPS fail. PowerOp propagates that, so the task fails instead of reporting a
// success for a reboot that never happened — which is what the old shared-with-Start
// branch did. It stays a SEPARATE seam because a reset is a transition, not a target
// EnabledState setStateErr could carry.
func (w *winrmBackend) resetVM(vmID string) error {
	ctx, cancel := w.ctx()
	defer cancel()
	// 10 = Msvm_ComputerSystem RequestedState "Reboot" (hard reset). Value 11 ("Reset")
	// is documented as for-future-use and rejected by the Hyper-V WMI provider.
	script := fmt.Sprintf(setStateScript, psQuote(vmID), "Restart-VM -Name $name -Force", 10)
	if _, err := w.runPS(ctx, script); err != nil {
		w.setErr(err)
		return fmt.Errorf("hyperv winrm: reset VM %s: %w", vmID, err)
	}
	return nil
}

// --- wmiBackend: checkpoints (Hyper-V snapshots) ---

func (w *winrmBackend) listSnapshots(vmID string) []vp.Snapshot {
	ctx, cancel := w.ctx()
	defer cancel()
	out, err := w.runPS(ctx, fmt.Sprintf(listSnapshotsScript, psQuote(vmID)))
	if err != nil {
		w.setErr(err)
		return nil
	}
	raw, err := parsePSJSONList(out)
	if err != nil {
		return nil
	}
	out2 := make([]vp.Snapshot, 0, len(raw))
	for _, r := range raw {
		var s psSnapshot
		if err := json.Unmarshal(r, &s); err != nil {
			continue
		}
		out2 = append(out2, vp.Snapshot{
			ID:        strings.TrimSpace(s.Id),
			VMID:      vmID,
			Name:      strings.TrimSpace(s.Name),
			CreatedAt: time.Unix(s.Created, 0).UTC(),
		})
	}
	return out2
}

func (w *winrmBackend) createSnapshot(vmID string, snap vp.Snapshot) {
	ctx, cancel := w.ctx()
	defer cancel()
	// createSnapshotScript resolves the VM by CIM and prefers Checkpoint-VM, falling back
	// to Msvm_VirtualSystemSnapshotService.CreateSnapshot when the module is absent.
	script := fmt.Sprintf(createSnapshotScript, psQuote(vmID), psQuote(snap.Name))
	if _, err := w.runPS(ctx, script); err != nil {
		w.setErr(err)
	}
}

func (w *winrmBackend) setCurrentSnapshot(vmID, snapID string) bool {
	ctx, cancel := w.ctx()
	defer cancel()
	// setCurrentSnapshotScript resolves the VM + snapshot via CIM and prefers
	// Restore-VMSnapshot, falling back to Msvm_VirtualSystemSnapshotService.ApplySnapshot.
	script := fmt.Sprintf(setCurrentSnapshotScript, psQuote(vmID), psQuote(snapID))
	if _, err := w.runPS(ctx, script); err != nil {
		w.setErr(err)
		return false
	}
	return true
}

// compile-time assertions: *winrmBackend satisfies the core seam AND the optional
// resetBackend seam (so Provider.PowerOp(reset) runs a REAL Restart-VM / RequestStateChange
// here instead of hard-erroring) AND the optional powerBackend seam (so a refused
// start/stop/save fails the task instead of vanishing into lastErr).
//
// It deliberately does NOT satisfy migrateBackend or reconfigureBackend: no Move-VM and no
// ModifySystemSettings/ModifyResourceSettings call exists in this file, and liveHonestCaps
// (provider.go) reads exactly these assertions' absence to clear CapMigrate /
// CapReconfigureVM. Implementing either seam is what re-lights the matching UI affordance.
var (
	_ wmiBackend   = (*winrmBackend)(nil)
	_ resetBackend = (*winrmBackend)(nil)
	_ powerBackend = (*winrmBackend)(nil)
)

// ---------------------------------------------------------------------------
// PowerShell scripts (run remotely; each is wrapped by RunPSWithContext in
// powershell.exe -EncodedCommand, with $ErrorActionPreference='Stop' prepended).
// ---------------------------------------------------------------------------

const listHostsScript = `$cs = Get-CimInstance -ClassName Win32_ComputerSystem -ErrorAction SilentlyContinue
$proc = Get-CimInstance -ClassName Win32_Processor -ErrorAction SilentlyContinue | Select-Object -First 1
[PSCustomObject]@{
  ComputerName=$env:COMPUTERNAME
  LogicalProcessors=if($proc){ [int]$proc.NumberOfLogicalProcessors }else{ 0 }
  MemoryBytes=if($cs){ [int64]$cs.TotalPhysicalMemory }else{ 0 }
} | ConvertTo-Json -Compress`

const listVMsScript = `$ErrorActionPreference='SilentlyContinue'
Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_ComputerSystem -Filter "Caption='Virtual Machine'" | ForEach-Object {
  $vm=$_
  $mem  = Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_MemorySettingData            -ErrorAction SilentlyContinue
  $proc = Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_ProcessorSettingData         -ErrorAction SilentlyContinue
  $sd   = Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_VirtualSystemSettingData      -ErrorAction SilentlyContinue | Select-Object -First 1
  $disk = Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_StorageAllocationSettingData  -ErrorAction SilentlyContinue | Where-Object { $_.ResourceSubType -eq 'Microsoft:Hyper-V:Virtual Hard Disk' } | Select-Object -First 1
  $nic  = Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_SyntheticEthernetPortSettingData -ErrorAction SilentlyContinue | Select-Object -First 1
  [PSCustomObject]@{
    Id=[string]$vm.Name
    Name=[string]$vm.ElementName
    # Msvm_ComputerSystem.EnabledState (int): 2=Running, 3=Off, 9=Paused,
    # 32768=Starting, 32769=Saved, 32770=Stopping, 32771=Pausing, 32773=Resuming
    State=[string]$vm.EnabledState
    VCPUs=if($proc){ [int]$proc.VirtualQuantity }else{ 0 }
    MemoryMB=if($mem){ [int64]([math]::Round([double]$mem.Limit/1MB)) }else{ 0 }
    Generation=if($sd -and $sd.VirtualSystemSubType -eq 'Microsoft:Hyper-V:SubType:2'){ 2 }else{ 1 }
    Path=if($sd){ [string]$sd.ConfigurationDirectory }else{ '' }
    Created=if($sd -and $sd.CreationTime){ [int64]([DateTimeOffset]$sd.CreationTime).ToUnixTimeSeconds() }else{ 0 }
    DiskPath=if($disk -and $disk.HostResource){ [string]($disk.HostResource[0]) }else{ '' }
    NicMac=if($nic){ [string]$nic.Address }else{ '' }
    NicSwitch=if($nic){ $cn=(Get-CimAssociatedInstance -InputObject $nic -ResultClassName Msvm_VirtualEthernetSwitch -ErrorAction SilentlyContinue | Select-Object -First 1); if($cn){ [string]$cn.ElementName }else{ '' } }else{ '' }
  }
} | ConvertTo-Json -Depth 4 -Compress`

const listVolumesScript = `Get-Volume | Where-Object { $_.DriveLetter -and $_.Size -gt 0 } | ForEach-Object {
  [PSCustomObject]@{
    Drive=[string]$_.DriveLetter
    Label=[string]$_.FileSystemLabel
    SizeBytes=[int64]$_.Size
    FreeBytes=[int64]$_.SizeRemaining
  }
} | ConvertTo-Json -Compress`

const listSwitchesScript = `$ErrorActionPreference='SilentlyContinue'
Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_VirtualEthernetSwitch | ForEach-Object {
  $sw=$_
  # External switches bind a physical adapter (Msvm_ExternalEthernetPort); Internal/Private
  # do not. CIM does not cheaply distinguish Internal vs Private, so non-external switches
  # are labelled 'Private' (the more common default).
  $ext = Get-CimAssociatedInstance -InputObject $sw -ResultClassName Msvm_ExternalEthernetPort -ErrorAction SilentlyContinue | Select-Object -First 1
  [PSCustomObject]@{
    Name=[string]$sw.ElementName
    Type=if($ext){ 'External' }else{ 'Private' }
    Adapter=if($ext){ [string]$ext.Name }else{ '' }
  }
} | ConvertTo-Json -Compress`

const listClustersScript = `$ErrorActionPreference='SilentlyContinue'
$c=Get-Cluster -ErrorAction SilentlyContinue
if($c){
  [PSCustomObject]@{ Name=[string]$c.Name; Nodes=@($c.Nodes.Name) } | ConvertTo-Json -Depth 3 -Compress
}`

// createVMScript: %[1]s=name(quoted), %[2]d=MemoryMB(int64), %[3]d=generation(int), %[4]d=vcpus(int).
// Pure CIM/WMI VM creation via Msvm_VirtualSystemManagementService — does NOT use the Hyper-V
// PowerShell module (New-VM), so it works on hosts where the module is registered-but-missing
// (the Azure Windows Server 2022 scenario: feature "installed" but the cmdlet files are absent).
// Flow: DefineSystem (system setting data) -> AddResourceSettings (memory, processor, NIC).
// Embedded instance strings are produced via [wmiclass]/GetText(1) (System.Management TextFormat.
// CimDtd20), available on Windows PowerShell 5.1 (powershell.exe — the shell runPS uses). Async
// results (ReturnValue 4096=JobStarted) are awaited by polling Msvm_ConcreteJob.JobState.
const createVMScript = `$ErrorActionPreference='Stop'
$name=%[1]s
$memMB=[uint64]%[2]d
$gen=%[3]d
$vcpus=[uint32]%[4]d
$ns='root\virtualization\v2'

# Await an async CIM result. ReturnValue: 0=Completed, 4096=JobStarted (poll the resulting
# Msvm_ConcreteJob until JobState>=7), anything else is a hard error.
function Wait-CimJob($r){
  if($r.ReturnValue -eq 4096){
    $job=$r.Job
    while($true){
      Start-Sleep -Milliseconds 500
      $job=Get-CimInstance -InputObject $job -ErrorAction Stop
      $st=[int]$job.JobState
      if($st -ge 7){ if($st -ne 10){ throw "CIM job failed (state=$st): $($job.ErrorSummaryDescription)" }; break }
    }
  } elseif($r.ReturnValue -ne 0){ throw "CIM method failed (ReturnValue=$($r.ReturnValue))" }
}

$svc=Get-CimInstance -Namespace $ns -ClassName Msvm_VirtualSystemManagementService -ErrorAction Stop | Select-Object -First 1
if(-not $svc){ throw "Msvm_VirtualSystemManagementService not found (Hyper-V role not installed?)" }

# 1. Virtual system setting data: ElementName, ConfigurationDataRoot, generation subtype.
$vsd=([wmiclass]"$ns:Msvm_VirtualSystemSettingData").CreateInstance()
$vsd.ElementName=$name
$vsd.ConfigurationDataRoot='C:\ProgramData\Microsoft\Windows\Hyper-V'
if($gen -ge 2){ $vsd.VirtualSystemSubType='Microsoft:Hyper-V:SubType:2' } else { $vsd.VirtualSystemSubType='Microsoft:Hyper-V:SubType:1' }

# 2. Define the VM. DefineSystem.SystemSettings = array of embedded-instance strings.
$r=$svc | Invoke-CimMethod -MethodName DefineSystem -Arguments @{ SystemSettings=@($vsd.GetText(1)) } -ErrorAction Stop
Wait-CimJob $r

# 3. Resolve the new Msvm_ComputerSystem and its Msvm_VirtualSystemSettingData (the latter is
#    what AddResourceSettings.AffectedConfiguration expects). The realized VSD has no '\\' in InstanceID.
$vm=Get-CimInstance -Namespace $ns -ClassName Msvm_ComputerSystem -Filter "Caption='Virtual Machine'" -ErrorAction Stop | Where-Object { $_.ElementName -eq $name } | Select-Object -First 1
if(-not $vm){ throw "VM $name was defined but could not be resolved via Msvm_ComputerSystem" }
$vmSettings=$vm | Get-CimAssociatedInstance -ResultClassName Msvm_VirtualSystemSettingData -ErrorAction Stop | Where-Object { -not $_.InstanceID.Contains('\') } | Select-Object -First 1
if(-not $vmSettings){ throw "Msvm_VirtualSystemSettingData for $name not found" }

# 4. Static memory (Limit/Reservation/VirtualQuantity in MB).
$mem=([wmiclass]"$ns:Msvm_MemorySettingData").CreateInstance()
$mem.DynamicMemoryEnabled=$false
$mem.Limit=$memMB
$mem.Reservation=$memMB
$mem.VirtualQuantity=$memMB
$r=$svc | Invoke-CimMethod -MethodName AddResourceSettings -Arguments @{ AffectedConfiguration=$vmSettings; ResourceSettings=@($mem.GetText(1)) } -ErrorAction Stop
Wait-CimJob $r

# 5. Processor (VirtualQuantity = vCPU count).
$proc=([wmiclass]"$ns:Msvm_ProcessorSettingData").CreateInstance()
$proc.VirtualQuantity=$vcpus
$r=$svc | Invoke-CimMethod -MethodName AddResourceSettings -Arguments @{ AffectedConfiguration=$vmSettings; ResourceSettings=@($proc.GetText(1)) } -ErrorAction Stop
Wait-CimJob $r

# 6. Best-effort synthetic NIC. Only a bare Msvm_SyntheticEthernetPortSettingData is added (no
#    switch connection) — a connected NIC needs a child Msvm_EthernetPortAllocationSettingData
#    pointing at a switch, which is left for a later step. Failures are swallowed so the VM is
#    still created and usable (just possibly disconnected).
try {
  $nic=([wmiclass]"$ns:Msvm_SyntheticEthernetPortSettingData").CreateInstance()
  $r=$svc | Invoke-CimMethod -MethodName AddResourceSettings -Arguments @{ AffectedConfiguration=$vmSettings; ResourceSettings=@($nic.GetText(1)) } -ErrorAction Stop
  Wait-CimJob $r
} catch {}`

// destroyVMScript: %1=vmID (quoted; resolved via CIM to Msvm_ComputerSystem). Tries
// Remove-VM first when the Hyper-V module is present, then falls back to the CIM
// Msvm_VirtualSystemManagementService.DestroySystem method (does NOT delete VHDX files).
const destroyVMScript = `$id=%s
$vm = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_ComputerSystem -Filter "Caption='Virtual Machine'" | Where-Object { $_.Name -eq $id -or $_.ElementName -eq $id } | Select-Object -First 1
if(-not $vm){ throw "VM $id not found" }
$name=$vm.ElementName
$ok=$false
if(Get-Command Remove-VM -ErrorAction SilentlyContinue){
  try {
    try { Stop-VM -Name $name -Force -TurnOff -ErrorAction SilentlyContinue } catch {}
    Remove-VM -Name $name -Force -ErrorAction Stop
    $ok=$true
  } catch {}
}
if(-not $ok){
  try { Invoke-CimMethod -InputObject $vm -MethodName RequestStateChange -Arguments @{RequestedState=3} -ErrorAction SilentlyContinue | Out-Null } catch {}
  Start-Sleep -Seconds 2
  $svc = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_VirtualSystemManagementService -ErrorAction Stop | Select-Object -First 1
  $r = Invoke-CimMethod -InputObject $svc -MethodName DestroySystem -Arguments @{AffectedSystem=$vm} -ErrorAction Stop
  if($r.ReturnValue -ne 0 -and $r.ReturnValue -ne 4096){ throw "DestroySystem failed (ReturnValue=$($r.ReturnValue))" }
}`

// setStateScript: %1=vmID (quoted; resolved via CIM), %2=cmdlet line (e.g. "Start-VM -Name $name"),
// %3=CIM RequestedState int (2=Enabled/Start, 3=Disabled/Stop, 32768=Pause, 32769=Save). Tries the
// cmdlet first when the Hyper-V module is present, then falls back to the CIM
// Msvm_ComputerSystem.RequestStateChange method (0=OK, 4096=JobStarted are accepted).
const setStateScript = `$id=%[1]s
$cmd='%[2]s'
$vm = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_ComputerSystem -Filter "Caption='Virtual Machine'" | Where-Object { $_.Name -eq $id -or $_.ElementName -eq $id } | Select-Object -First 1
if(-not $vm){ throw "VM $id not found" }
$name=$vm.ElementName
$ok=$false
$cmdlet=($cmd -split ' ')[0]
if(Get-Command $cmdlet -ErrorAction SilentlyContinue){
  try { Invoke-Expression $cmd | Out-Null; $ok=$true } catch {}
}
if(-not $ok){
  $r = Invoke-CimMethod -InputObject $vm -MethodName RequestStateChange -Arguments @{RequestedState=%[3]d} -ErrorAction Stop
  if($r.ReturnValue -ne 0 -and $r.ReturnValue -ne 4096){ throw "RequestStateChange failed (ReturnValue=$($r.ReturnValue))" }
}`

// listSnapshotsScript: %1=vmID (quoted; resolved via CIM to Msvm_ComputerSystem). Uses
// Get-VMSnapshot when the Hyper-V module is present, otherwise enumerates the VM's
// associated Msvm_VirtualSystemSettingData snapshot branches (InstanceID contains a '\\').
const listSnapshotsScript = `$id=%s
$vm = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_ComputerSystem -Filter "Caption='Virtual Machine'" | Where-Object { $_.Name -eq $id -or $_.ElementName -eq $id } | Select-Object -First 1
if(-not $vm){ '' } else {
  $name=$vm.ElementName
  if($name -and (Get-Command Get-VMSnapshot -ErrorAction SilentlyContinue)){
    Get-VMSnapshot -VMName $name -ErrorAction Stop | ForEach-Object {
      [PSCustomObject]@{
        Id=[string]$_.Id
        Name=[string]$_.Name
        Created=[int64]([DateTimeOffset]$_.CreationTime).ToUnixTimeSeconds()
      }
    } | ConvertTo-Json -Compress
  } else {
    @(Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_VirtualSystemSettingData -ErrorAction SilentlyContinue | Where-Object { $_.InstanceID -like 'Microsoft:*\*' }) | ForEach-Object {
      [PSCustomObject]@{
        Id=[string]$_.InstanceID
        Name=[string]$_.ElementName
        Created=if($_.CreationTime){ [int64]([DateTimeOffset]$_.CreationTime).ToUnixTimeSeconds() }else{ 0 }
      }
    } | ConvertTo-Json -Compress
  }
}`

// createSnapshotScript: %1=vmID (quoted; resolved via CIM), %2=snapshot name (quoted).
// Prefers Checkpoint-VM; falls back to Msvm_VirtualSystemSnapshotService.CreateSnapshot
// (the CIM fallback does not set a custom name).
const createSnapshotScript = `$id=%[1]s
$snapName=%[2]s
$vm = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_ComputerSystem -Filter "Caption='Virtual Machine'" | Where-Object { $_.Name -eq $id -or $_.ElementName -eq $id } | Select-Object -First 1
if(-not $vm){ throw "VM $id not found" }
$name=$vm.ElementName
$ok=$false
if($name -and (Get-Command Checkpoint-VM -ErrorAction SilentlyContinue)){
  try { Checkpoint-VM -Name $name -SnapshotName $snapName -ErrorAction Stop; $ok=$true } catch {}
}
if(-not $ok){
  $svc = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_VirtualSystemSnapshotService -ErrorAction Stop | Select-Object -First 1
  $r = Invoke-CimMethod -InputObject $svc -MethodName CreateSnapshot -Arguments @{AffectedSystem=$vm; SnapshotSettings=$null} -ErrorAction Stop
  if($r.ReturnValue -ne 0 -and $r.ReturnValue -ne 4096){ throw "CreateSnapshot failed (ReturnValue=$($r.ReturnValue))" }
}`

// setCurrentSnapshotScript: %1=vmID (quoted; resolved via CIM), %2=snapshot id/name (quoted).
// Prefers Restore-VMSnapshot; falls back to Msvm_VirtualSystemSnapshotService.ApplySnapshot.
const setCurrentSnapshotScript = `$id=%[1]s
$snapId=%[2]s
$vm = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_ComputerSystem -Filter "Caption='Virtual Machine'" | Where-Object { $_.Name -eq $id -or $_.ElementName -eq $id } | Select-Object -First 1
if(-not $vm){ throw "VM $id not found" }
$name=$vm.ElementName
$ok=$false
if($name -and (Get-Command Restore-VMSnapshot -ErrorAction SilentlyContinue)){
  $s=$null
  try { $s=Get-VMSnapshot -VMName $name -Id $snapId -ErrorAction Stop } catch {}
  if(-not $s){ try { $s=Get-VMSnapshot -VMName $name -Name $snapId -ErrorAction Stop } catch {} }
  if($s){ try { Restore-VMSnapshot -VMSnapshot $s -Confirm:$false -ErrorAction Stop; $ok=$true } catch {} }
}
if(-not $ok){
  $snap = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_VirtualSystemSettingData | Where-Object { $_.InstanceID -eq $snapId -or $_.ElementName -eq $snapId } | Select-Object -First 1
  if(-not $snap){ throw "Snapshot $snapId not found" }
  $svc = Get-CimInstance -Namespace root\virtualization\v2 -ClassName Msvm_VirtualSystemSnapshotService -ErrorAction Stop | Select-Object -First 1
  $r = Invoke-CimMethod -InputObject $svc -MethodName ApplySnapshot -Arguments @{Snapshot=$snap} -ErrorAction Stop
  if($r.ReturnValue -ne 0 -and $r.ReturnValue -ne 4096){ throw "ApplySnapshot failed (ReturnValue=$($r.ReturnValue))" }
}`

// ---------------------------------------------------------------------------
// JSON decode shapes + helpers
// ---------------------------------------------------------------------------

// psHost maps a Get-VMHost JSON object.
type psHost struct {
	ComputerName      string `json:"ComputerName"`
	LogicalProcessors int    `json:"LogicalProcessors"`
	MemoryBytes       int64  `json:"MemoryBytes"`
}

// psVM maps a Get-VM JSON object (flat — nested disks/NICs flattened to first items).
type psVM struct {
	Id         string `json:"Id"`
	Name       string `json:"Name"`
	State      string `json:"State"`
	VCPUs      int    `json:"VCPUs"`
	MemoryMB   int64  `json:"MemoryMB"`
	Generation int    `json:"Generation"`
	Path       string `json:"Path"`
	Created    int64  `json:"Created"`
	DiskPath   string `json:"DiskPath"`
	NicMac     string `json:"NicMac"`
	NicSwitch  string `json:"NicSwitch"`
}

// toNative converts a PowerShell VM object into the Hyper-V-native struct consumed by
// the Provider's normalization core. The state STRING from Get-VM is mapped back to the
// Msvm_ComputerSystem.EnabledState int so normalizeState() works unchanged.
func (p psVM) toNative(hostID string) *hypervVM {
	vm := &hypervVM{
		VMID:       strings.TrimSpace(p.Id),
		Name:       strings.TrimSpace(p.Name),
		State:      parsePSState(p.State),
		HostID:     hostID,
		VCPUs:      p.VCPUs,
		MemoryMB:   p.MemoryMB,
		Generation: p.Generation,
		Created:    p.Created,
	}
	if dp := strings.TrimSpace(p.DiskPath); dp != "" {
		vm.Disks = append(vm.Disks, hypervDisk{Index: 0, Label: "Hard Drive 0", Path: dp, Format: vp.DiskVHDX})
	}
	if strings.TrimSpace(p.NicMac) != "" || strings.TrimSpace(p.NicSwitch) != "" {
		vm.NICs = append(vm.NICs, hypervNIC{
			Index:     0,
			MAC:       formatMAC(p.NicMac),
			SwitchID:  strings.TrimSpace(p.NicSwitch),
			Connected: true,
		})
	}
	return vm
}

// psVolume maps a Get-Volume JSON object.
type psVolume struct {
	Drive     string `json:"Drive"`
	Label     string `json:"Label"`
	SizeBytes int64  `json:"SizeBytes"`
	FreeBytes int64  `json:"FreeBytes"`
}

// psSwitch maps a Get-VMSwitch JSON object.
type psSwitch struct {
	Name   string `json:"Name"`
	Type   string `json:"Type"`
	Adapter string `json:"Adapter"`
}

// psCluster maps a Get-Cluster JSON object.
type psCluster struct {
	Name  string   `json:"Name"`
	Nodes []string `json:"Nodes"`
}

// psSnapshot maps a Get-VMSnapshot JSON object.
type psSnapshot struct {
	Id      string `json:"Id"`
	Name    string `json:"Name"`
	Created int64  `json:"Created"`
}

// parsePSState maps a VM state token to the package enabledState int so the existing
// normalizeState() -> vp.VMState mapping is reused unchanged. It accepts BOTH:
//   - the native CIM integer (Msvm_ComputerSystem.EnabledState) as a decimal string
//     ("2","3","32769",...), which is what the CIM-backed inventory emits;
//   - the Get-VM State keyword ("Running","Off","Saved","Paused",...), retained so a
//     future cmdlet path or test fixture still maps cleanly.
func parsePSState(s string) enabledState {
	s = strings.TrimSpace(s)
	if n, err := strconv.Atoi(s); err == nil {
		st := enabledState(n)
		switch st {
		case enabledRunning, enabledStopped, enabledPaused, enabledStarting,
			enabledSaved, enabledStopping, enabledPausing, enabledResuming:
			return st
		}
		return enabledState(0) // unknown CIM value -> normalizeState => vp.StateUnknown
	}
	switch strings.ToLower(s) {
	case "running":
		return enabledRunning
	case "off":
		return enabledStopped
	case "saved":
		return enabledSaved
	case "paused":
		return enabledPaused
	case "starting":
		return enabledStarting
	case "stopping":
		return enabledStopping
	case "pausing":
		return enabledPausing
	case "resuming":
		return enabledResuming
	case "reset":
		return enabledRunning
	default:
		return enabledState(0) // -> normalizeState maps unknown to vp.StateUnknown
	}
}

// formatMAC normalizes a Hyper-V MAC ("00155D000001") to colon form ("00:15:5D:00:00:01").
func formatMAC(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.ContainsAny(s, ":-") {
		return s
	}
	if len(s) != 12 {
		return s
	}
	var b strings.Builder
	for i := 0; i < 12; i += 2 {
		if b.Len() > 0 {
			b.WriteByte(':')
		}
		b.WriteString(s[i : i+2])
	}
	return b.String()
}

// parsePSJSONList normalizes a PowerShell ConvertTo-Json stdout into a slice of raw JSON
// objects. PowerShell emits a bare object for a single result, an array for several, an
// empty string (or "null") for none — all are reduced to a flat slice (nil if empty).
func parsePSJSONList(stdout string) ([]json.RawMessage, error) {
	s := strings.TrimSpace(stdout)
	if s == "" || s == "null" {
		return nil, nil
	}
	var arr []json.RawMessage
	if err := json.Unmarshal([]byte(s), &arr); err == nil {
		return arr, nil
	}
	var single json.RawMessage
	if err := json.Unmarshal([]byte(s), &single); err == nil {
		return []json.RawMessage{single}, nil
	}
	return nil, fmt.Errorf("invalid JSON from PowerShell: %s", truncate(s, 200))
}

// psQuote wraps a value in single quotes for a PowerShell string literal, doubling any
// embedded single quote (PowerShell single-quoted escaping) to prevent injection.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// truncate clamps a string to n visible bytes for safe inclusion in error messages.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
