// modeled on server/internal/vprovider/kvm/live_libvirt.go (see CASTOR-REUSE.md)
//
// live_vsphere.go is the REAL VMware vSphere/ESXi backend. It is PURE Go — it speaks
// the official vSphere SOAP API via github.com/vmware/govmomi, which is itself
// CGO-free — so it compiles everywhere and carries NO build tag: the distroless,
// CGO_ENABLED=0 Linux image (D-005 / D-007) stays intact. It satisfies the existing
// vsphereBackend seam (esxi.go) so the pure-Go normalization core in esxi.go /
// vsphere.go is reused verbatim against a real vCenter/ESXi (or, in tests, against
// govmomi's in-process vcsim simulator, which faithfully implements the vSphere API).
//
// Official vSphere API surface used (via govmomi, 1:1 with the vim25 SOAP API):
//   connection : govmomi.NewClient(ctx, url, insecure) (SOAP login),
//                Client.ServiceContent.About (version), client.Logout
//   inventory  : view.Manager + ContainerView + property.Collector.Retrieve to
//                list mo.VirtualMachine / mo.HostSystem / mo.ClusterComputeResource /
//                mo.Datastore / mo.Network
//   lifecycle  : object.VirtualMachine.PowerOn / PowerOff / Suspend / Reset,
//                object.Folder.CreateVM_Task, object.VirtualMachine.Destroy_Task,
//                object.VirtualMachine.Reconfigure
//   snapshots  : object.VirtualMachine.CreateSnapshot, RevertToSnapshot
//   clone      : object.VirtualMachine.Clone (CloneVM_Task)
//   migrate    : object.VirtualMachine.Relocate / Migrate (vMotion)
//   faults     : task.Error / soap faults mapped to vp.ErrNotFound / ErrConflict /
//                ErrInvalidSpec via mapVimErr
//
// The vsphereBackend seam methods are synchronous and DO NOT return errors (they
// mirror an in-memory model). The live backend therefore performs the SOAP call
// eagerly, records the last transport error, and flips healthy()->false on a hard
// transport failure so HealthCheck surfaces it. Read methods refresh a cached
// snapshot of vSphere managed objects keyed by moRef so getVM/getHost resolve native
// object handles for the write path.
package esxi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"io"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/nfc"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/task"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// liveBackend is the real, pure-Go govmomi vSphere backend.
type liveBackend struct {
	endpoint string

	mu       sync.RWMutex
	client   *govmomi.Client
	ver      string
	healthOK bool
	lastErr  error

	// handle cache: moRef(string) -> native object reference, refreshed on list.
	vmRefs   map[string]types.ManagedObjectReference
	hostRefs map[string]types.ManagedObjectReference
}

// LiveCaps is FullCaps plus the extension capability bits the REAL govmomi
// backend fulfils: storage/ISO write (VirtualDiskManager + Datastore.Upload),
// network write (HostNetworkSystem AddVirtualSwitch/AddPortGroup), HA failover
// (VirtualMachine.Relocate) and DRS placement recommendations
// (ClusterComputeResource.Recommendation). The sim-backed esxi.New keeps plain
// FullCaps (no live backend behind it), so the default provider does NOT advertise
// these bits and the extension methods return ErrUnsupported.
//
// MINUS CapClone (2026-08-09): there is no CloneVM_Task anywhere in this package.
// Provider.Clone built a Go copy of the vsphereVM struct and handed it to createVM,
// which is CreateVM_Task for a NEW machine — so on a real vCenter a "clone" produced an
// empty VM with none of the source's VMDKs, reported as a succeeded task (audit finding
// §6). A capability bit is a promise the UI turns into an enabled button; the honest
// state is a greyed-out Clone with a reason. The bit returns the day this backend grows
// a real CloneVM_Task implementation (see Provider.Clone).
const LiveCaps = (FullCaps &^ vp.CapClone) | vp.CapStorageWrite | vp.CapNetworkWrite |
	vp.CapFailover | vp.CapDRSPlacement

// NewLive constructs a Provider backed by a REAL vSphere connection. endpoint is the
// vCenter/ESXi SDK URL ("vcenter.lab.local" or "https://vcenter/sdk"); user/pass are
// the SOAP credentials; insecure skips TLS verification (lab/self-signed certs).
// The live backend additionally services the storage/network extension contract
// against the real vSphere API, so the live provider advertises LiveCaps (FullCaps
// + CapStorageWrite + CapNetworkWrite).
func NewLive(id, endpoint, user, pass string, insecure bool, opts ...Option) (*Provider, error) {
	be, err := newLiveBackend(context.Background(), endpoint, user, pass, insecure)
	if err != nil {
		return nil, err
	}
	opts = append(opts, WithBackend(be), WithCaps(LiveCaps))
	return New(id, opts...), nil
}

