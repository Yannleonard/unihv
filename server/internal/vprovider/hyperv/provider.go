// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
package hyperv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// FullCaps is the realistic Hyper-V capability set. Hyper-V (with Failover
// Clustering) supports the entire contract: inventory reads (hosts/VMs/clusters/
// CSV+SMB storage/virtual switches), GetVM, full lifecycle (New-VM / Start-VM /
// Stop-VM / Restart-VM / Suspend(Save)-VM / Remove-VM / Set-VM), checkpoints +
// revert (Checkpoint-VM / Restore-VMSnapshot), clone (Export-VM + Import-VM),
// migration (Move-VM / Live Migration), disk export for V2V (Export-VM / VHDX),
// cluster topology (Failover Cluster), per-node state (MSCluster_Node), resource
// metering metrics (Measure-VM) and the WMI event stream (Msvm_* __InstanceModification
// events). All bits are therefore set.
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

	// inventory (WMI-native). listVMs / getVM report a failed read as an error: an
	// unreadable host must never look like an empty one. getVM returns vp.ErrNotFound
	// for an unknown id.
	listHosts() []*hypervHost
	getHost(hostID string) (*hypervHost, bool)
	listVMs() ([]*hypervVM, error)
	getVM(vmID string) (*hypervVM, error)
	listClusters() []*hypervCluster
	getCluster(clusterID string) (*hypervCluster, bool)
	listStorage() []*hypervStorage
	listSwitches() ([]*hypervSwitch, error)

	// lifecycle. Every call either did the work on the hypervisor or returns an error.
	// createVM realizes vm (with the disks and NICs of spec) and stores the id the
	// hypervisor assigned in vm.VMID.
	createVM(ctx context.Context, vm *hypervVM, spec vp.VMSpec) error
	destroyVM(ctx context.Context, vmID string, opts vp.DeleteOptions) error
	powerOp(ctx context.Context, vmID string, op vp.PowerOp) error
	reconfigureVM(ctx context.Context, vmID string, spec vp.VMReconfigureSpec) error
	vmsOnHost(hostID string) int

	// checkpoints (Hyper-V snapshots). applySnapshot / deleteSnapshot return
	// vp.ErrNotFound when snapID is not a checkpoint of vmID.
	listSnapshots(vmID string) ([]vp.Snapshot, error)
	createSnapshot(ctx context.Context, vmID string, snap vp.Snapshot, opts vp.SnapshotOptions) error
	applySnapshot(ctx context.Context, vmID, snapID string) error
	deleteSnapshot(ctx context.Context, vmID, snapID string) error
}

// metricsBackend is implemented by a backend that serves REAL metrics. A VM that is
// not running yields a series without samples.
type metricsBackend interface {
	metrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error)
}

// cloneBackend is implemented by a backend that can really clone a VM: new disk
// files (never shared with the source) and a new VM with a new id. It returns that id.
type cloneBackend interface {
	cloneVM(ctx context.Context, src *hypervVM, spec vp.CloneSpec) (string, error)
}

// eventBackend is implemented by a backend with a real event source. streamEvents
// returns once the subscription is established (or failed); it then feeds ch until
// ctx is done and closes it.
type eventBackend interface {
	streamEvents(ctx context.Context, providerID string, ch chan<- vp.Event) error
}

// Provider is the Microsoft Hyper-V HypervisorProvider. The core is CGO-free; the
// Hyper-V/WMI-specific bits live behind the wmiBackend seam.
type Provider struct {
	id   string
	kind vp.HypervisorKind
	caps vp.CapabilityMatrix

	backend wmiBackend
	tracker *vp.TaskTracker

	// storageRoots are extra host directories (beyond the host's Hyper-V defaults) the
	// live storage operations may work in. See WithStorageRoots.
	storageRoots []string

	// unprovenWrites: see WithUnprovenWrites.
	unprovenWrites bool

	mu     sync.Mutex
	seq    int64
	closed bool
}

// Option configures a Provider.
type Option func(*Provider)

// WithCaps overrides the capability matrix (default: FullCaps). Used by tests to
// confirm capability gating returns ErrUnsupported for undeclared operations.
func WithCaps(c vp.CapabilityMatrix) Option { return func(p *Provider) { p.caps = c } }

// WithBackend injects a wmiBackend (default in the default build: a seeded in-memory
// WMI fake). Live Windows transport is injected via the windows build.
func WithBackend(b wmiBackend) Option { return func(p *Provider) { p.backend = b } }

// WithStorageRoots adds host directories in which the live backend may create, list
// and delete virtual disks / ISOs, in addition to the host's own Hyper-V default
// paths. File operations outside the known storage directories are refused.
func WithStorageRoots(dirs ...string) Option {
	return func(p *Provider) { p.storageRoots = append(p.storageRoots, dirs...) }
}

