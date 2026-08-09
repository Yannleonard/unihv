// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
package hyperv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// safeVMID matches a Hyper-V VM GUID (Msvm_ComputerSystem.Name). Every id that is
// interpolated into a WQL filter or a remote PowerShell script MUST pass this first:
// the backends' getVM also resolves a VM by its friendly NAME, which is operator
// controlled and may contain quotes, so "getVM found it" is NOT proof the value is
// safe to interpolate. Mirrors the outbound agent's identical guard
// (server/cmd/hyperv-agent/main_windows.go).
var safeVMID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// wqlEscape escapes a string for safe inclusion inside a single-quoted WQL string
// literal. WQL treats backslash as an escape character and single quote as the
// string delimiter, so both must be escaped to prevent WQL injection via
// attacker-controlled identifiers (e.g. a VM/snapshot id from a URL param). Without
// this, an id such as `x' OR Name LIKE '%` would broaden the query's target set —
// dangerous on the lifecycle paths (DestroySystem / RequestStateChange / snapshot)
// and on the console paths (framebuffer/keystrokes of ANOTHER VM).
//
// Defined here (build-tag-free) rather than in live_windows.go because the WinRM
// backend builds CIM filters on non-Windows too.
func wqlEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}

// FullCaps is the realistic Hyper-V PLATFORM capability set — what a Hyper-V host
// with Failover Clustering can do: inventory reads (hosts/VMs/clusters/
// CSV+SMB storage/virtual switches), GetVM, full lifecycle (New-VM / Start-VM /
// Stop-VM / Restart-VM / Suspend(Save)-VM / Remove-VM / Set-VM), checkpoints +
// revert (Checkpoint-VM / Restore-VMSnapshot), clone (Export-VM + Import-VM),
// migration (Move-VM / Live Migration), disk export for V2V (Export-VM / VHDX),
// cluster topology (Failover Cluster), per-node state (MSCluster_Node), resource
// metering metrics (Measure-VM) and the WMI event stream (Msvm_* __InstanceModification
// events). All bits are therefore set.
//
// It is ALSO the matrix the in-memory WMI fake advertises verbatim, and there every bit
// is genuinely backed because the model IS the system of record. It is NOT what a live
// backend ends up advertising: New() clears, for a live backend, every bit whose
// transport seam that backend does not implement (see liveHonestCaps) — today CapMigrate,
// CapReconfigureVM and CapClone, which NO Hyper-V transport in this package backs.
const FullCaps = vp.CapListHosts | vp.CapListVMs | vp.CapGetVM | vp.CapListClusters |
	vp.CapListStorage | vp.CapListNetworks | vp.CapCreateVM | vp.CapPowerStart |
	vp.CapPowerStop | vp.CapPowerReset | vp.CapPowerSuspend | vp.CapDeleteVM |
	vp.CapReconfigureVM | vp.CapSnapshot | vp.CapRevertSnapshot | vp.CapClone |
	vp.CapMigrate | vp.CapExport | vp.CapClusterTopology | vp.CapNodeState |
	vp.CapMetrics | vp.CapEvents

// wmiBackend is the seam between the pure-Go normalization core and a concrete
// Hyper-V transport. The default build wires it to an in-memory WMI fake
// (simBackend, sim_backend.go) using WMI-style native structs — this runs CGO-free
// on Linux/alpine in CI. A real Windows-only WMI/PowerShell backend can be wired
// behind //go:build windows (live_windows.go) without touching this core and without
// adding any dependency to go.mod.
//
// Methods operate in Hyper-V/WMI-native terms (Msvm_* objects, EnabledState ints,
// VHDX paths, byte sizes); the Provider does all contract normalization and
// capability/error mapping.
type wmiBackend interface {
	// connection
	version() string
	healthy() bool
	close() error
	// isLive reports whether this is the REAL WMI transport (true) or the in-memory
	// sim/test fake (false). Used to gate operations — like ExportVM — that must
	// HARD-ERROR on a live host rather than fabricate a placeholder artifact.
	isLive() bool

	// inventory (WMI-native)
	listHosts() []*hypervHost
	getHost(hostID string) (*hypervHost, bool)
	listVMs() []*hypervVM
	getVM(vmID string) (*hypervVM, bool)
	listClusters() []*hypervCluster
	getCluster(clusterID string) (*hypervCluster, bool)
	listStorage() []*hypervStorage
	listSwitches() []*hypervSwitch

	// lifecycle
	createVM(vm *hypervVM) // New-VM / register
	destroyVM(vmID string) // Remove-VM
	// setState is the power-state write. It carries NO error return, so a refusal by
	// the real hypervisor is invisible THROUGH THIS SEAM. Backends able to report one
	// implement the optional powerBackend seam below, which Provider.PowerOp prefers.
	setState(vmID string, s enabledState)
	vmsOnHost(hostID string) int

	// checkpoints (Hyper-V snapshots)
	listSnapshots(vmID string) []vp.Snapshot
	createSnapshot(vmID string, snap vp.Snapshot)
	setCurrentSnapshot(vmID, snapID string) bool
}

// resetBackend is the OPTIONAL seam a wmiBackend may satisfy to perform a REAL hard
// reset (power-cycle) of a VM. It exists because setState above cannot express a reset:
// a reset is not a target EnabledState the VM settles into, it is a transition, and
// setState carries no error return so a refusal by the hypervisor would be invisible.
//
// Both LIVE backends implement it — Msvm_ComputerSystem.RequestStateChange with
// RequestedState=10 (Reboot, i.e. the Hyper-V hard reset) on the windows COM build, and
// `Restart-VM -Force` with the same CIM method as fallback on the WinRM build. The
// in-memory simBackend does not; PowerOp then models the reset as a state transition on
// the fake (see PowerOp), which claims nothing about a real host.
type resetBackend interface {
	// resetVM hard-resets vmID, returning the REAL hypervisor error when the request is
	// refused (e.g. the VM is off — a reset is NOT a start), so PowerOp can fail instead
	// of reporting success for something that did not happen.
	resetVM(vmID string) error
}