// newLiveBackend dials vSphere and runs the official SOAP login
// (govmomi.NewClient), then caches the server version.
func newLiveBackend(ctx context.Context, endpoint, user, pass string, insecure bool) (*liveBackend, error) {
	u, err := soap.ParseURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("esxi: parse vSphere URL %q: %w", endpoint, err)
	}
	if u == nil {
		return nil, fmt.Errorf("esxi: empty vSphere URL")
	}
	if user != "" {
		u.User = url.UserPassword(user, pass)
	}
	c, err := govmomi.NewClient(ctx, u, insecure)
	if err != nil {
		return nil, fmt.Errorf("esxi: vSphere SOAP login: %w", err)
	}
	be := &liveBackend{
		endpoint: endpoint,
		client:   c,
		healthOK: true,
		vmRefs:   map[string]types.ManagedObjectReference{},
		hostRefs: map[string]types.ManagedObjectReference{},
	}
	be.ver = c.ServiceContent.About.FullName
	return be, nil
}

// fail records a transport error. A hard transport failure (connection-level) marks
// the backend unhealthy; logical vim faults do not.
func (b *liveBackend) fail(err error) {
	if err == nil {
		return
	}
	b.mu.Lock()
	b.lastErr = err
	if isTransportError(err) {
		b.healthOK = false
	}
	b.mu.Unlock()
}

// isTransportError reports a connection-level failure (not a logical vim fault, which
// surfaces as a task.Error / soap.Fault).
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	var te task.Error
	if errors.As(err, &te) {
		return false
	}
	if soap.IsSoapFault(err) || soap.IsVimFault(err) {
		return false
	}
	return true
}

// --- connection ---

func (b *liveBackend) version() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.ver
}

func (b *liveBackend) healthy() bool {
	b.mu.RLock()
	c := b.client
	ok := b.healthOK
	b.mu.RUnlock()
	if !ok || c == nil {
		return false
	}
	// Active probe: SessionManager.UserSession round-trips to the server cheaply.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	active, err := c.SessionManager.UserSession(ctx)
	if err != nil {
		b.fail(err)
		return false
	}
	return active != nil
}

func (b *liveBackend) close() error {
	b.mu.Lock()
	c := b.client
	b.client = nil
	b.healthOK = false
	b.mu.Unlock()
	if c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return c.Logout(ctx)
	}
	return nil
}

// --- inventory walks (view.Manager + property.Collector) ---

// retrieve walks a ContainerView of one managed-object kind and fills dst (a pointer
// to a slice of mo.* structs) using the property collector. This is the canonical
// govmomi inventory pattern.
func (b *liveBackend) retrieve(kind string, props []string, dst any) bool {
	b.mu.RLock()
	c := b.client
	b.mu.RUnlock()
	if c == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m := view.NewManager(c.Client)
	v, err := m.CreateContainerView(ctx, c.ServiceContent.RootFolder, []string{kind}, true)
	if err != nil {
		b.fail(err)
		return false
	}
	defer func() { _ = v.Destroy(ctx) }()
	if err := v.Retrieve(ctx, []string{kind}, props, dst); err != nil {
		b.fail(err)
		return false
	}
	return true
}

func (b *liveBackend) listHosts() []*vsphereHost {
	var hosts []mo.HostSystem
	if !b.retrieve("HostSystem",
		[]string{"name", "parent", "runtime", "hardware", "summary", "config.product"}, &hosts) {
		return nil
	}
	out := make([]*vsphereHost, 0, len(hosts))
	refs := make(map[string]types.ManagedObjectReference, len(hosts))
	for i := range hosts {
		h := &hosts[i]
		refs[h.Self.Value] = h.Self
		out = append(out, convertHost(h))
	}
	b.mu.Lock()
	b.hostRefs = refs
	b.mu.Unlock()
	return out
}

func (b *liveBackend) getHost(moRef string) (*vsphereHost, bool) {
	for _, h := range b.listHosts() {
		if h.MoRef == moRef {
			return h, true
		}
	}
	return nil, false
}

func (b *liveBackend) listVMs() []*vsphereVM {
	var vms []mo.VirtualMachine
	if !b.retrieve("VirtualMachine",
		[]string{"name", "config", "runtime", "guest", "summary"}, &vms) {
		return nil
	}
	out := make([]*vsphereVM, 0, len(vms))
	refs := make(map[string]types.ManagedObjectReference, len(vms))
	for i := range vms {
		vm := &vms[i]
		refs[vm.Self.Value] = vm.Self
		out = append(out, convertVM(vm))
	}
	b.mu.Lock()
	b.vmRefs = refs
	b.mu.Unlock()
	return out
}

func (b *liveBackend) getVM(moRef string) (*vsphereVM, bool) {
	for _, vm := range b.listVMs() {
		if vm.MoRef == moRef {
			return vm, true
		}
	}
	return nil, false
}

func (b *liveBackend) listClusters() []*vsphereCluster {
	var cls []mo.ClusterComputeResource
	if !b.retrieve("ClusterComputeResource",
		[]string{"name", "host", "configuration"}, &cls) {
		return nil
	}
	out := make([]*vsphereCluster, 0, len(cls))
	for i := range cls {
		out = append(out, convertCluster(&cls[i]))
	}
	return out
}

