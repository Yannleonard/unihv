// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
package esxi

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

// FullCaps is the realistic vSphere/ESXi capability set. vCenter/ESXi supports the
// entire contract: inventory reads (hosts/VMs/clusters/datastores/networks),
// GetVM, full lifecycle (create/power start,stop,reset,suspend,resume/delete/
// reconfigure), snapshots + revert, clone (full & linked), migration (vMotion /
// relocate), disk export for V2V (OVF/VMDK), cluster topology (DRS/HA), per-host
// node state, performance metrics (PerformanceManager) and the event stream
// (EventManager / property collector). All bits are therefore set.
//
// It is what the PLATFORM can do, and what the in-memory simulator genuinely does (there
// the model IS the system of record). It is NOT what the live provider advertises:
// NewLive passes LiveCaps (live_vsphere.go), which adds the extension bits and REMOVES
// CapClone, because no CloneVM_Task is implemented here.
const FullCaps = vp.CapListHosts | vp.CapListVMs | vp.CapGetVM | vp.CapListClusters |
	vp.CapListStorage | vp.CapListNetworks | vp.CapCreateVM | vp.CapPowerStart |
	vp.CapPowerStop | vp.CapPowerReset | vp.CapPowerSuspend | vp.CapDeleteVM |
	vp.CapReconfigureVM | vp.CapSnapshot | vp.CapRevertSnapshot | vp.CapClone |
	vp.CapMigrate | vp.CapExport | vp.CapClusterTopology | vp.CapNodeState |
	vp.CapMetrics | vp.CapEvents

// vsphereBackend is the seam between the pure-Go normalization core and a concrete
// vSphere transport. New() with no WithBackend wires an in-memory simulator
// (simBackend, sim_backend.go) — the moral equivalent of vcsim faked in Go;
// NewLive() wires the REAL govmomi client (liveBackend, live_vsphere.go). That live
// file carries NO build tag — govmomi is pure Go, so it is an ordinary go.mod
// dependency and the CGO_ENABLED=0 distroless image is unaffected.
//
// Operations the core seam cannot express because its methods return no error and carry
// no options (migration, reset, power transitions, deletion honouring DeleteDisks) live
// on OPTIONAL seams a backend may additionally satisfy — migrateBackend / resetBackend /
// powerBackend / deleteBackend (live_vsphere.go), metricsBackend / eventBackend
// (live_vsphere_metrics.go, live_vsphere_events.go), extBackend, failoverBackend,
// placementBackend. The simBackend satisfies none of them, so the Provider can always
// tell a live transport from the model.
//
// Methods operate in vSphere-native terms (managed-object refs, powerState tokens,
// MB/KB/byte sizes); the Provider does all contract normalization and
// capability/error mapping.
type vsphereBackend interface {
	// connection
	version() string
	healthy() bool
	close() error

	// inventory (vSphere-native)
	listHosts() []*vsphereHost
	getHost(moRef string) (*vsphereHost, bool)
	listVMs() []*vsphereVM
	getVM(moRef string) (*vsphereVM, bool)
	listClusters() []*vsphereCluster
	getCluster(moRef string) (*vsphereCluster, bool)
	listDatastores() []*vsphereDatastore
	listNetworks() []*vsphereNetwork

	// lifecycle
	createVM(vm *vsphereVM) // create/register a new VM
	// destroyVM deletes a VM. It carries NO DeleteOptions and no error return, so it
	// cannot honour DeleteDisks and cannot report a refusal; Provider.DeleteVM prefers
	// the deleteBackend seam (live_vsphere.go) and only falls back to this method for
	// the in-memory model.
	destroyVM(moRef string)
	// setPower returns nothing, so it CANNOT report a refusal. Provider.PowerOp
	// therefore prefers the powerBackend seam (live_vsphere.go) and only falls back
	// to this method for the in-memory model.
	setPower(moRef string, s powerState)
	vmsOnHost(hostRef string) int

	// snapshots
	listSnapshots(moRef string) []vp.Snapshot
	createSnapshot(moRef string, snap vp.Snapshot)
	setCurrentSnapshot(moRef, snapID string) bool
}