// powerBackend is the OPTIONAL seam a wmiBackend may satisfy to perform a power-state
// change whose FAILURE reaches the caller. The core wmiBackend.setState returns nothing,
// so on a live transport a refused Start-VM / Stop-VM / Save-VM (the guest refuses to
// shut down, the VM is already in that state, the WinRM credentials expired, ...) was
// swallowed and Provider.PowerOp still handed back a TaskSucceeded. That is the
// fake-success the capability audit flagged as the common root of findings 14/15/16
// (docs/AUDIT-CAPABILITES-2026-08-08.md): live_winrm.go parked the failure in
// w.lastErr, a field read NOWHERE in the repository.
//
// Implemented by BOTH live transports: the WinRM one (live_winrm.go — the
// Linux-container production path selected by hvconnect/factory_other.go) and the
// Windows COM/WMI one (live_windows.go, //go:build windows — the build the outbound
// agent runs on the customer host). The COM backend discarded the
// Msvm_ComputerSystem.RequestStateChange ReturnValue entirely until it grew setStateErr,
// which meant a refused start/stop/save was reported as a succeeded task on precisely
// the host this seam matters most for. The in-memory simBackend does not implement it and
// does not need to: its model is the system of record, so a state write cannot fail —
// and applyState refuses outright for any LIVE backend that lacks the seam, so a future
// transport cannot regress into the silent path.
type powerBackend interface {
	// setStateErr applies the target EnabledState and returns the REAL transport or
	// hypervisor error when the request is refused, so PowerOp can fail the task instead
	// of reporting a power change that never happened.
	setStateErr(vmID string, s enabledState) error
}

// migrateBackend is the OPTIONAL seam a wmiBackend may satisfy to perform a REAL Hyper-V
// migration — Move-VM / Live Migration, i.e.
// Msvm_VirtualSystemMigrationService.MigrateVirtualSystemToHost. NO Hyper-V transport in
// this package implements it today (neither the COM/WMI backend nor the WinRM one), which
// is exactly why Provider.MigrateVM hard-errors on any live backend and why New() clears
// CapMigrate for live backends (liveHonestCaps).
//
// It is declared with an error return precisely because the core wmiBackend seam has
// none: a migration that fails must be able to say so. The shape is copied verbatim from
// the seam of the same name in esxi (live_vsphere.go, RelocateVM_Task) and xen
// (live_xapi.go, VM.pool_migrate), so wiring a real Hyper-V transport later is a drop-in.
type migrateBackend interface {
	// migrateVM moves vmID onto targetHost (a Hyper-V host / failover-cluster node id),
	// honouring opts.Live (Live Migration vs a quick/cold move) and opts.TargetStorage
	// (storage migration). A transport error or a WMI ReturnValue refusal must surface as
	// a mapped contract sentinel — never a fabricated success.
	migrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) error
}

// reconfigureBackend is the OPTIONAL seam a wmiBackend may satisfy to perform a REAL VM
// reconfiguration: Msvm_VirtualSystemManagementService.ModifySystemSettings for the VM's
// Msvm_VirtualSystemSettingData, plus ModifyResourceSettings / AddResourceSettings for
// the vCPU (Msvm_ProcessorSettingData), memory (Msvm_MemorySettingData), VHDX
// (Msvm_StorageAllocationSettingData) and synthetic-NIC
// (Msvm_SyntheticEthernetPortSettingData) resources — the WMI behind Set-VM /
// Add-VMHardDiskDrive / Add-VMNetworkAdapter.
//
// NO Hyper-V transport in this package implements it today, so Provider.ReconfigureVM
// hard-errors on any live backend and New() clears CapReconfigureVM for live backends
// (liveHonestCaps). Writing those WMI calls is a separate, later wave; the deliverable
// here is only that the provider stops reporting a reconfiguration it never performed.
type reconfigureBackend interface {
	// reconfigureVM applies spec to vmID on the real host and returns the REAL error when
	// the hypervisor refuses (e.g. a vCPU count above the host's logical processors, or a
	// memory change on a running VM that has no Dynamic Memory).
	reconfigureVM(ctx context.Context, vmID string, spec vp.VMReconfigureSpec) error
}

// cloneBackend is the OPTIONAL seam a wmiBackend may satisfy to perform a REAL Hyper-V
// clone — Export-VM followed by Import-VM -Copy -GenerateNewId, i.e. a genuine copy of
// the source VM's VHDX files plus a new VM identity (new VM GUID, new MAC addresses).
//
// NO Hyper-V transport in this package implements it: neither backend copies a single
// byte of VHDX. Provider.Clone therefore hard-errors on any live backend and New()
// clears CapClone for live backends (liveHonestCaps). What Clone did until 2026-08-09
// was DefineSystem(settings, nil, nil) from a deep copy of the in-memory *hypervVM: on a
// live host that registered a VM with NO disks at all — an empty machine reported as a
// successful clone (audit finding §6).
//
// It is declared with an error return, and returns the identifier the HYPERVISOR
// assigned, because the core wmiBackend seam can express neither: a clone that fails
// must be able to say so, and Task.EntityID must name an object that exists (the local
// "vm-N" counter this method used before names nothing — audit finding §15).
type cloneBackend interface {
	// cloneVM copies srcVMID into a new VM per spec and returns the new VM's real
	// identifier (Msvm_ComputerSystem.Name). A transport error or a WMI ReturnValue
	// refusal must surface as a mapped contract sentinel — never a fabricated success.
	cloneVM(ctx context.Context, srcVMID string, spec vp.CloneSpec) (string, error)
}

// Provider is the Microsoft Hyper-V HypervisorProvider. The core is CGO-free; the
// Hyper-V/WMI-specific bits live behind the wmiBackend seam.
type Provider struct {
	id   string
	kind vp.HypervisorKind
	caps vp.CapabilityMatrix

	backend wmiBackend
	tracker *vp.TaskTracker

	mu     sync.Mutex
	seq    int64
	closed bool
}

// Option configures a Provider.
type Option func(*Provider)