func (b *liveBackend) getCluster(moRef string) (*vsphereCluster, bool) {
	for _, c := range b.listClusters() {
		if c.MoRef == moRef {
			return c, true
		}
	}
	return nil, false
}

func (b *liveBackend) listDatastores() []*vsphereDatastore {
	var dss []mo.Datastore
	if !b.retrieve("Datastore", []string{"name", "summary", "host"}, &dss) {
		return nil
	}
	out := make([]*vsphereDatastore, 0, len(dss))
	for i := range dss {
		out = append(out, convertDatastore(&dss[i]))
	}
	return out
}

func (b *liveBackend) listNetworks() []*vsphereNetwork {
	var nets []mo.Network
	if !b.retrieve("Network", []string{"name", "summary"}, &nets) {
		return nil
	}
	out := make([]*vsphereNetwork, 0, len(nets))
	for i := range nets {
		out = append(out, convertNetwork(&nets[i]))
	}
	return out
}

// --- lifecycle ---

func (b *liveBackend) createVM(vm *vsphereVM) {
	b.mu.RLock()
	c := b.client
	b.mu.RUnlock()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	finder := find.NewFinder(c.Client, true)
	dc, err := finder.DefaultDatacenter(ctx)
	if err != nil {
		b.fail(err)
		return
	}
	finder.SetDatacenter(dc)
	folders, err := dc.Folders(ctx)
	if err != nil {
		b.fail(err)
		return
	}
	var hostObj *object.HostSystem
	if vm.HostRef != "" {
		hr := types.ManagedObjectReference{Type: "HostSystem", Value: vm.HostRef}
		hostObj = object.NewHostSystem(c.Client, hr)
	}
	// Resolve a resource pool. Prefer the requested host's pool; otherwise pick the
	// first resource pool in the datacenter. DefaultResourcePool errors when several
	// compute resources exist (the common multi-host/cluster case), so we resolve
	// explicitly.
	var pool *object.ResourcePool
	if hostObj != nil {
		if rp, err := hostObj.ResourcePool(ctx); err == nil {
			pool = rp
		}
	}
	if pool == nil {
		pools, err := finder.ResourcePoolList(ctx, "*")
		if err != nil || len(pools) == 0 {
			if rp, derr := finder.DefaultResourcePool(ctx); derr == nil {
				pool = rp
			} else {
				b.fail(err)
				return
			}
		} else {
			pool = pools[0]
		}
	}
	// Resolve a datastore NAME for the VM home path. The spec carries a datastore
	// moRef (StorageID); if absent, fall back to the datacenter's default datastore.
	dsName := ""
	if len(vm.Disks) > 0 && vm.Disks[0].DatastoreID != "" {
		dsRef := types.ManagedObjectReference{Type: "Datastore", Value: vm.Disks[0].DatastoreID}
		var moDS mo.Datastore
		if pc := property.DefaultCollector(c.Client); pc != nil {
			if err := pc.RetrieveOne(ctx, dsRef, []string{"name"}, &moDS); err == nil {
				dsName = moDS.Name
			}
		}
	}
	if dsName == "" {
		if ds, err := finder.DefaultDatastore(ctx); err == nil {
			dsName = ds.Name()
		} else if dss, derr := finder.DatastoreList(ctx, "*"); derr == nil && len(dss) > 0 {
			dsName = dss[0].Name()
		} else {
			dsName = "datastore1"
		}
	}
	spec := types.VirtualMachineConfigSpec{
		Name:     vm.Name,
		NumCPUs:  int32(vm.NumCPU),
		MemoryMB: vm.MemoryMB,
		GuestId:  vm.GuestID,
		Files:    &types.VirtualMachineFileInfo{VmPathName: fmt.Sprintf("[%s]", dsName)},
	}
	if vm.Firmware == vp.FirmwareUEFI {
		spec.Firmware = string(types.GuestOsDescriptorFirmwareTypeEfi)
	} else if vm.Firmware == vp.FirmwareBIOS {
		spec.Firmware = string(types.GuestOsDescriptorFirmwareTypeBios)
	}
	t, err := folders.VmFolder.CreateVM(ctx, spec, pool, hostObj)
	if err != nil {
		b.fail(err)
		return
	}
	info, err := t.WaitForResult(ctx, nil)
	if err != nil {
		b.fail(err)
		return
	}
	if ref, ok := info.Result.(types.ManagedObjectReference); ok {
		// Reflect the real vCenter-assigned moRef back into the model.
		vm.MoRef = ref.Value
		b.mu.Lock()
		b.vmRefs[ref.Value] = ref
		b.mu.Unlock()
	}
}

// destroyVM is the core vsphereBackend seam method, which by construction takes no
// option and returns no error. It delegates to deleteVM with deleteDisks=true — the only
// behaviour Destroy_Task has — and DISCARDS the answer.
//
// NOTHING should call this: Provider.DeleteVM takes the deleteBackend seam below
// precisely so DeleteOptions.DeleteDisks selects the right vSphere operation and so a
// refused deletion can no longer be reported as a succeeded task. It remains only because
// the core interface requires the method, and it delegates rather than duplicating.
func (b *liveBackend) destroyVM(moRef string) {
	_ = b.deleteVM(context.Background(), moRef, true)
}