// WithUnprovenWrites enables, on a live provider, the operations that are implemented
// and unit-tested but whose test against a real Hyper-V host has not been run yet
// (clone, hot-plug, disk resize, templates, resource control, storage migration, disk
// import, per-disk export, labels and hardware options at create / reconfigure). They
// stay off by default so that no capability is advertised before it is proven.
func WithUnprovenWrites() Option { return func(p *Provider) { p.unprovenWrites = true } }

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
	return p
}

func (p *Provider) nextID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, atomic.AddInt64(&p.seq, 1))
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
	vms, err := p.backend.listVMs()
	if err != nil {
		return nil, err
	}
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
	vm, err := p.backend.getVM(id)
	if err != nil {
		return nil, err
	}
	v := p.normalizeVM(vm)
	// Raw mirrors what a Hyper-V WMI inspect would surface (Msvm_ComputerSystem +
	// associated setting data).
	raw, _ := json.Marshal(map[string]any{
		"__class":      "Msvm_ComputerSystem",
		"Name":         vm.VMID,
		"ElementName":  vm.Name,
		"EnabledState": rawEnabledState(vm),
		"VirtualQuantityCPU": vm.VCPUs,
		"MemoryMB":     vm.MemoryMB,
		"Generation":   vm.Generation,
		"GuestOS":      vm.GuestOS,
		"HostName":     vm.HostID,
		"ClusterName":  vm.ClusterID,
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
	sws, err := p.backend.listSwitches()
	if err != nil {
		return nil, err
	}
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
	// The backend either realized the VM with its disks and NICs or returns the error;
	// on a live host it replaces the provisional id with the one Hyper-V assigned.
	if err := p.backend.createVM(ctx, vm, spec); err != nil {
		return nil, err
	}
	return p.finishTask("createVM", vm.VMID), nil
}

func (p *Provider) PowerOp(ctx context.Context, vmID string, op vp.PowerOp) (*vp.Task, error) {
	if !op.Valid() {
		return nil, vp.ErrInvalidSpec
	}
	if !p.caps.Has(vp.PowerOpCapability(op)) {
		return nil, vp.ErrUnsupported
	}
	if _, err := p.backend.getVM(vmID); err != nil {
		return nil, err
	}
	// The backend returns only once the VM is in the requested state, or an error.
	if err := p.backend.powerOp(ctx, vmID, op); err != nil {
		return nil, err
	}
	return p.finishTask("powerOp", vmID), nil
}

func (p *Provider) DeleteVM(ctx context.Context, vmID string, opts vp.DeleteOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapDeleteVM) {
		return nil, vp.ErrUnsupported
	}
	vm, err := p.backend.getVM(vmID)
	if err != nil {
		return nil, err
	}
	if vm.Protected {
		return nil, vp.ErrConflict
	}
	if normalizeState(vm.State) == vp.StateRunning && !opts.Force {
		return nil, vp.ErrConflict
	}
	// Force on a running VM powers it off first (Stop-VM -TurnOff); the backend does
	// both and reports any failure.
	if err := p.backend.destroyVM(ctx, vmID, opts); err != nil {
		return nil, err
	}
	return p.finishTask("deleteVM", vmID), nil
}

func (p *Provider) ReconfigureVM(ctx context.Context, vmID string, spec vp.VMReconfigureSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapReconfigureVM) {
		return nil, vp.ErrUnsupported
	}
	if _, err := p.backend.getVM(vmID); err != nil {
		return nil, err
	}
	if spec.VCPUs != nil && *spec.VCPUs <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	if spec.MemoryMB != nil && *spec.MemoryMB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	// The backend applies the change on the hypervisor (the simulator on its model)
	// or returns the error.
	if err := p.backend.reconfigureVM(ctx, vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("reconfigureVM", vmID), nil
}

// --- checkpoints (snapshots) & clones ---

func (p *Provider) Snapshot(ctx context.Context, vmID string, opts vp.SnapshotOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, err := p.backend.getVM(vmID); err != nil {
		return nil, err
	}
	// Checkpoint-VM. opts.Quiesce asks for a production checkpoint (guest quiesced via
	// VSS, no memory); opts.Memory for a standard one (includes memory). The id below
	// is the simulator's; a live host assigns its own.
	snap := vp.Snapshot{
		ID:          p.nextID("checkpoint"),
		VMID:        vmID,
		Name:        opts.Name,
		Description: opts.Description,
		HasMemory:   opts.Memory,
		IsCurrent:   true,
		CreatedAt:   time.Now().UTC(),
	}
	if err := p.backend.createSnapshot(ctx, vmID, snap, opts); err != nil {
		return nil, err
	}
	return p.finishTask("snapshot", vmID), nil
}

func (p *Provider) RevertSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapRevertSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, err := p.backend.getVM(vmID); err != nil {
		return nil, err
	}
	// Restore-VMSnapshot to the named checkpoint.
	if err := p.backend.applySnapshot(ctx, vmID, snapID); err != nil {
		return nil, err
	}
	return p.finishTask("revertSnapshot", vmID), nil
}