// WithCaps overrides the capability matrix (default: FullCaps). Used by tests to confirm
// capability gating returns ErrUnsupported for undeclared operations, and by the live
// constructors to pass their build-specific liveFullCaps. Note that New() may still
// REMOVE bits from whatever is passed here (see liveHonestCaps): this option can narrow
// the matrix, never make the provider promise more than the backend implements.
func WithCaps(c vp.CapabilityMatrix) Option { return func(p *Provider) { p.caps = c } }

// WithBackend injects a wmiBackend (default in the default build: a seeded in-memory
// WMI fake). Live Windows transport is injected via the windows build.
func WithBackend(b wmiBackend) Option { return func(p *Provider) { p.backend = b } }

// New constructs a Hyper-V provider. With no WithBackend option it uses the seeded
// in-memory WMI fake so it can be constructed in tests without a Hyper-V host (and
// CGO-free on Linux).
func New(id string, opts ...Option) *Provider {
	p := &Provider{
		id:      id,
		kind:    vp.KindHyperV,
		caps:    FullCaps,
		tracker: vp.NewTaskTracker(),
	}
	for _, o := range opts {
		o(p)
	}
	if p.backend == nil {
		p.backend = newSimBackend()
	}
	// Applied AFTER the options so it sees the final backend AND the final matrix
	// (NewWinRM/NewLiveRemote pass WithCaps(liveFullCaps) + WithBackend together).
	p.caps = liveHonestCaps(p.caps, p.backend)
	return p
}

// liveHonestCaps clears, for a LIVE backend, every capability bit that no transport code
// backs on this build. A capability bit is a PROMISE: the UI derives its affordances from
// the token list (ui/src/lib/rbac.ts) and the API gates on the same bit, so advertising a
// bit nothing implements produces an enabled button that fails on click. Removing the bit
// greys the affordance out with a reason instead — the outcome the capability audit asks
// for (docs/AUDIT-CAPABILITES-2026-08-08.md).
//
// This lives in the build-tag-free core deliberately, so it holds on BOTH builds without
// either liveFullCaps constant having to know: the Windows COM/WMI backend
// (live_windows.go, liveFullCaps = FullCaps | console/network/storage extras) and the
// WinRM backend (live_winrm.go) are filtered by the same rule. The in-memory fake is
// untouched — isLive()==false — because there the model IS the system of record, so its
// migrate/reconfigure genuinely do what they say and the conformance suite keeps
// exercising them.
//
// Cleared today, in every case because the seam has ZERO implementations in this package:
//   - CapMigrate — no migrateBackend: no Move-VM and no
//     Msvm_VirtualSystemMigrationService call exists anywhere here.
//   - CapReconfigureVM — no reconfigureBackend: no ModifySystemSettings /
//     ModifyResourceSettings call exists anywhere here.
//   - CapClone — no cloneBackend: no Export-VM/Import-VM and no VHDX copy exists
//     anywhere here, so a "clone" on a real host produced a VM with no disks.
//
// Each bit comes back automatically the day a backend implements the matching seam; no
// constant has to be edited.
func liveHonestCaps(caps vp.CapabilityMatrix, b wmiBackend) vp.CapabilityMatrix {
	if !b.isLive() {
		return caps
	}
	if _, ok := b.(migrateBackend); !ok {
		caps &^= vp.CapMigrate
	}
	if _, ok := b.(reconfigureBackend); !ok {
		caps &^= vp.CapReconfigureVM
	}
	if _, ok := b.(cloneBackend); !ok {
		caps &^= vp.CapClone
	}
	return caps
}

func (p *Provider) nextID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, atomic.AddInt64(&p.seq, 1))
}

// applyState performs a power-state write, PREFERRING the optional powerBackend seam so
// a refusal by the real hypervisor reaches the caller instead of being discarded.
//
// A nil return means different things per backend, and the difference is deliberate, not
// hidden: with powerBackend it means the host accepted the request (the WinRM script
// throws on a non-zero RequestStateChange ReturnValue); without it — the in-memory fake,
// where a state write cannot fail, and the Windows COM backend, which does not check its
// ReturnValue yet — it means only that the call was ISSUED.
func (p *Provider) applyState(vmID string, s enabledState) error {
	if pb, ok := p.backend.(powerBackend); ok {
		return pb.setStateErr(vmID, s)
	}
	// A LIVE backend without the seam would silently report success for a refused power
	// change — the exact fabrication this seam exists to remove. Only the in-memory sim
	// backend, whose setState cannot fail, is allowed through the void path. Mirrors the
	// live-path guard esxi applies to its own optional seams.
	if p.backend.isLive() {
		return fmt.Errorf("hyperv: power change on VM %s refused: this live backend does not implement setStateErr, so a refusal could not be detected", vmID)
	}
	p.backend.setState(vmID, s)
	return nil
}

// finishTask records a synchronous-but-async-shaped successful task.
func (p *Provider) finishTask(kind, entityID string) *vp.Task {
	now := time.Now().UTC()
	t := p.tracker.Start(p.nextID("task"), kind, p.id, entityID, now)
	return p.tracker.Finish(t.ID, vp.TaskSucceeded, "", now)
}

// --- identity / health ---

func (p *Provider) Kind() vp.HypervisorKind           { return p.kind }
func (p *Provider) ID() string                        { return p.id }
func (p *Provider) Capabilities() vp.CapabilityMatrix { return p.caps }

func (p *Provider) HealthCheck(ctx context.Context) (vp.HealthStatus, error) {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed || !p.backend.healthy() {
		return vp.HealthStatus{Healthy: false, Message: "Hyper-V WMI connection unavailable",
			CheckedAt: time.Now().UTC()}, nil
	}
	return vp.HealthStatus{Healthy: true, Version: p.backend.version(),
		CheckedAt: time.Now().UTC()}, nil
}

func (p *Provider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return p.backend.close()
}

// --- inventory ---

func (p *Provider) ListHosts(ctx context.Context) ([]vp.Host, error) {
	if !p.caps.Has(vp.CapListHosts) {
		return nil, vp.ErrUnsupported
	}
	hosts := p.backend.listHosts()
	out := make([]vp.Host, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, p.normalizeHost(h))
	}
	return out, nil
}