// deleteVM removes moRef with the vSphere operation that MATCHES the caller's intent,
// and returns what vCenter answered. It satisfies the deleteBackend seam consumed by
// Provider.DeleteVM.
//
//   - deleteDisks=true  -> object.VirtualMachine.Destroy (Destroy_Task): deletes the VM
//     and every file in its home directory, VMDKs included. This is "Delete from Disk".
//   - deleteDisks=false -> object.VirtualMachine.Unregister (UnregisterVM): removes the
//     VM from inventory and leaves every file on the datastore. This is "Remove from
//     Inventory", and it is the operation that matches an unticked "also delete the
//     disks" box — the same semantics Hyper-V's Remove-VM, libvirt's undefine and XAPI's
//     VM.destroy have, none of which touch the disks either.
//
// Before 2026-08-09 both cases ran Destroy_Task, so a delete meant to PRESERVE the data
// erased it (audit finding §7). UnregisterVM returns no task — it completes or faults
// synchronously — which is why only one branch waits for a task.
func (b *liveBackend) deleteVM(ctx context.Context, moRef string, deleteDisks bool) error {
	_, vm, ok := b.vmObject(moRef)
	if !ok {
		return vp.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if deleteDisks {
		t, err := vm.Destroy(ctx)
		if err != nil {
			b.fail(err)
			return mapVimErr(err)
		}
		if _, err := t.WaitForResult(ctx, nil); err != nil {
			b.fail(err)
			return mapVimErr(err)
		}
	} else if err := vm.Unregister(ctx); err != nil {
		b.fail(err)
		return mapVimErr(err)
	}
	b.mu.Lock()
	delete(b.vmRefs, moRef)
	b.mu.Unlock()
	return nil
}

// setPower is the core vsphereBackend seam method, which by construction returns no
// error. It delegates to powerVM and DISCARDS the answer — powerVM has already recorded
// the failure via fail(), which is what flips healthy() on a transport error, but the
// caller of this method has no way to learn the host refused.
//
// NOTHING should call this when it needs to know whether the host obeyed:
// Provider.PowerOp takes the powerBackend seam precisely so a refused PowerOnVM_Task /
// PowerOffVM_Task / SuspendVM_Task can no longer be reported as a succeeded task. Since
// 2026-08-09 DeleteVM's force power-off (esxi.go) takes that seam too, so this void
// variant has no caller left on a live connection.
func (b *liveBackend) setPower(moRef string, s powerState) {
	_ = b.powerVM(context.Background(), moRef, s)
}

// powerVM drives moRef to the requested vSphere power state with the OFFICIAL
// object.VirtualMachine calls — PowerOn (PowerOnVM_Task), PowerOff
// (PowerOffVM_Task), Suspend (SuspendVM_Task) — waits for the task and RETURNS what
// vCenter/ESXi answered, mapped to a contract sentinel by mapVimErr (typically
// InvalidPowerState -> ErrConflict when the VM is already in the target state).
// It satisfies the powerBackend seam consumed by Provider.PowerOp.
//
// b.fail() is still called on failure: it is what marks the backend unhealthy on a
// connection-level error. The difference with the pre-2026-08-09 code is that the
// error is ALSO returned, so the caller can no longer report a success the
// hypervisor refused.
func (b *liveBackend) powerVM(ctx context.Context, moRef string, s powerState) error {
	_, vm, ok := b.vmObject(moRef)
	if !ok {
		return vp.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var (
		t   *object.Task
		err error
	)
	switch s {
	case powerOn:
		t, err = vm.PowerOn(ctx)
	case powerOff:
		t, err = vm.PowerOff(ctx)
	case powerSuspended:
		t, err = vm.Suspend(ctx)
	default:
		// No vSphere task exists for any other token (a reset is ResetVM_Task, served
		// by resetVM below). Refusing beats silently doing nothing and reporting OK.
		return fmt.Errorf("%w: esxi: no power transition for target state %q", vp.ErrInvalidSpec, s.raw())
	}
	if err != nil {
		b.fail(err)
		return mapVimErr(err)
	}
	if _, err := t.WaitForResult(ctx, nil); err != nil {
		b.fail(err)
		return mapVimErr(err)
	}
	return nil
}

func (b *liveBackend) vmsOnHost(hostRef string) int {
	n := 0
	for _, vm := range b.listVMs() {
		if vm.HostRef == hostRef {
			n++
		}
	}
	return n
}

// --- snapshots ---

func (b *liveBackend) listSnapshots(moRef string) []vp.Snapshot {
	c, vm, ok := b.vmObject(moRef)
	if !ok {
		return nil
	}
	_ = c
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var moVM mo.VirtualMachine
	pc := property.DefaultCollector(b.clientRef())
	if pc == nil {
		return nil
	}
	if err := pc.RetrieveOne(ctx, vm.Reference(), []string{"snapshot"}, &moVM); err != nil {
		b.fail(err)
		return nil
	}
	if moVM.Snapshot == nil {
		return nil
	}
	current := ""
	if moVM.Snapshot.CurrentSnapshot != nil {
		current = moVM.Snapshot.CurrentSnapshot.Value
	}
	var out []vp.Snapshot
	var walk func(tree []types.VirtualMachineSnapshotTree, parent string)
	walk = func(tree []types.VirtualMachineSnapshotTree, parent string) {
		for i := range tree {
			node := &tree[i]
			out = append(out, vp.Snapshot{
				ID:          node.Snapshot.Value,
				VMID:        moRef,
				Name:        node.Name,
				Description: node.Description,
				ParentID:    parent,
				HasMemory:   node.State == types.VirtualMachinePowerStatePoweredOn,
				IsCurrent:   node.Snapshot.Value == current,
				CreatedAt:   node.CreateTime,
			})
			walk(node.ChildSnapshotList, node.Snapshot.Value)
		}
	}
	walk(moVM.Snapshot.RootSnapshotList, "")
	return out
}

func (b *liveBackend) createSnapshot(moRef string, snap vp.Snapshot) {
	_, vm, ok := b.vmObject(moRef)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// CreateSnapshot(name, description, memory, quiesce).
	t, err := vm.CreateSnapshot(ctx, snap.Name, snap.Description, snap.HasMemory, false)
	if err != nil {
		b.fail(err)
		return
	}
	if _, err := t.WaitForResult(ctx, nil); err != nil {
		b.fail(err)
	}
}

func (b *liveBackend) setCurrentSnapshot(moRef, snapID string) bool {
	_, vm, ok := b.vmObject(moRef)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// Resolve the snapshot moRef -> a SnapshotTree node, then RevertToSnapshot.
	var moVM mo.VirtualMachine
	pc := property.DefaultCollector(b.clientRef())
	if pc == nil {
		return false
	}
	if err := pc.RetrieveOne(ctx, vm.Reference(), []string{"snapshot"}, &moVM); err != nil {
		b.fail(err)
		return false
	}
	if moVM.Snapshot == nil || !snapshotExists(moVM.Snapshot.RootSnapshotList, snapID) {
		return false
	}
	// RevertToSnapshot_Task is invoked on the snapshot managed object itself.
	snapRef := types.ManagedObjectReference{Type: "VirtualMachineSnapshot", Value: snapID}
	res, err := methods.RevertToSnapshot_Task(ctx, b.clientRef(), &types.RevertToSnapshot_Task{
		This: snapRef,
	})
	if err != nil {
		b.fail(err)
		return false
	}
	t := object.NewTask(b.clientRef(), res.Returnval)
	if _, err := t.WaitForResult(ctx, nil); err != nil {
		b.fail(err)
		return false
	}
	return true
}

func snapshotExists(tree []types.VirtualMachineSnapshotTree, id string) bool {
	for i := range tree {
		if tree[i].Snapshot.Value == id {
			return true
		}
		if snapshotExists(tree[i].ChildSnapshotList, id) {
			return true
		}
	}
	return false
}

// --- native object resolution ---

// clientRef returns the underlying *vim25.Client (the soap.Client transport govmomi
// objects bind to).
func (b *liveBackend) clientRef() *vim25.Client {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.client == nil {
		return nil
	}
	return b.client.Client
}

// vmObject resolves a cached native VirtualMachine object by moRef, refreshing the
// cache via listVMs if necessary.
func (b *liveBackend) vmObject(moRef string) (*vim25.Client, *object.VirtualMachine, bool) {
	b.mu.RLock()
	c := b.client
	ref, ok := b.vmRefs[moRef]
	b.mu.RUnlock()
	if c == nil {
		return nil, nil, false
	}
	if !ok {
		b.listVMs() // refresh
		b.mu.RLock()
		ref, ok = b.vmRefs[moRef]
		b.mu.RUnlock()
		if !ok {
			return nil, nil, false
		}
	}
	return c.Client, object.NewVirtualMachine(c.Client, ref), true
}

// --- optional seams consumed by the Provider (migration / reset / power) ---

// powerBackend is the OPTIONAL seam a vsphereBackend may satisfy to perform a REAL
// power transition AND report what the hypervisor answered. It exists for exactly the
// same reason as migrateBackend / resetBackend: the core vsphereBackend.setPower
// returns nothing, so a PowerOnVM_Task / PowerOffVM_Task / SuspendVM_Task that vCenter
// REFUSED (InvalidPowerState, insufficient resources, no permission) used to be parked
// in liveBackend.lastErr — a field read NOWHERE in this repository — while PowerOp
// still handed the caller a TaskSucceeded (audit 2026-08-08, "racine commune" of
// findings 14/15/16 applied to esxi.go:42-68). The live govmomi backend implements it;
// the simBackend does NOT, so Provider.PowerOp only touches the in-memory model for the
// sim and takes this transport for anything live.
type powerBackend interface {
	// powerVM drives vmID to the target power state and returns the hypervisor's
	// answer mapped to a contract sentinel — never a fabricated success.
	powerVM(ctx context.Context, vmID string, s powerState) error
}

// migrateBackend is the OPTIONAL seam a vsphereBackend may satisfy to perform a
// REAL migration (vMotion / cold relocate). The live govmomi backend implements
// it; the simBackend does NOT, so Provider.MigrateVM re-places the VM inside the
// in-memory model for the sim and takes this transport for anything live. It is
// declared with an error return precisely because the core vsphereBackend seam has
// none: a migration that fails must be able to say so.
type migrateBackend interface {
	// migrateVM relocates vmID onto targetHost (a HostSystem moRef), honouring
	// opts.TargetStorage (a Datastore moRef) when set. A transport or vim fault
	// surfaces as a mapped contract sentinel — never a fabricated success.
	migrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) error
}

// resetBackend is the OPTIONAL seam a vsphereBackend may satisfy to perform a REAL
// hard power-cycle (ResetVM_Task). The live govmomi backend implements it; the
// simBackend does NOT, so Provider.PowerOp(PowerReset) only touches the in-memory
// model for the sim and takes this transport for anything live.
type resetBackend interface {
	// resetVM hard power-cycles vmID. The caller has already verified the VM is
	// powered on (vSphere faults with InvalidPowerState otherwise).
	resetVM(ctx context.Context, vmID string) error
}

// deleteBackend is the OPTIONAL seam a vsphereBackend may satisfy to delete a VM while
// HONOURING vp.DeleteOptions.DeleteDisks and reporting the fault. It exists because the
// core vsphereBackend.destroyVM can express neither: it takes no option and returns no
// error, so it could only ever perform ONE of the two deletions vSphere offers — and the
// one it performs (Destroy_Task) is the destructive one, which made an unticked "also
// delete the disks" box silently erase the disks anyway (audit finding §7).
//
// The live govmomi backend implements it; the simBackend does NOT, so Provider.DeleteVM
// keeps deleting the in-memory record for the sim and takes this transport for anything
// live.
type deleteBackend interface {
	// deleteVM removes vmID. deleteDisks selects which vSphere operation is issued —
	// Destroy_Task (VM + all its files) or UnregisterVM (VM removed from inventory,
	// files left on the datastore). A vim fault surfaces as a mapped contract sentinel;
	// nothing is ever deleted that the caller did not ask to delete.
	deleteVM(ctx context.Context, vmID string, deleteDisks bool) error
}

// migrateVM performs a REAL vMotion / relocate onto the target host (official
// object.VirtualMachine.Relocate -> RelocateVM_Task). It satisfies the
// migrateBackend seam consumed by Provider.MigrateVM. vMotion can take a long time,
// so the task wait is capped at 30 minutes (same bound as failoverVM), rooted in the
// caller's ctx so an API cancellation still aborts it.
//
// opts.Live is intentionally NOT translated into a parameter: RelocateVM_Task has no
// live/cold switch — vSphere derives it from the VM's power state (powered-on =>
// live vMotion, powered-off => cold relocate). Claiming to honour the flag would be
// a fiction; the caller gets whatever the host can actually do.
func (b *liveBackend) migrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) error {
	_, vm, ok := b.vmObject(vmID)
	if !ok {
		return vp.ErrNotFound
	}
	hostRef := types.ManagedObjectReference{Type: "HostSystem", Value: targetHost}
	spec := types.VirtualMachineRelocateSpec{Host: &hostRef}
	if ds := strings.TrimSpace(opts.TargetStorage); ds != "" {
		// A target datastore makes this a combined compute+storage vMotion: the VM
		// home and its disks move too. TargetStorage carries the Datastore moRef that
		// ListStorage reports as StoragePool.ID.
		dsRef := types.ManagedObjectReference{Type: "Datastore", Value: ds}
		spec.Datastore = &dsRef
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	t, err := vm.Relocate(ctx, spec, types.VirtualMachineMovePriorityDefaultPriority)
	if err != nil {
		return mapVimErr(err)
	}
	if _, err := t.WaitForResult(ctx, nil); err != nil {
		return mapVimErr(err)
	}
	return nil
}

// resetVM performs a REAL hard power-cycle via object.VirtualMachine.Reset
// (ResetVM_Task). It satisfies the resetBackend seam consumed by Provider.PowerOp.
// A vim fault (typically InvalidPowerState on a VM that is not powered on) surfaces
// as a mapped contract sentinel — never a fabricated success.
func (b *liveBackend) resetVM(ctx context.Context, vmID string) error {
	_, vm, ok := b.vmObject(vmID)
	if !ok {
		return vp.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	t, err := vm.Reset(ctx)
	if err != nil {
		return mapVimErr(err)
	}
	if _, err := t.WaitForResult(ctx, nil); err != nil {
		return mapVimErr(err)
	}
	return nil
}

// --- OVF/VMDK export via HttpNfcLease ---

// exportLeaseReader streams the disk(s) of an exported VM through the device URLs
// handed out by an HttpNfcLease, then completes the lease on Close. It is the REAL
// export transport: bytes come straight off the ESXi/vCenter host's NFC export
// endpoint (the same mechanism ovftool / `govc export.ovf` use). It NEVER fabricates
// content — a transport or lease failure surfaces as a read/close error.
type exportLeaseReader struct {
	ctx    context.Context
	client *vim25.Client
	lease  *nfc.Lease
	items  []nfc.FileItem

	cur     io.ReadCloser // body of the disk currently being streamed
	idx     int           // index into items of the disk currently being streamed
	keeper  *leaseKeeper  // periodically reports progress so the lease does not expire
	doneErr error         // sticky terminal error
	done    bool
}

func (r *exportLeaseReader) Read(p []byte) (int, error) {
	if r.done {
		if r.doneErr != nil {
			return 0, r.doneErr
		}
		return 0, io.EOF
	}
	for {
		if r.cur == nil {
			if r.idx >= len(r.items) {
				// All device files streamed: complete the lease so the host releases it.
				r.finish(nil)
				return 0, io.EOF
			}
			item := r.items[r.idx]
			// GET the device URL: the host streams the disk as a stream-optimized
			// VMDK. This is the same NFC export endpoint ovftool/govc download from.
			body, _, err := r.client.Download(r.ctx, item.URL, &soap.Download{Method: "GET"})
			if err != nil {
				r.finish(err)
				return 0, r.doneErr
			}
			r.cur = body
		}
		n, err := r.cur.Read(p)
		if n > 0 {
			return n, nil
		}
		if err == io.EOF {
			_ = r.cur.Close()
			r.cur = nil
			r.idx++
			continue // move to the next disk (or EOF/complete)
		}
		if err != nil {
			r.finish(err)
			return 0, r.doneErr
		}
		// n==0, err==nil: loop and read again.
	}
}

// finish completes (or, on error, aborts) the lease exactly once and stops the keeper.
func (r *exportLeaseReader) finish(streamErr error) {
	if r.done {
		return
	}
	r.done = true
	if r.cur != nil {
		_ = r.cur.Close()
		r.cur = nil
	}
	if r.keeper != nil {
		r.keeper.stop()
	}
	if streamErr != nil {
		_ = r.lease.Abort(r.ctx, nil)
		r.doneErr = fmt.Errorf("esxi: export stream failed: %w", streamErr)
		return
	}
	if err := r.lease.Complete(r.ctx); err != nil {
		r.doneErr = fmt.Errorf("esxi: export lease complete: %w", err)
	}
}

func (r *exportLeaseReader) Close() error {
	r.finish(nil)
	if r.doneErr != nil && r.doneErr != io.EOF {
		return r.doneErr
	}
	return nil
}

// leaseKeeper drives HttpNfcLeaseProgress in the background so an in-flight export
// lease is not reclaimed by the host while a slow consumer drains the stream.
type leaseKeeper struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func startLeaseKeeper(lease *nfc.Lease) *leaseKeeper {
	ctx, cancel := context.WithCancel(context.Background())
	k := &leaseKeeper{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(k.done)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = lease.Progress(ctx, 50)
			}
		}
	}()
	return k
}

