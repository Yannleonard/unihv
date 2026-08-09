// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
package xen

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

// FullCaps is the realistic Xen/XAPI capability set. XAPI supports the entire
// contract: inventory reads (VM/host/pool/SR/network records), full lifecycle
// (VM.create / VM.start|clean_shutdown|hard_reboot|suspend|resume / VM.destroy /
// reconfigure), snapshots + revert (VM.snapshot / VM.revert), clone (VM.copy /
// VM.clone), live migration (VM.pool_migrate — XenMotion), disk/VM export
// (export of xva / disk via the HTTP handler) for V2V, the native POOL modeled as
// the contract cluster (CapListClusters + CapClusterTopology + CapNodeState, per
// prompt item 3/4), per-VM metrics (RRD) and the event stream (event.next). All
// bits are therefore set.
//
// It is what the PLATFORM can do, and what the in-memory XAPI fake genuinely does (there
// the model IS the system of record). It is NOT what the live provider advertises:
// NewLive passes LiveCaps (live_xapi.go), which adds the extension bits and REMOVES
// CapClone, because no VM.clone / VM.copy is implemented here.
const FullCaps = vp.CapListHosts | vp.CapListVMs | vp.CapGetVM | vp.CapListClusters |
	vp.CapListStorage | vp.CapListNetworks | vp.CapCreateVM | vp.CapPowerStart |
	vp.CapPowerStop | vp.CapPowerReset | vp.CapPowerSuspend | vp.CapDeleteVM |
	vp.CapReconfigureVM | vp.CapSnapshot | vp.CapRevertSnapshot | vp.CapClone |
	vp.CapMigrate | vp.CapExport | vp.CapClusterTopology | vp.CapNodeState |
	vp.CapMetrics | vp.CapEvents

// xapiBackend is the seam between the pure-Go normalization core and a concrete
// XAPI transport. New() with no WithBackend wires an in-memory XAPI fake
// (simBackend, sim_backend.go); NewLive() wires the REAL XML-RPC client
// (liveBackend, live_xapi.go). That live file carries NO build tag and needs no
// go.mod dependency — it speaks the XAPI wire protocol with net/http +
// encoding/xml only.
//
// Operations the core seam cannot express because its methods return no error
// (migration, reset, power transitions) live on OPTIONAL seams a backend may
// additionally satisfy — migrateBackend / resetBackend / powerBackend (live_xapi.go),
// metricsBackend / eventBackend (live_xapi_metrics.go), extBackend
// (live_xapi_storage.go). The simBackend satisfies none of them, so the Provider can
// always tell a live transport from the model.
//
// Methods operate in XAPI-native terms (opaque refs, power_state tokens, byte
// sizes, a pool grouping hosts); the Provider does all contract normalization and
// capability/error mapping.
type xapiBackend interface {
	// connection / session
	version() string
	healthy() bool
	close() error

	// inventory (XAPI-native)
	listHosts() []*xapiHost
	getHost(ref string) (*xapiHost, bool)
	listVMs() []*xapiVM
	getVM(ref string) (*xapiVM, bool)
	listSRs() []*xapiSR
	listNetworks() []*xapiNetwork

	// lifecycle
	createVM(v *xapiVM)   // VM.create
	destroyVM(ref string) // VM.destroy
	// setPowerState returns nothing, so it CANNOT report a refusal. Provider.PowerOp
	// therefore prefers the powerBackend seam (live_xapi.go) and only falls back to
	// this method for the in-memory model.
	setPowerState(ref string, s xapiPowerState)
	vmsOnHost(hostRef string) int

	// snapshots
	listSnapshots(ref string) []vp.Snapshot
	createSnapshot(ref string, snap vp.Snapshot)
	setCurrentSnapshot(ref, snapID string) bool

	// pool / cluster (XAPI has a NATIVE pool)
	pool() *xapiPool
}