func (p *Provider) ListVMs(ctx context.Context, opts vp.ListOptions) ([]vp.VM, error) {
	if !p.caps.Has(vp.CapListVMs) {
		return nil, vp.ErrUnsupported
	}
	vms := p.backend.listVMs()
	out := make([]vp.VM, 0, len(vms))
	for _, vm := range vms {
		v := p.normalizeVM(vm)
		if opts.HostID != "" && v.HostID != opts.HostID {
			continue
		}
		if opts.ClusterID != "" && v.ClusterID != opts.ClusterID {
			continue
		}
		if opts.State != "" && v.State != opts.State {
			continue
		}
		if !labelsMatch(v.Labels, opts.Labels) {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

func (p *Provider) GetVM(ctx context.Context, id string) (*vp.VMDetail, error) {
	if !p.caps.Has(vp.CapGetVM) {
		return nil, vp.ErrUnsupported
	}
	vm, ok := p.backend.getVM(id)
	if !ok {
		return nil, vp.ErrNotFound
	}
	v := p.normalizeVM(vm)
	// Raw mirrors what a Hyper-V WMI inspect would surface (Msvm_ComputerSystem +
	// associated setting data).
	raw, _ := json.Marshal(map[string]any{
		"__class":            "Msvm_ComputerSystem",
		"Name":               vm.VMID,
		"ElementName":        vm.Name,
		"EnabledState":       int(vm.State),
		"VirtualQuantityCPU": vm.VCPUs,
		"MemoryMB":           vm.MemoryMB,
		"Generation":         vm.Generation,
		"GuestOS":            vm.GuestOS,
		"HostName":           vm.HostID,
		"ClusterName":        vm.ClusterID,
	})
	return &vp.VMDetail{VM: v, Raw: raw}, nil
}

func (p *Provider) ListClusters(ctx context.Context) ([]vp.Cluster, error) {
	if !p.caps.Has(vp.CapListClusters) {
		return nil, vp.ErrUnsupported
	}
	cls := p.backend.listClusters()
	out := make([]vp.Cluster, 0, len(cls))
	for _, c := range cls {
		out = append(out, p.normalizeCluster(c))
	}
	return out, nil
}

func (p *Provider) ListStorage(ctx context.Context) ([]vp.StoragePool, error) {
	if !p.caps.Has(vp.CapListStorage) {
		return nil, vp.ErrUnsupported
	}
	sts := p.backend.listStorage()
	out := make([]vp.StoragePool, 0, len(sts))
	for _, s := range sts {
		out = append(out, p.normalizeStorage(s))
	}
	return out, nil
}

func (p *Provider) ListNetworks(ctx context.Context) ([]vp.Network, error) {
	if !p.caps.Has(vp.CapListNetworks) {
		return nil, vp.ErrUnsupported
	}
	sws := p.backend.listSwitches()
	out := make([]vp.Network, 0, len(sws))
	for _, s := range sws {
		out = append(out, p.normalizeSwitch(s))
	}
	return out, nil
}

// --- lifecycle ---

func (p *Provider) CreateVM(ctx context.Context, spec vp.VMSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapCreateVM) {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(spec.Name) == "" || spec.VCPUs <= 0 || spec.MemoryMB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	vmID := p.nextID("vm")
	gen := 1
	if spec.Firmware == vp.FirmwareUEFI || spec.Firmware == "" {
		gen = 2 // default to Generation 2 (UEFI) for new VMs
	}
	vm := &hypervVM{
		VMID:       vmID,
		Name:       spec.Name,
		State:      enabledStopped, // newly created VMs are off
		HostID:     spec.HostID,
		ClusterID:  spec.ClusterID,
		VCPUs:      spec.VCPUs,
		MemoryMB:   spec.MemoryMB,
		GuestOS:    spec.GuestOS,
		Firmware:   spec.Firmware,
		Generation: gen,
		Labels:     spec.Labels,
		Created:    time.Now().UTC().Unix(),
	}
	for i, d := range spec.Disks {
		vm.Disks = append(vm.Disks, hypervDisk{
			Index:     i,
			Label:     fmt.Sprintf("Hard Drive %d", i),
			Path:      fmt.Sprintf("%s\\%s\\%s_%d.vhdx", csvOrDefault(d.StorageID), spec.Name, spec.Name, i),
			StorageID: d.StorageID,
			Format:    diskFormatOrDefault(d.Format),
			SizeBytes: int64(d.CapacityGB * bytesPerGB),
		})
	}
	for i, n := range spec.NICs {
		vm.NICs = append(vm.NICs, hypervNIC{
			Index:     i,
			MAC:       n.MAC,
			SwitchID:  n.NetworkID,
			Connected: true,
		})
	}
	p.backend.createVM(vm)
	return p.finishTask("createVM", vmID), nil
}

func (p *Provider) PowerOp(ctx context.Context, vmID string, op vp.PowerOp) (*vp.Task, error) {
	if !op.Valid() {
		return nil, vp.ErrInvalidSpec
	}
	if !p.caps.Has(vp.PowerOpCapability(op)) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getVM(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	switch op {
	case vp.PowerStart, vp.PowerResume:
		// Start-VM / resume from Saved -> Enabled (running).
		if err := p.applyState(vmID, enabledRunning); err != nil {
			return nil, err
		}
	case vp.PowerReset:
		// A reset is NOT a start. This branch used to be merged with PowerStart, which
		// meant a reset on a RUNNING VM asked for the state it was already in:
		// RequestStateChange(2) is rejected by Hyper-V, the return value was discarded,
		// and the user got "reset succeeded" while nothing rebooted. The real transition
		// lives behind the resetBackend seam (RequestStateChange(10 = Reboot) on the
		// windows COM build; Restart-VM -Force over WinRM), and its error is propagated.
		if rb, ok := p.backend.(resetBackend); ok {
			if err := rb.resetVM(vmID); err != nil {
				return nil, err
			}
			break
		}
		if p.backend.isLive() {
			// A live transport with no reset implementation must not pretend — same rule
			// as ExportVM below: hard-error rather than report a success for a no-op.
			return nil, fmt.Errorf("%w: hyperv live backend implements no VM reset", vp.ErrUnsupported)
		}
		// SIM/TEST backend (isLive()==false): there is no real machine to power-cycle, so
		// the modeled VM simply ends up running — the fake's honest model of a reset.
		p.backend.setState(vmID, enabledRunning)
	case vp.PowerStop:
		// Stop-VM (guest shutdown) / power off -> Disabled (stopped).
		if err := p.applyState(vmID, enabledStopped); err != nil {
			return nil, err
		}
	case vp.PowerSuspend:
		// Suspend-VM / Save-VM -> Saved (memory state saved to disk).
		if err := p.applyState(vmID, enabledSaved); err != nil {
			return nil, err
		}
	}
	return p.finishTask("powerOp", vmID), nil
}

func (p *Provider) DeleteVM(ctx context.Context, vmID string, opts vp.DeleteOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapDeleteVM) {
		return nil, vp.ErrUnsupported
	}
	vm, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if vm.Protected {
		return nil, vp.ErrConflict
	}
	if normalizeState(vm.State) == vp.StateRunning && !opts.Force {
		return nil, vp.ErrConflict
	}
	// DeleteDisks on a LIVE host: REFUSE. Both live transports deregister the VM and
	// nothing else — the COM one calls Msvm_VirtualSystemManagementService.DestroySystem
	// (live_windows.go destroyVM) and the WinRM one runs Remove-VM / DestroySystem
	// (live_winrm.go destroyVM, whose own comment states "Does NOT delete the VHDX files
	// on disk"). Neither enumerates Msvm_StorageAllocationSettingData.HostResource and
	// neither deletes a file. The option was accepted, persisted and displayed by the UI,
	// and honoured by nobody (audit finding §7): the operator ticked "also delete the
	// disks", got a success, and the VHDX files stayed on the CSV consuming space nobody
	// tracks any more. Refusing names the gap; deleting the VM anyway would silently
	// perform a DIFFERENT operation from the one requested.
	//
	// DeleteDisks:false is honoured exactly as asked on both transports — that IS what
	// Remove-VM / DestroySystem does — so the common path is unaffected.
	if opts.DeleteDisks && p.backend.isLive() {
		return nil, fmt.Errorf(
			"%w: hyperv cannot delete a VM's virtual hard disks: Remove-VM / DestroySystem "+
				"only deregisters the VM and no VHDX deletion is implemented on this build; "+
				"VM %s was NOT deleted. Re-run without deleteDisks to remove the VM and delete "+
				"its VHDX files manually", vp.ErrUnsupported, vmID)
	}
	// Force on a running VM stops it first (Stop-VM -Force). A REFUSED stop aborts the
	// delete: Remove-VM / DestroySystem on a still-running VM fails anyway, and reporting
	// a deletion that did not happen is the same fake success this provider is being
	// cleaned of. Only the powerBackend transports can detect the refusal (see
	// applyState); the others behave exactly as before.
	if normalizeState(vm.State) == vp.StateRunning && opts.Force {
		if err := p.applyState(vmID, enabledStopped); err != nil {
			return nil, err
		}
	}
	p.backend.destroyVM(vmID)
	return p.finishTask("deleteVM", vmID), nil
}

func (p *Provider) ReconfigureVM(ctx context.Context, vmID string, spec vp.VMReconfigureSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapReconfigureVM) {
		return nil, vp.ErrUnsupported
	}
	vm, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	// Spec validation runs BEFORE the transport gate so a nonsensical request stays a
	// 422 ErrInvalidSpec rather than being reported as "unsupported".
	if spec.VCPUs != nil && *spec.VCPUs <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	if spec.MemoryMB != nil && *spec.MemoryMB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	// LIVE path: a real Hyper-V host is attached, so the reconfiguration must be written
	// through the reconfigureBackend transport (ModifySystemSettings /
	// ModifyResourceSettings). Until 2026-08-09 this method fell straight into the block
	// below and mutated the *hypervVM returned by getVM — which on BOTH live backends is a
	// throwaway struct rebuilt from WMI/CIM on every call (live_winrm.go listVMs,
	// live_windows.go query). The mutation was discarded by the next read and the caller
	// still received TaskSucceeded (audit finding §12).
	//
	// NO backend implements the seam yet, so on a live host this hard-errors — the same
	// rule ExportVM (further down this file) is locked to by
	// TestExportVM_LivePathNeverPlaceholder. New()
	// additionally clears CapReconfigureVM for live backends, so in practice the cap gate
	// at the top of this function fires first and the UI never offers the action; this
	// branch is the defence-in-depth that guarantees no build can ever fake the write.
	if rb, wired := p.backend.(reconfigureBackend); wired {
		if err := rb.reconfigureVM(ctx, vmID, spec); err != nil {
			return nil, err
		}
		return p.finishTask("reconfigureVM", vmID), nil
	}
	if p.backend.isLive() {
		return nil, fmt.Errorf(
			"%w: hyperv VM reconfiguration is not implemented on this build "+
				"(Msvm_VirtualSystemManagementService ModifySystemSettings / ModifyResourceSettings); "+
				"VM %s was NOT modified", vp.ErrUnsupported, vmID)
	}
	// SIM/TEST backend only (isLive()==false): the in-memory model IS the inventory and
	// getVM hands back the model's own record, so mutating it here IS the reconfiguration
	// and every subsequent read observes it.
	if spec.VCPUs != nil {
		vm.VCPUs = *spec.VCPUs
	}
	if spec.MemoryMB != nil {
		vm.MemoryMB = *spec.MemoryMB
	}
	for i, d := range spec.AddDisks {
		vm.Disks = append(vm.Disks, hypervDisk{
			Index:     len(vm.Disks) + i,
			Label:     fmt.Sprintf("Hard Drive %d", len(vm.Disks)+i),
			Path:      fmt.Sprintf("%s\\%s\\%s_add%d.vhdx", csvOrDefault(d.StorageID), vm.Name, vm.Name, i),
			StorageID: d.StorageID,
			Format:    diskFormatOrDefault(d.Format),
			SizeBytes: int64(d.CapacityGB * bytesPerGB),
		})
	}
	for i, n := range spec.AddNICs {
		vm.NICs = append(vm.NICs, hypervNIC{
			Index:     len(vm.NICs) + i,
			MAC:       n.MAC,
			SwitchID:  n.NetworkID,
			Connected: true,
		})
	}
	if spec.Labels != nil {
		if vm.Labels == nil {
			vm.Labels = map[string]string{}
		}
		for k, val := range spec.Labels {
			vm.Labels[k] = val
		}
	}
	return p.finishTask("reconfigureVM", vmID), nil
}

// --- checkpoints (snapshots) & clones ---

func (p *Provider) Snapshot(ctx context.Context, vmID string, opts vp.SnapshotOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getVM(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	// Checkpoint-VM: a running VM produces a "production" or "standard" checkpoint
	// (HasMemory true when including live memory state).
	snap := vp.Snapshot{
		ID:          p.nextID("checkpoint"),
		VMID:        vmID,
		Name:        opts.Name,
		Description: opts.Description,
		HasMemory:   opts.Memory,
		IsCurrent:   true,
		CreatedAt:   time.Now().UTC(),
	}
	p.backend.createSnapshot(vmID, snap)
	return p.finishTask("snapshot", vmID), nil
}

func (p *Provider) RevertSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapRevertSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getVM(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	// Restore-VMSnapshot to the named checkpoint.
	if !p.backend.setCurrentSnapshot(vmID, snapID) {
		return nil, vp.ErrNotFound
	}
	return p.finishTask("revertSnapshot", vmID), nil
}

func (p *Provider) ListSnapshots(ctx context.Context, vmID string) ([]vp.Snapshot, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getVM(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	return p.backend.listSnapshots(vmID), nil
}

func (p *Provider) Clone(ctx context.Context, vmID string, spec vp.CloneSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapClone) {
		return nil, vp.ErrUnsupported
	}
	src, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	// LIVE path: a real Hyper-V host is attached, so the copy must go through the
	// cloneBackend transport (Export-VM + Import-VM -Copy -GenerateNewId). Until
	// 2026-08-09 this method fell straight into the block below and handed the deep-copied
	// *hypervVM to createVM, which on both live backends is DefineSystem(settings, nil,
	// nil) / New-VM: the disk list was copied into a Go struct and then dropped on the
	// floor. The operator got "clone succeeded" and a brand-new EMPTY VM sharing none of
	// the source's data (audit finding §6) — and, when spec.PowerOn was set, that empty
	// VM was started.
	//
	// NO Hyper-V backend implements the seam yet, so on a live host this hard-errors —
	// exactly like MigrateVM and ExportVM above. New() also clears CapClone for live
	// backends, so the cap gate at the top normally fires first and the UI greys the
	// action out; this branch guarantees no build can fake the copy even if a matrix is
	// overridden.
	if cb, wired := p.backend.(cloneBackend); wired {
		newVMID, err := cb.cloneVM(ctx, vmID, spec)
		if err != nil {
			return nil, err
		}
		return p.finishTask("clone", newVMID), nil
	}
	if p.backend.isLive() {
		return nil, fmt.Errorf(
			"%w: hyperv VM clone is not implemented on this build "+
				"(Export-VM + Import-VM -Copy -GenerateNewId / VHDX copy); "+
				"VM %s was NOT cloned and no VM named %q was created",
			vp.ErrUnsupported, vmID, spec.Name)
	}
	// SIM/TEST backend only (isLive()==false): the in-memory model IS the inventory, so
	// registering a deep copy of the source record IS the clone — the copied disk list is
	// the clone's disk list, there are no files behind it to duplicate.
	newID := p.nextID("vm")
	clone := *src
	clone.VMID = newID
	clone.Name = spec.Name
	clone.Labels = cloneLabels(src.Labels)
	clone.Protected = false
	clone.State = enabledStopped
	if spec.PowerOn {
		clone.State = enabledRunning
	}
	if spec.HostID != "" {
		clone.HostID = spec.HostID
	}
	// deep-copy disks/NICs/IPs so the clone is independent
	clone.Disks = append([]hypervDisk(nil), src.Disks...)
	clone.NICs = append([]hypervNIC(nil), src.NICs...)
	clone.GuestIPs = append([]string(nil), src.GuestIPs...)
	p.backend.createVM(&clone)
	return p.finishTask("clone", newID), nil
}

// --- migration ---

func (p *Provider) MigrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapMigrate) {
		return nil, vp.ErrUnsupported
	}
	vm, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if _, ok := p.backend.getHost(targetHost); !ok {
		return nil, vp.ErrInvalidSpec
	}
	// LIVE path: a real Hyper-V host is attached, so the move must go through the
	// migrateBackend transport (Move-VM / Live Migration, i.e.
	// Msvm_VirtualSystemMigrationService.MigrateVirtualSystemToHost). Until 2026-08-09
	// this method only assigned targetHost onto the record returned by getVM, which on
	// BOTH live backends is a throwaway struct rebuilt from WMI/CIM on every call: the VM
	// never moved, the next inventory read showed it on the original node, and the task
	// was still reported TaskSucceeded (audit finding §4 — the same defect just fixed in
	// esxi, xen and kvm).
	//
	// NO Hyper-V backend implements the seam yet, so on a live host this hard-errors —
	// exactly like ExportVM just below, whose behaviour is locked by
	// TestExportVM_LivePathNeverPlaceholder. New() also clears CapMigrate for live
	// backends, so the cap gate at the top normally fires first and the UI greys the
	// action out; this branch guarantees no build can fake the move even if a matrix is
	// overridden.
	if mb, wired := p.backend.(migrateBackend); wired {
		if err := mb.migrateVM(ctx, vmID, targetHost, opts); err != nil {
			return nil, err
		}
		return p.finishTask("migrate", vmID), nil
	}
	if p.backend.isLive() {
		return nil, fmt.Errorf(
			"%w: hyperv live migration is not implemented on this build "+
				"(Move-VM / Msvm_VirtualSystemMigrationService.MigrateVirtualSystemToHost); "+
				"VM %s was NOT moved to host %s", vp.ErrUnsupported, vmID, targetHost)
	}
	// SIM/TEST backend only (isLive()==false): the in-memory model IS the inventory, so
	// re-placing the VM on the target node is the entire operation. getVM hands back the
	// model's own record there, so the mutation is visible to every subsequent read.
	vm.HostID = targetHost
	return p.finishTask("migrate", vmID), nil
}

// liveExportHook is the seam to the REAL (windows-tagged) VHDX exporter. It is nil on
// the default cross-platform build (which only ever constructs the sim backend, whose
// isLive() is false, so the hook is never consulted). The windows live backend
// (live_windows.go) installs the real implementation in init(). Keeping it a package
// var — rather than a method on the backend interface — avoids forcing every backend
// (incl. the sim) to carry an io-streaming export method while still guaranteeing the
// LIVE path can NEVER fall through to the sim placeholder below.
var liveExportHook func(ctx context.Context, p *Provider, vm *hypervVM, format vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error)

func (p *Provider) ExportVM(ctx context.Context, vmID string, format vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	if !p.caps.Has(vp.CapExport) {
		return nil, nil, vp.ErrUnsupported
	}
	if !format.Valid() {
		return nil, nil, vp.ErrInvalidSpec
	}
	vm, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, nil, vp.ErrNotFound
	}
	// LIVE path: a real WMI/Hyper-V connection is attached. Delegate to the REAL
	// VHDX-streaming exporter implemented in the windows-tagged live backend
	// (live_windows.go installs liveExportHook in init()). That path resolves the
	// VM's VHDX file(s) via Msvm_StorageAllocationSettingData.HostResource and streams
	// the real disk bytes — or returns a CLEAR error (never a placeholder). If for some
	// reason the hook is not wired (a live backend on a non-windows build — impossible
	// today, but defended against), HARD-ERROR rather than fabricate a stub: a backup /
	// V2V job must not record a worthless placeholder as SUCCESS (travaux.md §7.4).
	if p.backend.isLive() {
		if liveExportHook == nil {
			return nil, nil, fmt.Errorf("%w: hyperv live VHDX export not wired on this build", vp.ErrUnsupported)
		}
		return liveExportHook(ctx, p, vm, format)
	}
	// SIM/FAKE path (tests only, isLive()==false): stand in for an Export-VM streaming
	// the VM's VHDX disk(s) for V2V. This placeholder is NEVER reached on a live host.
	payload := fmt.Sprintf("HYPERVEXPORT\x00provider=%s\x00vm=%s\x00format=%s\n", p.id, vmID, format)
	info := &vp.ExportInfo{
		Format:     format,
		SizeBytes:  int64(len(payload)),
		DiskCount:  len(vm.Disks),
		SourceVMID: vmID,
		GuestOS:    vm.GuestOS,
		Firmware:   normalizeFirmware(vm),
	}
	return io.NopCloser(strings.NewReader(payload)), info, nil
}