func (k *leaseKeeper) stop() {
	if k == nil {
		return
	}
	k.cancel()
	<-k.done
}

// exportLease obtains the HttpNfcLease that backs the export. The PRIMARY, production
// path is VirtualMachine.ExportVm (full-VM OVF/VMDK export) — exactly what a real
// ESXi/vCenter host implements. Some servers (notably govmomi's vcsim simulator, used
// in CI) do not implement ExportVm on a VirtualMachine but DO implement the identical
// HttpNfcLease export on a snapshot (ExportSnapshot); when ExportVm is rejected with
// "does not implement", we transparently fall back to exporting the VM's current
// snapshot (creating an ephemeral one if none exists). Both yield the SAME lease ->
// device-URL download mechanism, so the streaming code is exercised identically.
func (b *liveBackend) exportLease(ctx context.Context, vm *object.VirtualMachine) (*nfc.Lease, error) {
	lease, err := vm.Export(ctx)
	if err == nil {
		return lease, nil
	}
	if !strings.Contains(strings.ToLower(err.Error()), "does not implement") {
		return nil, err
	}
	// Fallback (e.g. vcsim): export via the current snapshot's HttpNfcLease.
	snapRef, cleanup, serr := b.currentOrEphemeralSnapshot(ctx, vm)
	if serr != nil {
		return nil, err // surface the original ExportVm error
	}
	lease, lerr := vm.ExportSnapshot(ctx, snapRef)
	if lerr != nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, lerr
	}
	return lease, nil
}