// Provider is the Xen/XAPI HypervisorProvider. The core is CGO-free; the
// XAPI-specific transport lives behind the xapiBackend seam.
type Provider struct {
	id        string
	kind      vp.HypervisorKind
	caps      vp.CapabilityMatrix
	clusterID string // XAPI pool opaque ref (cached from the backend pool record)

	backend xapiBackend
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

// WithKind overrides the reported hypervisor kind (default: KindXen). Tests use it
// to confirm the normalized Kind is wired through every entity.
func WithKind(k vp.HypervisorKind) Option { return func(p *Provider) { p.kind = k } }

// WithBackend injects an xapiBackend (default in the default build: a seeded
// in-memory XAPI fake). Live transport is injected via the xen_live build.
func WithBackend(b xapiBackend) Option { return func(p *Provider) { p.backend = b } }

// New constructs a Xen provider. With no WithBackend option it uses the seeded
// in-memory XAPI fake so it can be constructed in tests without a real XenServer.
func New(id string, opts ...Option) *Provider {
	p := &Provider{
		id:      id,
		kind:    vp.KindXen,
		caps:    FullCaps,
		tracker: vp.NewTaskTracker(),
	}
	for _, o := range opts {
		o(p)
	}
	if p.backend == nil {
		p.backend = newSimBackend()
	}
	// The Xen POOL is the contract cluster; cache its opaque ref so every VM/host
	// carries a stable ClusterID.
	if pl := p.backend.pool(); pl != nil {
		p.clusterID = pl.Ref
	}
	return p
}

func (p *Provider) nextID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, atomic.AddInt64(&p.seq, 1))
}