// --- cluster & HA ---

func (p *Provider) GetClusterTopology(ctx context.Context, clusterID string) (*vp.Topology, error) {
	if !p.caps.Has(vp.CapClusterTopology) {
		return nil, vp.ErrUnsupported
	}
	cl, ok := p.backend.getCluster(clusterID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	top := &vp.Topology{ClusterID: clusterID, Placement: map[string]string{}}
	for _, hid := range cl.NodeIDs {
		if h, ok := p.backend.getHost(hid); ok {
			top.Nodes = append(top.Nodes, p.hostNodeState(h))
		}
	}
	for _, vm := range p.backend.listVMs() {
		if vm.ClusterID == clusterID {
			top.Placement[vm.VMID] = vm.HostID
		}
	}
	return top, nil
}

func (p *Provider) NodeState(ctx context.Context, nodeID string) (*vp.NodeState, error) {
	if !p.caps.Has(vp.CapNodeState) {
		return nil, vp.ErrUnsupported
	}
	h, ok := p.backend.getHost(nodeID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	ns := p.hostNodeState(h)
	return &ns, nil
}

// --- observability ---

// metricsBackend is the OPTIONAL seam a wmiBackend may satisfy to serve REAL
// Hyper-V WMI metrics. Exactly ONE backend implements it today: the live Windows
// COM/WMI backend (live_windows_metrics.go, //go:build windows — real perf counters
// from root\cimv2 Win32_PerfFormattedData_HyperV_*). Neither the in-memory simBackend
// nor the WinRM backend (live_winrm.go — the Linux-container transport that is the
// production path per hvconnect/factory_other.go) implements it. Defined here (not in
// the windows-tagged metrics file) so the GetMetrics type assertion compiles on the
// cross-platform build too.
//
// GetMetrics therefore has two other outcomes, and NEITHER invents numbers for a real
// host: a LIVE backend without this seam gets a hard error, and only the non-live sim
// backend gets the deterministic test fixture. The same rule holds inside the windows
// implementation: a stopped VM yields ZERO samples, an unreachable root\cimv2 yields
// ErrUnsupported, and a perf counter that publishes no instance for the VM yields an
// error naming the class — never a sample whose unread fields default to zero.
type metricsBackend interface {
	// metrics returns the real metric series for entityID (a VM GUID or host id).
	// ErrNotFound means the entity is unknown to this backend; an empty Samples
	// slice means the entity is known but has no data (e.g. the VM is not running
	// — a stopped VM yields ZERO samples, never fabricated).
	metrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error)
}

// eventBackend is the OPTIONAL seam a wmiBackend may satisfy to stream REAL
// Hyper-V events. The live (Windows) backend implements it (polling real
// Msvm_ComputerSystem EnabledState transitions); the simBackend does not
// (Provider.StreamEvents then uses the snapshot emitter). Defined here so the
// StreamEvents type assertion compiles on the cross-platform build too.
type eventBackend interface {
	streamEvents(ctx context.Context, providerID string, out chan<- vp.Event)
}

func (p *Provider) GetMetrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	if !p.caps.Has(vp.CapMetrics) {
		return nil, vp.ErrUnsupported
	}
	_, vmOK := p.backend.getVM(entityID)
	_, hostOK := p.backend.getHost(entityID)
	if !vmOK && !hostOK {
		return nil, vp.ErrNotFound
	}
	// LIVE path (windows build): the real WMI backend queries the root\cimv2 Hyper-V perf
	// counters. A non-running VM yields ZERO samples, an unreachable perf namespace yields
	// an error, and — since 2026-08-09 — a counter that publishes NO instance for the VM
	// also yields an error instead of a sample whose fields default to 0
	// (live_windows_metrics.go). That last case is not hypothetical: the four per-VM class
	// names that file queries have never been verified against a real Hyper-V host and the
	// audit reports them as wrong, so until the class list is measured on the reference
	// host the honest outcome of this path on a live VM may well be an ERROR. That is the
	// intended behaviour — an error degrades the Monitor tab, a zero corrupts the alarms.
	if mb, ok := p.backend.(metricsBackend); ok {
		return mb.metrics(ctx, entityID, window)
	}
	// LIVE backend WITHOUT the metrics seam — today the WinRM transport (live_winrm.go),
	// i.e. the Linux/container production path. HARD-ERROR here, exactly like ExportVM
	// above: the deterministic fixture below describes NO real host, and it does not stop
	// at the Monitor tab — GetMetrics also feeds the alarm engine (api/alarms.go), so a
	// synthetic 11%/16%/21% CPU ramp would arm or silence alarms on invented data. An
	// honest ErrUnsupported degrades the graph; a fabricated series corrupts the alarms.
	// (Wiring Win32_PerfFormattedData_HyperV_* over WinRM/PowerShell is the real fix and
	// is tracked in docs/AUDIT-CAPABILITES-2026-08-08.md; until it exists we refuse.)
	if p.backend.isLive() {
		return nil, fmt.Errorf(
			"%w: live Hyper-V metrics require the Windows WMI perf-counter backend "+
				"(root\\cimv2 Win32_PerfFormattedData_HyperV_*); the WinRM transport does not implement it",
			vp.ErrUnsupported)
	}
	// SIM/TEST path (isLive()==false, the in-memory WMI fake): a deterministic fixture
	// so the contract conformance suite can exercise the metrics surface without a
	// Hyper-V host. It is NEVER served for a real host — the isLive() gate above.
	base := window.Since
	if base.IsZero() {
		base = time.Now().Add(-5 * time.Minute).UTC()
	}
	step := window.StepSecond
	if step <= 0 {
		step = 30 // Hyper-V resource metering default sampling
	}
	series := &vp.MetricSeries{EntityID: entityID}
	for i := 0; i < 5; i++ {
		series.Samples = append(series.Samples, vp.MetricSample{
			Timestamp:      base.Add(time.Duration(i*step) * time.Second),
			CPUPercent:     float64(11 + i*5),
			MemUsageBytes:  uint64(1<<30) + uint64(i)<<20,
			MemLimitBytes:  4 << 30,
			NetRxBytes:     uint64(i) * 1500,
			NetTxBytes:     uint64(i) * 1100,
			DiskReadBytes:  uint64(i) * 8192,
			DiskWriteBytes: uint64(i) * 12288,
		})
	}
	return series, nil
}