func (p *Provider) ListSnapshots(ctx context.Context, vmID string) ([]vp.Snapshot, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, err := p.backend.getVM(vmID); err != nil {
		return nil, err
	}
	return p.backend.listSnapshots(vmID)
}

// DeleteSnapshot removes one checkpoint of a VM (vp.SnapshotManager). Hyper-V
// re-parents the children and merges the checkpoint's differencing disks.
func (p *Provider) DeleteSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, err := p.backend.getVM(vmID); err != nil {
		return nil, err
	}
	if err := p.backend.deleteSnapshot(ctx, vmID, snapID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteSnapshot", vmID), nil
}

func (p *Provider) Clone(ctx context.Context, vmID string, spec vp.CloneSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapClone) {
		return nil, vp.ErrUnsupported
	}
	src, err := p.backend.getVM(vmID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	// LIVE Hyper-V: the backend copies the VM's disks into new files and defines a new
	// VM on them (cloneBackend). A live backend without that ability refuses: the
	// model copy below would create an EMPTY VM and report it as a clone.
	if p.backend.isLive() {
		cb, ok := p.backend.(cloneBackend)
		if !ok {
			return nil, fmt.Errorf("%w: cloning is not available on this Hyper-V connection", vp.ErrUnsupported)
		}
		newID, err := cb.cloneVM(ctx, src, spec)
		if err != nil {
			return nil, err
		}
		return p.finishTask("clone", newID), nil
	}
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
	if err := p.backend.createVM(ctx, &clone, vp.VMSpec{}); err != nil {
		return nil, err
	}
	return p.finishTask("clone", clone.VMID), nil
}

// --- migration ---

func (p *Provider) MigrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapMigrate) {
		return nil, vp.ErrUnsupported
	}
	vm, err := p.backend.getVM(vmID)
	if err != nil {
		return nil, err
	}
	if _, ok := p.backend.getHost(targetHost); !ok {
		return nil, vp.ErrInvalidSpec
	}
	// LIVE Hyper-V: Move-VM / Live Migration is not implemented. Mutating the model
	// (the simulator behaviour below) would report a migration that never happened.
	if p.backend.isLive() {
		return nil, fmt.Errorf("%w: live migration is not implemented for live Hyper-V hosts yet", vp.ErrUnsupported)
	}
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
	vm, err := p.backend.getVM(vmID)
	if err != nil {
		return nil, nil, err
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
	vms, err := p.backend.listVMs()
	if err != nil {
		return nil, err
	}
	for _, vm := range vms {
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

func (p *Provider) GetMetrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	if !p.caps.Has(vp.CapMetrics) {
		return nil, vp.ErrUnsupported
	}
	if _, hostOK := p.backend.getHost(entityID); !hostOK {
		if _, err := p.backend.getVM(entityID); err != nil {
			return nil, err
		}
	}
	// LIVE Hyper-V: real figures from the host (metricsBackend). The ramp below is
	// simulator data; serving it for a real VM would show invented figures.
	if p.backend.isLive() {
		mb, ok := p.backend.(metricsBackend)
		if !ok {
			return nil, fmt.Errorf("%w: performance metrics are not available on this Hyper-V connection", vp.ErrUnsupported)
		}
		return mb.metrics(ctx, entityID, window)
	}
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
	// REAL content only: emit one truthful vm.state event per VM reflecting its
	// CURRENT state, then close. No fabricated heartbeat content. (hyperv is a
	// non-live model provider; a snapshot of real inventory state is the honest
	// event surface — when wired to a live host's WMI event subscription this
	// becomes the real __InstanceModificationEvent stream.)
	ch := make(chan vp.Event, 8)
	// LIVE Hyper-V: a real WMI event subscription that runs until ctx is done.
	if eb, ok := p.backend.(eventBackend); ok {
		if err := eb.streamEvents(ctx, p.id, ch); err != nil {
			return nil, err
		}
		return ch, nil
	}
	go func() {
		defer close(ch)
		now := time.Now().UTC()
		vms, err := p.backend.listVMs()
		if err != nil {
			select {
			case ch <- vp.Event{Kind: vp.EventAlert, ProviderID: p.id,
				Message: "event stream: reading the VM inventory failed: " + err.Error(), Timestamp: now}:
			case <-ctx.Done():
			}
			return
		}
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

// rawEnabledState is the EnabledState number the hypervisor reported for a VM.
func rawEnabledState(vm *hypervVM) int {
	if vm.StateRaw != "" {
		if n, err := strconv.Atoi(vm.StateRaw); err == nil {
			return n
		}
	}
	return int(vm.State)
}

// compile-time assertions: *Provider satisfies the contract and can delete a single
// checkpoint.
var (
	_ vp.HypervisorProvider = (*Provider)(nil)
	_ vp.SnapshotManager    = (*Provider)(nil)
)