// newRef mints a fresh XAPI-style opaque ref for created entities.
func (p *Provider) newRef(kind string) string {
	return fmt.Sprintf("OpaqueRef:%s-%d", kind, atomic.AddInt64(&p.seq, 1))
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
		return vp.HealthStatus{Healthy: false, Message: "XAPI session unavailable",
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
	for _, raw := range vms {
		v := p.normalizeVM(raw)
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
	raw, ok := p.backend.getVM(id)
	if !ok {
		return nil, vp.ErrNotFound
	}
	v := p.normalizeVM(raw)
	// Raw mirrors what XAPI VM.get_record would surface (the native VM record).
	rawJSON, _ := json.Marshal(map[string]any{
		"ref":               raw.Ref,
		"uuid":              raw.UUID,
		"name_label":        raw.NameLabel,
		"power_state":       string(raw.PowerState),
		"VCPUs_max":         raw.VCPUsMax,
		"memory_static_max": raw.MemoryB,
		"resident_on":       raw.ResidentOn,
		"HVM":               raw.HVM,
		"is_control_domain": raw.IsControl,
	})
	return &vp.VMDetail{VM: v, Raw: rawJSON}, nil
}

func (p *Provider) ListClusters(ctx context.Context) ([]vp.Cluster, error) {
	if !p.caps.Has(vp.CapListClusters) {
		return nil, vp.ErrUnsupported
	}
	// XAPI has a NATIVE pool object; model exactly that pool as the contract
	// cluster grouping every host in the pool (prompt item 3).
	pl := p.backend.pool()
	if pl == nil {
		return []vp.Cluster{}, nil
	}
	return []vp.Cluster{{
		ID:         pl.Ref,
		Name:       pl.NameLabel,
		Kind:       p.kind,
		ProviderID: p.id,
		HostIDs:    append([]string(nil), pl.HostRefs...),
		HAEnabled:  pl.HAEnabled,
	}}, nil
}

func (p *Provider) ListStorage(ctx context.Context) ([]vp.StoragePool, error) {
	if !p.caps.Has(vp.CapListStorage) {
		return nil, vp.ErrUnsupported
	}
	srs := p.backend.listSRs()
	out := make([]vp.StoragePool, 0, len(srs))
	for _, s := range srs {
		out = append(out, p.normalizeSR(s))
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
	ref := p.newRef("VM")
	v := &xapiVM{
		Ref:        ref,
		UUID:       p.nextID("uuid"),
		NameLabel:  spec.Name,
		PowerState: psHalted, // freshly created VMs are Halted
		ResidentOn: spec.HostID,
		VCPUsMax:   spec.VCPUs,
		MemoryB:    spec.MemoryMB * (1 << 20),
		OSDistro:   spec.GuestOS,
		HVM:        true,
		UEFI:       spec.Firmware == vp.FirmwareUEFI,
		Labels:     spec.Labels,
		Created:    time.Now().UTC().Unix(),
	}
	for i, d := range spec.Disks {
		v.VBDs = append(v.VBDs, xapiVBD{
			Ref:      fmt.Sprintf("%s-vbd%d", ref, i),
			Device:   strconv.Itoa(i),
			VDIRef:   fmt.Sprintf("%s-vdi%d", ref, i),
			SRRef:    d.StorageID,
			VirtualB: int64(d.CapacityGB * bytesPerGB),
			Path:     d.SourcePath,
		})
	}
	for i, n := range spec.NICs {
		v.VIFs = append(v.VIFs, xapiVIF{
			Ref:        fmt.Sprintf("%s-vif%d", ref, i),
			MAC:        n.MAC,
			NetworkRef: n.NetworkID,
			Model:      n.Model,
			Attached:   true,
		})
	}
	p.backend.createVM(v)
	return p.finishTask("createVM", ref), nil
}

func (p *Provider) PowerOp(ctx context.Context, vmID string, op vp.PowerOp) (*vp.Task, error) {
	if !op.Valid() {
		return nil, vp.ErrInvalidSpec
	}
	if !p.caps.Has(vp.PowerOpCapability(op)) {
		return nil, vp.ErrUnsupported
	}
	v, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	switch op {
	case vp.PowerStart, vp.PowerResume:
		// start: VM.start (Halted->Running); resume: VM.resume (Suspended->Running).
		if err := p.applyPower(ctx, vmID, psRunning); err != nil {
			return nil, err
		}
	case vp.PowerReset:
		// VM.hard_reboot is a power-cycle, not a start: see resetVM below. It used to
		// share the PowerStart branch, so a reset of an already-Running VM changed
		// nothing and still reported success (audit 2026-08-08, finding #4/#11).
		if err := p.resetVM(ctx, vmID, v); err != nil {
			return nil, err
		}
	case vp.PowerStop:
		// VM.clean_shutdown / hard_shutdown -> Halted.
		if err := p.applyPower(ctx, vmID, psHalted); err != nil {
			return nil, err
		}
	case vp.PowerSuspend:
		// VM.suspend -> Suspended (whole-VM state saved to disk).
		if err := p.applyPower(ctx, vmID, psSuspended); err != nil {
			return nil, err
		}
	}
	return p.finishTask("powerOp", vmID), nil
}

// applyPower drives the VM to a target XAPI power_state and PROPAGATES the pool's
// answer, so start / stop / suspend are exactly as honest as reset already was.
//
// Why this exists: the core xapiBackend.setPowerState seam returns nothing, so the live
// XML-RPC backend used to park a refused VM.start / VM.clean_shutdown / VM.suspend in
// liveBackend.lastErr — a field read NOWHERE in this repository — and PowerOp went on to
// return a TaskSucceeded. A VM the pool refused to start (VM_BAD_POWER_STATE,
// HOST_NOT_ENOUGH_FREE_MEMORY) was reported as started (audit 2026-08-08). The
// powerBackend seam (live_xapi.go) exists to return that answer.
//
// The three branches mirror resetVM's: real transport when one is wired, a HARD error on
// a live session with no transport (never fall through to the model), and the in-memory
// mutation for the sim/test backend only.
func (p *Provider) applyPower(ctx context.Context, vmID string, s xapiPowerState) error {
	if pb, wired := p.backend.(powerBackend); wired {
		return pb.powerVM(ctx, vmID, s)
	}
	if _, isLive := p.backend.(*liveBackend); isLive {
		// Defense-in-depth: the live XAPI backend does implement powerBackend
		// (compile-time assertion in live_xapi.go), so this is unreachable today. If it
		// ever were reachable, a hard error is the only honest answer.
		return fmt.Errorf("%w: xen live power transition to %s not wired on this build",
			vp.ErrUnsupported, string(s))
	}
	// SIM/TEST backend only (never a live provider): the in-memory model IS the
	// inventory, so setting the power_state is the entire operation and cannot fail.
	p.backend.setPowerState(vmID, s)
	return nil
}

// resetVM power-cycles a RUNNING VM via the XAPI VM.hard_reboot call (the API
// behind `xe vm-reboot --force`: the domain is destroyed and rebuilt without a
// guest-side shutdown).
//
// Two things are deliberate here:
//
//   - hard_reboot only applies to a Running VM. XAPI answers VM_BAD_POWER_STATE for
//     a Halted/Suspended one (mapped to ErrConflict), so we refuse it up front
//     rather than quietly starting the VM instead — which is what routing reset
//     through VM.start used to do.
//   - On a LIVE XAPI session the reboot MUST reach the pool. If the live backend
//     somehow does not carry the resetBackend seam we hard-error rather than fall
//     through to the in-memory branch and report a success that never happened
//     (same rule as ExportVM on hyperv/provider.go).
func (p *Provider) resetVM(ctx context.Context, vmID string, v *xapiVM) error {
	if normalizeState(v.PowerState) != vp.StateRunning {
		return vp.ErrConflict
	}
	if rb, wired := p.backend.(resetBackend); wired {
		return rb.resetVM(ctx, vmID)
	}
	if _, isLive := p.backend.(*liveBackend); isLive {
		// Defense-in-depth: the live XAPI backend does implement resetBackend
		// (compile-time assertion in live_xapi.go), so this is unreachable today.
		return fmt.Errorf("%w: xen live VM.hard_reboot not wired on this build", vp.ErrUnsupported)
	}
	// SIM/TEST backend only (never a live provider): the in-memory model has no
	// transient reboot state — a power-cycle leaves the VM Running, which is the
	// honest end state of a hard_reboot in that model.
	p.backend.setPowerState(vmID, psRunning)
	return nil
}

func (p *Provider) DeleteVM(ctx context.Context, vmID string, opts vp.DeleteOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapDeleteVM) {
		return nil, vp.ErrUnsupported
	}
	v, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if v.IsControl {
		// control domain / protected: never deletable.
		return nil, vp.ErrConflict
	}
	if normalizeState(v.PowerState) == vp.StateRunning && !opts.Force {
		return nil, vp.ErrConflict
	}
	// DeleteDisks on a LIVE pool: REFUSE. destroyVM is VM.destroy (live_xapi.go), which
	// destroys the VM record and its VBDs and leaves every VDI in place — XAPI has no
	// "destroy with disks" call at all; deleting the data means enumerating VBD.get_VDI
	// and issuing VDI.destroy per disk, and no such code exists here. The option was
	// accepted, persisted and displayed by the UI, and honoured by nobody (audit finding
	// §7): the operator ticked "also delete the disks", got a success, and the VDIs stayed
	// on the SR consuming space nobody tracks any more. Refusing names the gap; deleting
	// the VM anyway would silently perform a DIFFERENT operation from the one requested.
	//
	// DeleteDisks:false is honoured exactly as asked — that IS what VM.destroy does — so
	// the common path is unaffected.
	if opts.DeleteDisks {
		if _, isLive := p.backend.(*liveBackend); isLive {
			return nil, fmt.Errorf(
				"%w: xen cannot delete a VM's disks: VM.destroy removes the VM and its VBDs "+
					"but leaves the VDIs, and no VDI.destroy pass is implemented on this build; "+
					"VM %s was NOT deleted. Re-run without deleteDisks to remove the VM and "+
					"delete its VDIs from the SR manually", vp.ErrUnsupported, vmID)
		}
	}
	// Force on a running VM shuts it down first (VM.clean_shutdown, falling back to
	// VM.hard_shutdown).
	//
	// HONEST NOTE (2026-08-09): this call goes through the no-error seam, so a refused
	// shutdown is discarded here, and destroyVM below discards its own error the same
	// way — DeleteVM can still report a success for a VM XAPI did not destroy (audit
	// 2026-08-08 finding #15). That is a separate defect from the power-op propagation
	// fixed above and is deliberately NOT patched half-way here: making the shutdown
	// honest while the destroy stays silent would only move the lie one line down. It is
	// the seam-widening wave's item, not this one's.
	if normalizeState(v.PowerState) == vp.StateRunning && opts.Force {
		p.backend.setPowerState(vmID, psHalted)
	}
	p.backend.destroyVM(vmID)
	return p.finishTask("deleteVM", vmID), nil
}

func (p *Provider) ReconfigureVM(ctx context.Context, vmID string, spec vp.VMReconfigureSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapReconfigureVM) {
		return nil, vp.ErrUnsupported
	}
	v, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if spec.VCPUs != nil {
		if *spec.VCPUs <= 0 {
			return nil, vp.ErrInvalidSpec
		}
		v.VCPUsMax = *spec.VCPUs
	}
	if spec.MemoryMB != nil {
		if *spec.MemoryMB <= 0 {
			return nil, vp.ErrInvalidSpec
		}
		v.MemoryB = *spec.MemoryMB * (1 << 20)
	}
	for i, d := range spec.AddDisks {
		v.VBDs = append(v.VBDs, xapiVBD{
			Ref:      fmt.Sprintf("%s-vbd%d", v.Ref, len(v.VBDs)+i),
			Device:   strconv.Itoa(len(v.VBDs) + i),
			VDIRef:   fmt.Sprintf("%s-vdi%d", v.Ref, len(v.VBDs)+i),
			SRRef:    d.StorageID,
			VirtualB: int64(d.CapacityGB * bytesPerGB),
			Path:     d.SourcePath,
		})
	}
	for i, n := range spec.AddNICs {
		v.VIFs = append(v.VIFs, xapiVIF{
			Ref:        fmt.Sprintf("%s-vif%d", v.Ref, len(v.VIFs)+i),
			MAC:        n.MAC,
			NetworkRef: n.NetworkID,
			Model:      n.Model,
			Attached:   true,
		})
	}
	if spec.Labels != nil {
		if v.Labels == nil {
			v.Labels = map[string]string{}
		}
		for k, val := range spec.Labels {
			v.Labels[k] = val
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
		ID:          p.newRef("VM"), // XAPI snapshots are themselves VM objects (opaque refs)
		VMID:        vmID,
		Name:        opts.Name,
		Description: opts.Description,
		HasMemory:   opts.Memory, // VM.checkpoint includes memory; VM.snapshot does not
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
	// LIVE path: a real XAPI session is attached, so the copy must be a REAL VM.clone
	// (CoW/linked) or VM.copy (full) — the calls that duplicate the VDIs and give the new
	// VM its own VIFs with fresh MACs. NEITHER exists anywhere in this package; both
	// appear only in comments. Until 2026-08-09 this method fell straight into the block
	// below, copying the xapiVM struct and handing it to createVM, which issues a bare
	// VM.create with no VDI.create, no VBD.create and no VIF.create (live_xapi.go): the
	// source's disks and NICs existed in the clone as Go struct fields and nowhere in the
	// pool. The operator got "clone succeeded" and an empty, diskless VM (audit findings
	// §6 and §16), started as well when spec.PowerOn was set.
	//
	// NewLive no longer advertises CapClone (LiveCaps), so the cap gate at the top of this
	// method normally fires first and the UI greys the action out; this branch is the
	// defence-in-depth that guarantees no build can fake the copy even if a matrix is
	// overridden — the same rule MigrateVM and ExportVM are locked to.
	if _, isLive := p.backend.(*liveBackend); isLive {
		return nil, fmt.Errorf(
			"%w: xen VM clone is not implemented on this build (no VM.clone / VM.copy); "+
				"VM %s was NOT cloned and no VM named %q was created",
			vp.ErrUnsupported, vmID, spec.Name)
	}
	// SIM/TEST backend only: the in-memory model IS the inventory, so registering a deep
	// copy of the source record IS the clone — the copied VBD/VIF lists are the clone's,
	// there are no VDIs behind them to duplicate.
	ref := p.newRef("VM")
	clone := *src
	clone.Ref = ref
	clone.UUID = p.nextID("uuid")
	clone.NameLabel = spec.Name
	clone.Labels = cloneLabels(src.Labels)
	clone.IsControl = false
	clone.PowerState = psHalted
	if spec.PowerOn {
		clone.PowerState = psRunning
	}
	if spec.HostID != "" {
		clone.ResidentOn = spec.HostID
	}
	// deep-copy VBDs/VIFs so the clone is independent
	clone.VBDs = append([]xapiVBD(nil), src.VBDs...)
	clone.VIFs = append([]xapiVIF(nil), src.VIFs...)
	p.backend.createVM(&clone)
	return p.finishTask("clone", ref), nil
}

// --- migration ---

func (p *Provider) MigrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapMigrate) {
		return nil, vp.ErrUnsupported
	}
	v, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if _, ok := p.backend.getHost(targetHost); !ok {
		return nil, vp.ErrInvalidSpec
	}
	// LIVE path: a real XAPI session is attached. Issue the REAL VM.pool_migrate
	// (XenMotion) against the pool and let an XAPI Failure surface as a mapped
	// sentinel. Until 2026-08-08 this method only assigned targetHost onto the record
	// returned by getVM, which on the live backend is a throwaway copy rebuilt from
	// VM.get_all_records on every call: the VM never moved and the task was still
	// reported TaskSucceeded (audit finding §4).
	if mb, wired := p.backend.(migrateBackend); wired {
		if err := mb.migrateVM(ctx, vmID, targetHost, opts); err != nil {
			return nil, err
		}
		return p.finishTask("migrate", vmID), nil
	}
	if _, isLive := p.backend.(*liveBackend); isLive {
		// Defense-in-depth: the live XAPI backend does implement migrateBackend
		// (compile-time assertion in live_xapi.go), so this is unreachable today. If
		// it ever were reachable, a hard error is the only honest answer — a
		// migration that did not happen must never be reported as succeeded.
		return nil, fmt.Errorf("%w: xen live XenMotion (VM.pool_migrate) not wired on this build", vp.ErrUnsupported)
	}
	// SIM/TEST backend only: the in-memory model IS the inventory, so re-placing the
	// VM on the target host is the entire operation. getVM hands back the model's own
	// record there, so the mutation is visible to every subsequent read.
	v.ResidentOn = targetHost
	return p.finishTask("migrate", vmID), nil
}

func (p *Provider) ExportVM(ctx context.Context, vmID string, format vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	if !p.caps.Has(vp.CapExport) {
		return nil, nil, vp.ErrUnsupported
	}
	if !format.Valid() {
		return nil, nil, vp.ErrInvalidSpec
	}
	v, ok := p.backend.getVM(vmID)
	if !ok {
		return nil, nil, vp.ErrNotFound
	}
	// LIVE path: a REAL XAPI connection is attached. Export the VM as an XVA via the
	// XAPI HTTP export handler (GET /export?session_id=...&uuid=...), authenticated by
	// the already-established XML-RPC session, and stream the response body straight to
	// the caller. NO placeholder, NO buffering: a real stream or a CLEAR error.
	if live, isLive := p.backend.(*liveBackend); isLive {
		body, size, err := live.exportStream(ctx, v.UUID)
		if err != nil {
			return nil, nil, err
		}
		// The XAPI export artifact is an XVA archive (a tar of VM metadata + VHD disk
		// images), not a single bare disk image. The contract's DiskFormat has no "xva"
		// member, so we echo the caller's requested (already-validated) format as the
		// logical target and surface the raw XVA stream; the caller treats it as an
		// opaque V2V/backup blob. SizeBytes is the HTTP Content-Length when XAPI sends
		// one (often -1/unknown for the chunked XVA stream).
		info := &vp.ExportInfo{
			Format:     format,
			SizeBytes:  size,
			DiskCount:  len(v.VBDs),
			SourceVMID: vmID,
			GuestOS:    v.OSDistro,
			Firmware:   normalizeFirmware(v),
		}
		return body, info, nil
	}
	// Stand in for the XAPI export HTTP handler streaming the VM's xva / disk(s).
	payload := fmt.Sprintf("XENEXPORT\x00provider=%s\x00vm=%s\x00format=%s\n", p.id, vmID, format)
	info := &vp.ExportInfo{
		Format:     format,
		SizeBytes:  int64(len(payload)),
		DiskCount:  len(v.VBDs),
		SourceVMID: vmID,
		GuestOS:    v.OSDistro,
		Firmware:   normalizeFirmware(v),
	}
	return io.NopCloser(strings.NewReader(payload)), info, nil
}

// --- cluster & HA ---

func (p *Provider) GetClusterTopology(ctx context.Context, clusterID string) (*vp.Topology, error) {
	if !p.caps.Has(vp.CapClusterTopology) {
		return nil, vp.ErrUnsupported
	}
	pl := p.backend.pool()
	if pl == nil || clusterID != pl.Ref {
		return nil, vp.ErrNotFound
	}
	top := &vp.Topology{ClusterID: clusterID, Placement: map[string]string{}}
	for _, h := range p.backend.listHosts() {
		nh := p.normalizeHost(h)
		top.Nodes = append(top.Nodes, vp.NodeState{
			NodeID: nh.ID, State: nh.State, VMCount: nh.VMCount, UpdatedAt: time.Now().UTC(),
		})
	}
	for _, v := range p.backend.listVMs() {
		top.Placement[v.Ref] = v.ResidentOn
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
	nh := p.normalizeHost(h)
	return &vp.NodeState{
		NodeID: nodeID, State: nh.State, VMCount: nh.VMCount, UpdatedAt: time.Now().UTC(),
	}, nil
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
	// LIVE path: the real XAPI backend serves REAL per-VM/host metrics via
	// VM.get_metrics / VM_metrics.get_record (CPU% from VCPUs_utilisation,
	// memory_actual/memory_target) plus VIF.get_metrics / VBD.get_metrics for
	// net/disk throughput. NOTHING is fabricated; a non-running VM yields ZERO
	// samples (see live_xapi_metrics.go).
	if mb, ok := p.backend.(metricsBackend); ok {
		return mb.metrics(ctx, entityID, window)
	}
	base := window.Since
	if base.IsZero() {
		base = time.Now().Add(-5 * time.Minute).UTC()
	}
	step := window.StepSecond
	if step <= 0 {
		step = 30 // XAPI RRD default consolidation step
	}
	series := &vp.MetricSeries{EntityID: entityID}
	for i := 0; i < 5; i++ {
		series.Samples = append(series.Samples, vp.MetricSample{
			Timestamp:      base.Add(time.Duration(i*step) * time.Second),
			CPUPercent:     float64(9 + i*6),
			MemUsageBytes:  uint64(1<<30) + uint64(i)<<20,
			MemLimitBytes:  4 << 30,
			NetRxBytes:     uint64(i) * 1400,
			NetTxBytes:     uint64(i) * 1000,
			DiskReadBytes:  uint64(i) * 4096,
			DiskWriteBytes: uint64(i) * 8192,
		})
	}
	return series, nil
}

func (p *Provider) StreamEvents(ctx context.Context) (<-chan vp.Event, error) {
	if !p.caps.Has(vp.CapEvents) {
		return nil, vp.ErrUnsupported
	}
	ch := make(chan vp.Event, 8)
	// LIVE path: the real XAPI backend streams REAL events via event.from
	// (long-poll, token-tracked) for the VM/host/pool classes, falling back to
	// real inventory-state polling when event.from is unavailable.
	if eb, ok := p.backend.(eventBackend); ok {
		go eb.streamEvents(ctx, p.id, ch)
		return ch, nil
	}
	// SIM/TEST path: emit one truthful vm.state event per VM reflecting its
	// CURRENT state, then close. No fabricated heartbeat content. (the sim
	// backend is a non-live model; a snapshot of real inventory state is the
	// honest event surface — the live XAPI backend takes the eventBackend path
	// above for the real event.from subscription.)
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
		for _, raw := range vms {
			v := p.normalizeVM(raw)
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

// --- extension: storage / ISO write (StorageProvider) + network write (NetworkWriter) ---
//
// These mirror the KVM/ESXi extension pattern: the *Provider always implements
// the StorageProvider / NetworkWriter interfaces, but each method gates on the
// matching Capability bit AND a live extBackend. The sim backend does NOT
// implement extBackend, so the default sim-backed provider (plain FullCaps, no
// CapStorageWrite/CapNetworkWrite) returns ErrUnsupported — it never advertises
// the write bits. The live XAPI backend (LiveCaps) performs the real
// VDI.create/destroy + network.create/destroy calls.

// ext returns the backend's extension surface if it implements one (i.e. the
// live XAPI backend); the sim backend does not, so callers fall back to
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

func unixUTC(s int64) time.Time { return time.Unix(s, 0).UTC() }

// compile-time assertions: *Provider satisfies the core contract plus the
// optional storage/network write extension interfaces (StorageProvider /
// NetworkWriter). Each method gates on its capability bit + a live extBackend,
// so a sim-backed provider (no CapStorageWrite/CapNetworkWrite) cleanly returns
// ErrUnsupported for these operations.
var (
	_ vp.HypervisorProvider = (*Provider)(nil)
	_ vp.StorageProvider    = (*Provider)(nil)
	_ vp.NetworkWriter      = (*Provider)(nil)
)