func (p *Provider) StreamEvents(ctx context.Context) (<-chan vp.Event, error) {
	if !p.caps.Has(vp.CapEvents) {
		return nil, vp.ErrUnsupported
	}
	ch := make(chan vp.Event, 8)
	// WATCH path: exactly ONE backend implements eventBackend — the Windows COM/WMI one
	// (live_windows_metrics.go, //go:build windows). It streams REAL events by polling the
	// Msvm_ComputerSystem EnabledState of every VM and emitting vm.state on real
	// transitions (the same honest mechanism KVM uses).
	if eb, ok := p.backend.(eventBackend); ok {
		go eb.streamEvents(ctx, p.id, ch)
		return ch, nil
	}
	// SNAPSHOT path: in practice the in-memory fake ONLY. It emits one truthful vm.state
	// event per VM reflecting its CURRENT state and then CLOSES the channel.
	//
	// The LIVE WinRM transport (live_winrm.go) implements no eventBackend and used to land
	// here. As of 2026-08-09 it no longer advertises CapEvents at all (liveFullCaps), so
	// the gate at the top of this method returns ErrUnsupported before reaching this code:
	// a one-shot snapshot that closes immediately is NOT an event stream, and the "events"
	// token told the UI it would receive live transitions it never got. The bit returns the
	// day winrmBackend implements eventBackend (Register-CimIndicationEvent on
	// Msvm_ComputerSystem __InstanceModificationEvent over a long-lived remote shell).
	go func() {
		defer close(ch)
		now := time.Now().UTC()
		vms := p.backend.listVMs()
		if len(vms) == 0 {
			select {
			case ch <- vp.Event{Kind: vp.EventAlert, ProviderID: p.id,
				Message: "event stream established (no VMs)", Timestamp: now}:
			case <-ctx.Done():
			}
			return
		}
		for _, vm := range vms {
			v := p.normalizeVM(vm)
			select {
			case ch <- vp.Event{
				Kind:       vp.EventVMStateChanged,
				ProviderID: p.id,
				EntityID:   v.ID,
				Message:    fmt.Sprintf("%s is %s", v.Name, v.State),
				Timestamp:  now,
			}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

// --- helpers ---

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func cloneLabels(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func csvOrDefault(id string) string {
	if id == "" {
		return "C:\\ClusterStorage\\Volume1"
	}
	return id
}

func itoa(i int) string         { return strconv.Itoa(i) }
func unixUTC(s int64) time.Time { return time.Unix(s, 0).UTC() }
func nowUTC() time.Time         { return time.Now().UTC() }

// compile-time assertion: *Provider satisfies the contract.
var _ vp.HypervisorProvider = (*Provider)(nil)