// currentOrEphemeralSnapshot returns the VM's current snapshot moRef, creating a
// throwaway one if the VM has none. cleanup is currently a no-op placeholder (the
// ephemeral snapshot is left in place for the export; a real host uses ExportVm and
// never reaches here).
func (b *liveBackend) currentOrEphemeralSnapshot(ctx context.Context, vm *object.VirtualMachine) (*types.ManagedObjectReference, func(), error) {
	var moVM mo.VirtualMachine
	pc := property.DefaultCollector(b.clientRef())
	if pc == nil {
		return nil, nil, fmt.Errorf("esxi: no client")
	}
	if err := pc.RetrieveOne(ctx, vm.Reference(), []string{"snapshot"}, &moVM); err != nil {
		return nil, nil, err
	}
	if moVM.Snapshot != nil && moVM.Snapshot.CurrentSnapshot != nil {
		ref := *moVM.Snapshot.CurrentSnapshot
		return &ref, nil, nil
	}
	t, err := vm.CreateSnapshot(ctx, "unihv-export", "ephemeral export snapshot", false, false)
	if err != nil {
		return nil, nil, err
	}
	res, err := t.WaitForResult(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	ref, ok := res.Result.(types.ManagedObjectReference)
	if !ok {
		return nil, nil, fmt.Errorf("esxi: CreateSnapshot returned no snapshot ref")
	}
	return &ref, nil, nil
}

// export performs a REAL OVF/VMDK export of the VM via HttpNfcLease
// (VirtualMachine.ExportVm -> HttpNfcLease -> device URL download). It returns a
// streaming io.ReadCloser over the VM's disk file(s) plus the lease-reported total
// size and disk count. On any failure (host refuses the lease, VM in a state that
// forbids export, transport error) it returns a clear error and NEVER a placeholder.
func (b *liveBackend) export(moRef string) (io.ReadCloser, int64, int, error) {
	client, vm, ok := b.vmObject(moRef)
	if !ok {
		return nil, 0, 0, vp.ErrNotFound
	}
	// Long-lived context: the export stream may take a while to drain. It lives for
	// the lifetime of the returned reader (closed when the reader is closed).
	ctx := context.Background()
	lease, err := b.exportLease(ctx, vm)
	if err != nil {
		b.fail(err)
		return nil, 0, 0, fmt.Errorf("esxi: start export lease: %w", mapVimErr(err))
	}
	// Wait for the lease to become ready and resolve the device URLs (export => nil
	// import items).
	info, err := lease.Wait(ctx, nil)
	if err != nil {
		_ = lease.Abort(ctx, nil)
		return nil, 0, 0, fmt.Errorf("esxi: export lease not ready: %w", mapVimErr(err))
	}
	if len(info.Items) == 0 {
		_ = lease.Abort(ctx, nil)
		return nil, 0, 0, fmt.Errorf("esxi: export lease returned no device files for %s", moRef)
	}
	var size int64
	for _, it := range info.Items {
		size += it.Size
	}
	if size == 0 {
		size = info.TotalDiskCapacityInKB * 1024
	}
	r := &exportLeaseReader{
		ctx:    ctx,
		client: client,
		lease:  lease,
		items:  info.Items,
		keeper: startLeaseKeeper(lease),
	}
	return r, size, len(info.Items), nil
}

// --- vim fault -> contract sentinel mapping ---

// mapVimErr maps a vim25/SOAP fault to a contract sentinel.
func mapVimErr(err error) error {
	if err == nil {
		return nil
	}
	if soap.IsVimFault(err) {
		switch soap.ToVimFault(err).(type) {
		case *types.ManagedObjectNotFound, *types.NotFound:
			return vp.ErrNotFound
		case *types.InvalidPowerState, *types.InvalidState, *types.ConcurrentAccess,
			*types.ResourceInUse, *types.FileLocked:
			return vp.ErrConflict
		case *types.InvalidArgument, *types.InvalidVmConfig, *types.InvalidDeviceSpec,
			*types.NotSupported:
			return vp.ErrInvalidSpec
		}
	}
	var te task.Error
	if errors.As(err, &te) && te.Fault() != nil {
		switch te.Fault().(type) {
		case *types.ManagedObjectNotFound, *types.NotFound:
			return vp.ErrNotFound
		case *types.InvalidPowerState, *types.InvalidState, *types.ConcurrentAccess,
			*types.ResourceInUse, *types.FileLocked:
			return vp.ErrConflict
		case *types.InvalidArgument, *types.InvalidVmConfig, *types.InvalidDeviceSpec,
			*types.NotSupported:
			return vp.ErrInvalidSpec
		}
	}
	if strings.Contains(strings.ToLower(err.Error()), "not found") {
		return vp.ErrNotFound
	}
	return err
}

// compile-time assertions: the live backend satisfies the core seam plus the
// migration / reset / power seams the Provider consults before it will touch its
// model.
var (
	_ vsphereBackend = (*liveBackend)(nil)
	_ migrateBackend = (*liveBackend)(nil)
	_ resetBackend   = (*liveBackend)(nil)
	_ powerBackend   = (*liveBackend)(nil)
	_ deleteBackend  = (*liveBackend)(nil)
)