// Provider is the VMware ESXi/vSphere HypervisorProvider. The core is CGO-free; the
// vSphere-specific bits live behind the vsphereBackend seam.
type Provider struct {
	id   string
	kind vp.HypervisorKind
	caps vp.CapabilityMatrix

	backend vsphereBackend
	tracker *vp.TaskTracker

	mu     sync.Mutex
	seq    int64
	closed bool
}

// Option configures a Provider.
type Option func(*Provider)

// WithCaps overrides the capability matrix (default: FullCaps). Used by tests to
// confirm capability gating returns ErrUnsupported for undeclared operations.
func WithCaps(c vp.CapabilityMatrix) Option { return func(p *Provider) { p.caps = c } }

// WithBackend injects a vsphereBackend (default in the default build: a seeded
// in-memory simulator). Live transport is injected via the vsphere_live build.
func WithBackend(b vsphereBackend) Option { return func(p *Provider) { p.backend = b } }

// New constructs a vSphere provider. With no WithBackend option it uses the seeded
// in-memory simulator so it can be constructed in tests without a vCenter/ESXi.
func New(id string, opts ...Option) *Provider {
	p := &Provider{
		id:      id,
		kind:    vp.KindVMware,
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
		return vp.HealthStatus{Healthy: false, Message: "vSphere connection unavailable",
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
	// Raw mirrors what a vSphere inspect would surface (managed-object view).
	raw, _ := json.Marshal(map[string]any{
		"moRef":          vm.MoRef,
		"name":           vm.Name,
		"powerState":     vm.Power.raw(),
		"numCPU":         vm.NumCPU,
		"memoryMB":       vm.MemoryMB,
		"guestId":        vm.GuestID,
		"firmware":       vm.Firmware,
		"runtime.host":   vm.HostRef,
		"resourcePool":   vm.ClusterID,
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
	dss := p.backend.listDatastores()
	out := make([]vp.StoragePool, 0, len(dss))
	for _, d := range dss {
		out = append(out, p.normalizeDatastore(d))
	}
	return out, nil
}

func (p *Provider) ListNetworks(ctx context.Context) ([]vp.Network, error) {
	if !p.caps.Has(vp.CapListNetworks) {
		return nil, vp.ErrUnsupported
	}
	nets := p.backend.listNetworks()
	out := make([]vp.Network, 0, len(nets))
	for _, n := range nets {
		out = append(out, p.normalizeNetwork(n))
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
	moRef := p.nextID("vm")
	vm := &vsphereVM{
		MoRef:     moRef,
		Name:      spec.Name,
		Power:     powerOff, // freshly created VMs are powered off
		HostRef:   spec.HostID,
		ClusterID: spec.ClusterID,
		NumCPU:    spec.VCPUs,
		MemoryMB:  spec.MemoryMB,
		GuestID:   spec.GuestOS,
		Firmware:  spec.Firmware,
		Labels:    spec.Labels,
		Created:   time.Now().UTC().Unix(),
	}
	for i, d := range spec.Disks {
		vm.Disks = append(vm.Disks, vsphereDisk{
			Key:         i,
			Label:       fmt.Sprintf("Hard disk %d", i+1),
			VMDKPath:    fmt.Sprintf("[%s] %s/%s_%d.vmdk", dsOrDefault(d.StorageID), spec.Name, spec.Name, i),
			DatastoreID: d.StorageID,
			CapacityKB:  int64(d.CapacityGB * bytesPerGB / 1024),
		})
	}
	for i, n := range spec.NICs {
		vm.NICs = append(vm.NICs, vsphereNIC{
			Key:         i,
			MAC:         n.MAC,
			PortgroupID: n.NetworkID,
			AdapterType: nicModelOrDefault(n.Model),
			Connected:   true,
		})
	}
	p.backend.createVM(vm)
	return p.finishTask("createVM", moRef), nil
}

func (p *Provider) PowerOp(ctx context.Context, vmID string, op vp.PowerOp) (*vp.Task, error) {
	if !op.Valid() {
		return nil, vp.ErrInvalidSpec
	}
	if !p.caps.Has(vp.PowerOpCapability(op)) {
		return nil, vp.ErrUnsupported
	}
	vm, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	switch op {
	case vp.PowerStart, vp.PowerResume:
		// PowerOnVM_Task (poweredOff -> poweredOn) / resume from suspend -> poweredOn.
		if err := p.applyPower(ctx, vmID, powerOn); err != nil {
			return nil, err
		}
	case vp.PowerReset:
		// ResetVM_Task is a HARD power-cycle, NOT a power-on: see resetVM below. It
		// used to share the PowerStart branch, so a reset of an already-running VM
		// was a no-op that reported success (audit 2026-08-08, finding #4/#11).
		if err := p.resetVM(ctx, vmID, vm); err != nil {
			return nil, err
		}
	case vp.PowerStop:
		// PowerOffVM_Task -> poweredOff.
		if err := p.applyPower(ctx, vmID, powerOff); err != nil {
			return nil, err
		}
	case vp.PowerSuspend:
		// SuspendVM_Task -> suspended (memory state saved).
		if err := p.applyPower(ctx, vmID, powerSuspended); err != nil {
			return nil, err
		}
	}
	return p.finishTask("powerOp", vmID), nil
}

// applyPower drives the VM to a target vSphere power state and PROPAGATES the
// hypervisor's answer, so start / stop / suspend are exactly as honest as reset
// already was.
//
// Why this exists: the core vsphereBackend.setPower seam returns nothing, so the live
// govmomi backend used to park a refused PowerOnVM_Task / PowerOffVM_Task /
// SuspendVM_Task in liveBackend.lastErr — a field read NOWHERE in this repository —
// and PowerOp went on to return a TaskSucceeded. A VM that vCenter refused to start
// (InvalidPowerState, no resources, no permission) was reported as started (audit
// 2026-08-08). The powerBackend seam (live_vsphere.go) exists to return that answer.
//
// The three branches mirror resetVM's: real transport when one is wired, a HARD error
// on a live connection with no transport (never fall through to the model), and the
// in-memory mutation for the sim/test backend only.
func (p *Provider) applyPower(ctx context.Context, vmID string, s powerState) error {
	if pb, wired := p.backend.(powerBackend); wired {
		return pb.powerVM(ctx, vmID, s)
	}
	if _, isLive := p.backend.(*liveBackend); isLive {
		// Defense-in-depth: the live govmomi backend does implement powerBackend
		// (compile-time assertion in live_vsphere.go), so this is unreachable today.
		// If it ever were reachable, a hard error is the only honest answer.
		return fmt.Errorf("%w: esxi live power transition to %s not wired on this build",
			vp.ErrUnsupported, s.raw())
	}
	// SIM/TEST backend only (never a live provider): the in-memory model IS the
	// inventory, so setting the state is the entire operation and cannot fail.
	p.backend.setPower(vmID, s)
	return nil
}

// resetVM performs a hard power-cycle of a RUNNING VM (vSphere ResetVM_Task, i.e.
// object.VirtualMachine.Reset — the API equivalent of yanking and restoring power
// without releasing the VM's resources).
//
// Two things are deliberate here:
//
//   - A reset only exists for a powered-on VM. vSphere rejects ResetVM_Task on a
//     poweredOff/suspended VM with an InvalidPowerState fault, so we return
//     ErrConflict instead of "helpfully" powering the VM on — quietly turning a
//     reset into a start is exactly the lie this branch used to tell.
//   - On a LIVE vCenter/ESXi connection the reset MUST reach the host. If the live
//     backend somehow does not carry the resetBackend seam we hard-error rather
//     than fall through to the in-memory branch and report a success that never
//     happened (same rule as ExportVM on hyperv/provider.go).
func (p *Provider) resetVM(ctx context.Context, vmID string, vm *vsphereVM) error {
	if normalizeState(vm.Power) != vp.StateRunning {
		return vp.ErrConflict
	}
	if rb, wired := p.backend.(resetBackend); wired {
		return rb.resetVM(ctx, vmID)
	}
	if _, isLive := p.backend.(*liveBackend); isLive {
		// Defense-in-depth: the live govmomi backend does implement resetBackend
		// (compile-time assertion in live_vsphere.go), so this is unreachable today.
		return fmt.Errorf("%w: esxi live ResetVM_Task not wired on this build", vp.ErrUnsupported)
	}
	// SIM/TEST backend only (never a live provider): the in-memory model has no
	// transient "resetting" state — a power-cycle simply leaves the VM poweredOn,
	// which is the honest end state of a reset in that model.
	p.backend.setPower(vmID, powerOn)
	return nil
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
	if normalizeState(vm.Power) == vp.StateRunning && !opts.Force {
		return nil, vp.ErrConflict
	}
	// Force on a running VM powers it off first (PowerOffVM_Task), through the
	// error-returning powerBackend seam so a REFUSED power-off aborts the delete: a
	// Destroy_Task / UnregisterVM on a still-running VM faults anyway, and reporting a
	// deletion that did not happen is the fake success this provider is being cleaned of.
	// Only the sim (whose model cannot refuse) takes the void seam.
	if normalizeState(vm.Power) == vp.StateRunning && opts.Force {
		if pb, wired := p.backend.(powerBackend); wired {
			if err := pb.powerVM(ctx, vmID, powerOff); err != nil {
				return nil, err
			}
		} else {
			p.backend.setPower(vmID, powerOff)
		}
	}
	// LIVE path: deleteBackend performs the deletion vSphere actually offers for the
	// requested option and RETURNS the fault.
	//
	// This is where DeleteOptions.DeleteDisks was INVERTED until 2026-08-09: the core seam
	// destroyVM is object.VirtualMachine.Destroy (Destroy_Task), which deletes the VM AND
	// every file of its home directory, VMDKs included — unconditionally. An operator who
	// left the "also delete the disks" box unticked, precisely to keep the data, watched
	// vCenter erase it and was shown a success (audit finding §7). Doing the opposite of
	// what was asked is worse than refusing, and here it is worse than the general case:
	// it is silent data loss.
	if db, wired := p.backend.(deleteBackend); wired {
		if err := db.deleteVM(ctx, vmID, opts.DeleteDisks); err != nil {
			return nil, err
		}
		return p.finishTask("deleteVM", vmID), nil
	}
	// SIM/TEST backend only (never a live provider): the in-memory model IS the inventory,
	// and a modelled VM's disks are fields of its own record — destroying the record
	// destroys them with it, so both values of DeleteDisks are honoured by construction.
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
	if spec.VCPUs != nil {
		if *spec.VCPUs <= 0 {
			return nil, vp.ErrInvalidSpec
		}
		vm.NumCPU = *spec.VCPUs
	}
	if spec.MemoryMB != nil {
		if *spec.MemoryMB <= 0 {
			return nil, vp.ErrInvalidSpec
		}
		vm.MemoryMB = *spec.MemoryMB
	}
	for i, d := range spec.AddDisks {
		vm.Disks = append(vm.Disks, vsphereDisk{
			Key:         len(vm.Disks) + i,
			Label:       fmt.Sprintf("Hard disk %d", len(vm.Disks)+i+1),
			VMDKPath:    fmt.Sprintf("[%s] %s/%s_add%d.vmdk", dsOrDefault(d.StorageID), vm.Name, vm.Name, i),
			DatastoreID: d.StorageID,
			CapacityKB:  int64(d.CapacityGB * bytesPerGB / 1024),
		})
	}
	for i, n := range spec.AddNICs {
		vm.NICs = append(vm.NICs, vsphereNIC{
			Key:         len(vm.NICs) + i,
			MAC:         n.MAC,
			PortgroupID: n.NetworkID,
			AdapterType: nicModelOrDefault(n.Model),
			Connected:   true,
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

// --- snapshots & clones ---

func (p *Provider) Snapshot(ctx context.Context, vmID string, opts vp.SnapshotOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getVM(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	snap := vp.Snapshot{
		ID:          p.nextID("snapshot"),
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
	// LIVE path: a real vCenter/ESXi connection is attached, so the copy must be a REAL
	// CloneVM_Task (object.VirtualMachine.Clone with a VirtualMachineCloneSpec) — the only
	// call that duplicates the VMDKs and assigns fresh MAC addresses. No such call exists
	// anywhere in this package. Until 2026-08-09 this method fell straight into the block
	// below, deep-copying the vsphereVM struct and handing it to createVM, which is
	// CreateVM_Task for a BRAND-NEW machine (live_vsphere.go createVM): the source's disk
	// list existed in the clone as Go struct fields and nowhere on the datastore. The
	// operator got "clone succeeded" and an EMPTY VM (audit finding §6), started as well
	// when spec.PowerOn was set.
	//
	// NewLive no longer advertises CapClone (LiveCaps), so the cap gate at the top of this
	// method normally fires first and the UI greys the action out; this branch is the
	// defence-in-depth that guarantees no build can fake the copy even if a matrix is
	// overridden — the same rule MigrateVM and ExportVM are locked to.
	if _, isLive := p.backend.(*liveBackend); isLive {
		return nil, fmt.Errorf(
			"%w: esxi VM clone is not implemented on this build (no CloneVM_Task); "+
				"VM %s was NOT cloned and no VM named %q was created",
			vp.ErrUnsupported, vmID, spec.Name)
	}
	// SIM/TEST backend only: the in-memory model IS the inventory, so registering a deep
	// copy of the source record IS the clone — the copied disk list is the clone's disk
	// list, there are no datastore files behind it to duplicate.
	moRef := p.nextID("vm")
	clone := *src
	clone.MoRef = moRef
	clone.Name = spec.Name
	clone.Labels = cloneLabels(src.Labels)
	clone.Protected = false
	clone.Power = powerOff
	if spec.PowerOn {
		clone.Power = powerOn
	}
	if spec.HostID != "" {
		clone.HostRef = spec.HostID
	}
	// deep-copy disks/NICs so the clone is independent
	clone.Disks = append([]vsphereDisk(nil), src.Disks...)
	clone.NICs = append([]vsphereNIC(nil), src.NICs...)
	clone.GuestIPs = append([]string(nil), src.GuestIPs...)
	p.backend.createVM(&clone)
	return p.finishTask("clone", moRef), nil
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
	// LIVE path: a real vCenter/ESXi connection is attached. Issue the REAL
	// RelocateVM_Task (object.VirtualMachine.Relocate) — a live vMotion when the VM
	// is powered on, a cold relocate when it is powered off — and let a vim fault
	// surface as a mapped sentinel. Until 2026-08-08 this method only assigned
	// targetHost onto the record returned by getVM, which on the live backend is a
	// throwaway copy rebuilt from VM.get_all_records on every call: the VM never
	// moved and the task was still reported TaskSucceeded (audit finding §4).
	if mb, wired := p.backend.(migrateBackend); wired {
		if err := mb.migrateVM(ctx, vmID, targetHost, opts); err != nil {
			return nil, err
		}
		return p.finishTask("migrate", vmID), nil
	}
	if _, isLive := p.backend.(*liveBackend); isLive {
		// Defense-in-depth: the live govmomi backend does implement migrateBackend
		// (compile-time assertion in live_vsphere.go), so this is unreachable today.
		// If it ever were reachable, a hard error is the only honest answer — a
		// migration that did not happen must never be reported as succeeded.
		return nil, fmt.Errorf("%w: esxi live vMotion (RelocateVM_Task) not wired on this build", vp.ErrUnsupported)
	}
	// SIM/TEST backend only: the in-memory model IS the inventory, so re-placing the
	// VM on the target host is the entire operation. getVM hands back the model's own
	// record there, so the mutation is visible to every subsequent read.
	vm.HostRef = targetHost
	return p.finishTask("migrate", vmID), nil
}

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
	// LIVE path: a real vSphere connection is attached. Perform a REAL OVF/VMDK
	// export over an HttpNfcLease (VirtualMachine.ExportVm -> device-URL download).
	// The returned reader streams actual disk bytes off the ESXi/vCenter host; on any
	// failure it returns a clear error. It NEVER fabricates a placeholder — backup /
	// V2V must record either real bytes or a real failure.
	if lb, live := p.backend.(*liveBackend); live {
		rc, size, diskCount, err := lb.export(vmID)
		if err != nil {
			return nil, nil, err
		}
		// vSphere exports stream-optimized VMDK disk files (regardless of the requested
		// normalized format token); record the true on-the-wire format.
		info := &vp.ExportInfo{
			Format:     vp.DiskVMDK,
			SizeBytes:  size,
			DiskCount:  diskCount,
			SourceVMID: vmID,
			GuestOS:    vm.GuestID,
			Firmware:   vm.Firmware,
		}
		return rc, info, nil
	}
	// Stand in for an OVF/VMDK export (HttpNfcLease) streaming the VM's disk(s).
	payload := fmt.Sprintf("VSPHEREEXPORT\x00provider=%s\x00vm=%s\x00format=%s\n", p.id, vmID, format)
	info := &vp.ExportInfo{
		Format:     format,
		SizeBytes:  int64(len(payload)),
		DiskCount:  len(vm.Disks),
		SourceVMID: vmID,
		GuestOS:    vm.GuestID,
		Firmware:   vm.Firmware,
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
	for _, hid := range cl.HostIDs {
		if h, ok := p.backend.getHost(hid); ok {
			top.Nodes = append(top.Nodes, p.hostNodeState(h))
		}
	}
	for _, vm := range p.backend.listVMs() {
		if vm.ClusterID == clusterID {
			top.Placement[vm.MoRef] = vm.HostRef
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
	_, vmOK := p.backend.getVM(entityID)
	_, hostOK := p.backend.getHost(entityID)
	if !vmOK && !hostOK {
		return nil, vp.ErrNotFound
	}
	// LIVE path: the real govmomi backend serves REAL vSphere PerformanceManager
	// metrics (cpu.usage.average, mem.*, net.*, disk.*). NOTHING is fabricated; a
	// permission/availability failure surfaces as ErrUnsupported, never fake data.
	if mb, ok := p.backend.(metricsBackend); ok {
		return mb.metrics(ctx, entityID, window)
	}
	// SIM/TEST path: deterministic fixture (sim backend only — never a live
	// provider, which takes the metricsBackend path above). Honours the requested
	// window/step so the conformance suite is reproducible.
	base := window.Since
	if base.IsZero() {
		base = time.Now().Add(-5 * time.Minute).UTC()
	}
	step := window.StepSecond
	if step <= 0 {
		step = 20 // vSphere PerformanceManager default real-time interval
	}
	series := &vp.MetricSeries{EntityID: entityID}
	for i := 0; i < 5; i++ {
		series.Samples = append(series.Samples, vp.MetricSample{
			Timestamp:      base.Add(time.Duration(i*step) * time.Second),
			CPUPercent:     float64(12 + i*6),
			MemUsageBytes:  uint64(1<<30) + uint64(i)<<20,
			MemLimitBytes:  4 << 30,
			NetRxBytes:     uint64(i) * 2000,
			NetTxBytes:     uint64(i) * 1300,
			DiskReadBytes:  uint64(i) * 8192,
			DiskWriteBytes: uint64(i) * 16384,
		})
	}
	return series, nil
}

func (p *Provider) StreamEvents(ctx context.Context) (<-chan vp.Event, error) {
	if !p.caps.Has(vp.CapEvents) {
		return nil, vp.ErrUnsupported
	}
	ch := make(chan vp.Event, 8)
	// LIVE path: the real govmomi backend streams REAL vCenter events via the
	// EventManager (CreateCollectorForEvents + ReadNextEvents poller), falling
	// back to real inventory-state polling when EventManager is unavailable.
	if eb, ok := p.backend.(eventBackend); ok {
		go eb.streamEvents(ctx, p.id, ch)
		return ch, nil
	}
	// SIM/TEST path: emit one truthful vm.state event per known VM reflecting its
	// CURRENT state, then close. No fabricated heartbeat content.
	go p.streamSnapshotEvents(ctx, ch)
	return ch, nil
}

// streamSnapshotEvents emits ONE truthful event per known VM describing its
// CURRENT real state (vm.state), then closes. This is a real fact about the
// modeled inventory — not a fabricated heartbeat. Used by the sim/non-live
// backend so StreamEvents still surfaces genuine inventory state.
func (p *Provider) streamSnapshotEvents(ctx context.Context, ch chan<- vp.Event) {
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
}

// --- extension: storage / ISO write (StorageProvider) + network write (NetworkWriter) ---
//
// These mirror the KVM extension pattern (kvm.go): the *Provider always
// implements the StorageProvider / NetworkWriter interfaces, but each method
// gates on the matching Capability bit AND a live extBackend. The sim backend
// does NOT implement extBackend, so the default sim-backed provider (plain
// FullCaps, no CapStorageWrite/CapNetworkWrite) returns ErrUnsupported — it
// never advertises the write bits. The live govmomi backend (LiveCaps) performs
// the real VirtualDiskManager / Datastore.Upload / HostNetworkSystem calls.

// ext returns the backend's extension surface if it implements one (i.e. the
// live govmomi backend); the sim backend does not, so callers fall back to
// ErrUnsupported.
func (p *Provider) ext() (extBackend, bool) {
	e, ok := p.backend.(extBackend)
	return e, ok
}

func (p *Provider) ListVolumes(ctx context.Context, storageID string) ([]vp.Volume, error) {
	if !p.caps.Has(vp.CapListStorage) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	return e.listVolumes(storageID)
}

func (p *Provider) CreateVolume(ctx context.Context, spec vp.VolumeSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(spec.Name) == "" || spec.CapacityGB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.createVolume(spec); err != nil {
		return nil, err
	}
	return p.finishTask("createVolume", spec.Name), nil
}

func (p *Provider) DeleteVolume(ctx context.Context, storageID, volumeID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if err := e.deleteVolume(storageID, volumeID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteVolume", volumeID), nil
}

func (p *Provider) UploadISO(ctx context.Context, storageID, name string, size int64, r io.Reader) (*vp.Volume, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	return e.uploadISO(storageID, name, size, r)
}

// --- extension: network write (NetworkWriter) ---

func (p *Provider) CreateNetwork(ctx context.Context, spec vp.NetworkSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapNetworkWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.createNetwork(spec); err != nil {
		return nil, err
	}
	return p.finishTask("createNetwork", spec.Name), nil
}

func (p *Provider) DeleteNetwork(ctx context.Context, networkID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapNetworkWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if err := e.deleteNetwork(networkID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteNetwork", networkID), nil
}

// --- extension: HA failover (FailoverProvider) ---
//
// FailoverProvider moves a VM onto a healthy node in its cluster (HA restart /
// host drain). Like the storage/network extension, the *Provider always implements
// the interface but gates on CapFailover AND a live failoverBackend. The sim
// backend does NOT implement failoverBackend, so the default sim-backed provider
// (plain FullCaps, no CapFailover) returns ErrUnsupported. The live govmomi
// backend (LiveCaps) performs a REAL VirtualMachine.Relocate (vMotion / cold
// relocate) onto the chosen healthy host — nothing is fabricated.

// FailoverVM triggers an HA failover: it relocates vmID onto a healthy node in its
// cluster. When targetNodeID is empty the provider selects the least-loaded
// healthy host in the VM's cluster (excluding the current host and any host that
// is down / in maintenance); if none is available it returns ErrInvalidSpec.
func (p *Provider) FailoverVM(ctx context.Context, vmID, targetNodeID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapFailover) {
		return nil, vp.ErrUnsupported
	}
	vm, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	target := strings.TrimSpace(targetNodeID)
	if target == "" {
		var found bool
		target, found = p.pickFailoverTarget(vm)
		if !found {
			return nil, vp.ErrInvalidSpec
		}
	} else if _, ok := p.backend.getHost(target); !ok {
		return nil, vp.ErrNotFound
	}
	fb, live := p.backend.(failoverBackend)
	if !live {
		// CapFailover is only ever set together with a live backend (LiveCaps), so
		// this branch is defense-in-depth; the sim backend never reaches here.
		return nil, vp.ErrUnsupported
	}
	if err := fb.failoverVM(ctx, vmID, target); err != nil {
		return nil, err
	}
	// Reflect the relocate in the model so subsequent reads see the new host.
	vm.HostRef = target
	return p.finishTask("failover", vmID), nil
}

// pickFailoverTarget selects the least-loaded HEALTHY host in the VM's cluster,
// excluding its current host and any host that is down / in maintenance / not
// responding. Returns ("", false) when no healthy candidate exists. It is a real
// computation over the live inventory — never a guess.
func (p *Provider) pickFailoverTarget(vm *vsphereVM) (string, bool) {
	var candidates []*vsphereHost
	for _, h := range p.backend.listHosts() {
		if h.MoRef == vm.HostRef {
			continue // never fail a VM over onto the host it is leaving
		}
		if h.InMaintenance {
			continue
		}
		if h.ConnectionState != "" && h.ConnectionState != "connected" {
			continue // disconnected / notResponding hosts cannot accept the VM
		}
		if vm.ClusterID != "" && h.ClusterID != "" && h.ClusterID != vm.ClusterID {
			continue // keep the VM inside its own cluster (HA boundary)
		}
		candidates = append(candidates, h)
	}
	if len(candidates) == 0 {
		return "", false
	}
	// Least-loaded heuristic: the healthy host currently running the fewest VMs is
	// the safest landing zone (mirrors a DRS balance-load placement).
	best := candidates[0]
	bestLoad := p.backend.vmsOnHost(best.MoRef)
	for _, h := range candidates[1:] {
		if load := p.backend.vmsOnHost(h.MoRef); load < bestLoad {
			best, bestLoad = h, load
		}
	}
	return best.MoRef, true
}

// --- extension: DRS-style placement recommendations (PlacementProvider) ---
//
// PlacementProvider surfaces DRS-style placement recommendations for a cluster
// (balance / power-on placement / rule violations). The *Provider gates on
// CapDRSPlacement AND a live placementBackend. The sim backend does NOT implement
// placementBackend, so the default sim-backed provider returns ErrUnsupported.
// The live govmomi backend reads the REAL ClusterComputeResource.Recommendation
// list (native vSphere DRS); when DRS is disabled or the cluster is balanced the
// list is empty — NEVER fabricated.

// PlacementRecommendations returns the live vSphere DRS placement recommendations
// for clusterID. Each recommendation becomes a PlacementRecommendation; when DRS
// is disabled or the cluster is balanced, the result is an empty list (no
// fabrication).
func (p *Provider) PlacementRecommendations(ctx context.Context, clusterID string) ([]vp.PlacementRecommendation, error) {
	if !p.caps.Has(vp.CapDRSPlacement) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getCluster(clusterID); !ok {
		return nil, vp.ErrNotFound
	}
	pb, live := p.backend.(placementBackend)
	if !live {
		return nil, vp.ErrUnsupported
	}
	return pb.placementRecommendations(ctx, clusterID)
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

func dsOrDefault(id string) string {
	if id == "" {
		return "datastore1"
	}
	return id
}

func nicModelOrDefault(model string) string {
	if model == "" {
		return "vmxnet3"
	}
	return model
}

func itoa(i int) string         { return strconv.Itoa(i) }
func unixUTC(s int64) time.Time { return time.Unix(s, 0).UTC() }
func nowUTC() time.Time         { return time.Now().UTC() }

// compile-time assertions: *Provider satisfies the core contract plus the
// storage/network extension interfaces and the HA-failover / DRS-placement
// extensions. The live govmomi backend additionally satisfies metricsBackend /
// eventBackend / extBackend / failoverBackend / placementBackend (asserted in the
// live_vsphere_*.go files).
var (
	_ vp.HypervisorProvider = (*Provider)(nil)
	_ vp.StorageProvider    = (*Provider)(nil)
	_ vp.NetworkWriter      = (*Provider)(nil)
	_ vp.FailoverProvider   = (*Provider)(nil)
	_ vp.PlacementProvider  = (*Provider)(nil)
)
