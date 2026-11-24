// live_ops_test.go proves every LIVE vSphere operation of the Provider against
// govmomi's official in-process simulator (vcsim).
//
// Method: each operation is driven through the public Provider API (the same calls
// the HTTP layer makes) on the REAL govmomi backend, and its effect is then read
// back from vcsim through a SECOND, independent govmomi session (vcEnv.vc) with the
// property collector — never through the Provider under test. "No error" is not
// accepted as proof. Every test also carries negative cases showing that a vSphere
// fault surfaces as an error (and the right contract sentinel) instead of a
// succeeded task.
package esxi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/event"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/performance"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// --- harness ---

// vcEnv is one vcsim instance + the live Provider under test + an independent
// verification session.
type vcEnv struct {
	t      *testing.T
	p      *Provider
	lb     *liveBackend
	model  *simulator.Model
	server *simulator.Server
	vc     *govmomi.Client // independent session: ONLY used to read vcsim state back

	serverClosed bool
}

// newVCEnv starts vcsim with the VPX (vCenter) model: 1 datacenter, 1 standalone
// host (DC0_H0), 1 cluster DC0_C0 of 3 hosts, 4 powered-on VMs, 2 datastores
// (LocalDS_0/1), the "VM Network" port group and the DC0_DVPG0 distributed port group.
func newVCEnv(t *testing.T) *vcEnv {
	t.Helper()
	model := simulator.VPX()
	model.Datastore = 2
	if err := model.Create(); err != nil {
		t.Fatalf("vcsim model.Create: %v", err)
	}
	server := model.Service.NewServer()
	ctx := context.Background()

	be, err := newLiveBackend(ctx, server.URL.String(), "", "", true)
	if err != nil {
		server.Close()
		model.Remove()
		t.Fatalf("newLiveBackend against vcsim: %v", err)
	}
	be.guestShutdownTimeout = 20 * time.Second
	vc, err := govmomi.NewClient(ctx, server.URL, true)
	if err != nil {
		_ = be.close()
		server.Close()
		model.Remove()
		t.Fatalf("verification client: %v", err)
	}
	e := &vcEnv{
		t:      t,
		p:      New("esxi-vcsim", WithCaps(LiveCaps), WithBackend(be)),
		lb:     be,
		model:  model,
		server: server,
		vc:     vc,
	}
	t.Cleanup(func() {
		_ = e.p.Close()
		e.closeServer()
		model.Remove()
	})
	return e
}

func (e *vcEnv) closeServer() {
	if !e.serverClosed {
		e.serverClosed = true
		e.server.Close()
	}
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// refByName resolves a managed object of the given kind by name, from vcsim.
func (e *vcEnv) refByName(kind, name string) types.ManagedObjectReference {
	e.t.Helper()
	ref, ok := e.lookup(kind, name)
	if !ok {
		e.t.Fatalf("vcsim has no %s named %q", kind, name)
	}
	return ref
}

func (e *vcEnv) lookup(kind, name string) (types.ManagedObjectReference, bool) {
	e.t.Helper()
	ctx := context.Background()
	v, err := view.NewManager(e.vc.Client).CreateContainerView(ctx, e.vc.ServiceContent.RootFolder, []string{kind}, true)
	if err != nil {
		e.t.Fatalf("vcsim view: %v", err)
	}
	defer func() { _ = v.Destroy(ctx) }()
	var cv mo.ContainerView
	if err := property.DefaultCollector(e.vc.Client).RetrieveOne(ctx, v.Reference(), []string{"view"}, &cv); err != nil {
		e.t.Fatalf("vcsim view listing %s: %v", kind, err)
	}
	for _, ref := range cv.View {
		if ref.Type != kind {
			continue // a view of a base type also lists its subtypes
		}
		got := ""
		var err error
		if kind == "Network" || kind == "DistributedVirtualPortgroup" {
			var n mo.Network // "name" is declared on Network, not on ManagedEntity
			err = property.DefaultCollector(e.vc.Client).RetrieveOne(ctx, ref, []string{"name"}, &n)
			got = n.Name
		} else {
			var ent mo.ManagedEntity
			err = property.DefaultCollector(e.vc.Client).RetrieveOne(ctx, ref, []string{"name"}, &ent)
			got = ent.Name
		}
		if err != nil {
			e.t.Fatalf("vcsim read %s: %v", ref.Value, err)
		}
		if got == name {
			return ref, true
		}
	}
	return types.ManagedObjectReference{}, false
}

// vm reads a VirtualMachine (all properties) straight from vcsim.
func (e *vcEnv) vm(id string) mo.VirtualMachine {
	e.t.Helper()
	var out mo.VirtualMachine
	if err := property.DefaultCollector(e.vc.Client).RetrieveOne(context.Background(), vmRef(id), nil, &out); err != nil {
		e.t.Fatalf("vcsim read VM %s: %v", id, err)
	}
	return out
}

// vmExists reports whether vcsim still has a VM with this moRef.
func (e *vcEnv) vmExists(id string) bool {
	var out mo.VirtualMachine
	err := property.DefaultCollector(e.vc.Client).RetrieveOne(context.Background(), vmRef(id), []string{"name"}, &out)
	return err == nil && out.Self.Value == id
}

func (e *vcEnv) host(id string) mo.HostSystem {
	e.t.Helper()
	var out mo.HostSystem
	if err := property.DefaultCollector(e.vc.Client).RetrieveOne(context.Background(), hostRef(id), []string{"name", "runtime", "vm", "parent"}, &out); err != nil {
		e.t.Fatalf("vcsim read host %s: %v", id, err)
	}
	return out
}

func (e *vcEnv) power(id string) types.VirtualMachinePowerState {
	e.t.Helper()
	return e.vm(id).Runtime.PowerState
}

func simDisks(vm mo.VirtualMachine) []*types.VirtualDisk {
	var out []*types.VirtualDisk
	for _, d := range vm.Config.Hardware.Device {
		if disk, ok := d.(*types.VirtualDisk); ok {
			out = append(out, disk)
		}
	}
	return out
}

func simNICs(vm mo.VirtualMachine) []types.BaseVirtualEthernetCard {
	var out []types.BaseVirtualEthernetCard
	for _, d := range vm.Config.Hardware.Device {
		if nic, ok := d.(types.BaseVirtualEthernetCard); ok {
			out = append(out, nic)
		}
	}
	return out
}

func diskFile(d *types.VirtualDisk) string {
	return d.Backing.(types.BaseVirtualDeviceFileBackingInfo).GetVirtualDeviceFileBackingInfo().FileName
}

func diskDatastore(d *types.VirtualDisk) string {
	ds := d.Backing.(types.BaseVirtualDeviceFileBackingInfo).GetVirtualDeviceFileBackingInfo().Datastore
	if ds == nil {
		return ""
	}
	return ds.Value
}

// fileExists reports whether a datastore path ("[ds] dir/file") exists in vcsim's
// backing store. vcsim datastores are local directories (summary.url), so the file
// is checked on disk — fully independent of the code under test.
func (e *vcEnv) fileExists(dsPath string) bool {
	e.t.Helper()
	var p object.DatastorePath
	if !p.FromString(dsPath) {
		e.t.Fatalf("bad datastore path %q", dsPath)
	}
	var ds mo.Datastore
	if err := property.DefaultCollector(e.vc.Client).RetrieveOne(context.Background(),
		e.refByName("Datastore", p.Datastore), []string{"summary"}, &ds); err != nil {
		e.t.Fatalf("vcsim datastore %s: %v", p.Datastore, err)
	}
	if ds.Summary.Url == "" {
		e.t.Fatalf("vcsim datastore %s has no local directory", p.Datastore)
	}
	_, err := os.Stat(filepath.Join(ds.Summary.Url, filepath.FromSlash(p.Path)))
	if err == nil {
		return true
	}
	if os.IsNotExist(err) {
		return false
	}
	e.t.Fatalf("stat %s: %v", dsPath, err)
	return false
}

// eventTypes returns how many events of each type vcsim recorded for an entity.
func (e *vcEnv) eventTypes(ref types.ManagedObjectReference) map[string]int {
	e.t.Helper()
	evs, err := event.NewManager(e.vc.Client).QueryEvents(context.Background(), types.EventFilterSpec{
		Entity: &types.EventFilterSpecByEntity{Entity: ref, Recursion: types.EventFilterSpecRecursionOptionSelf},
	})
	if err != nil {
		e.t.Fatalf("vcsim QueryEvents: %v", err)
	}
	out := map[string]int{}
	for _, ev := range evs {
		out[reflect.TypeOf(ev).Elem().Name()]++
	}
	return out
}

// setToolsRunning flips guest.toolsRunningStatus of a VM inside vcsim.
func (e *vcEnv) setToolsRunning(id string) {
	e.t.Helper()
	obj := e.model.Map().Get(vmRef(id))
	if obj == nil {
		e.t.Fatalf("vcsim registry has no VM %s", id)
	}
	e.model.Map().Update(e.model.Service.Context, obj, []types.PropertyChange{
		{Name: "guest.toolsRunningStatus", Val: string(types.VirtualMachineToolsRunningStatusGuestToolsRunning)},
	})
}

// seeded returns the moRef of a model-seeded object.
func (e *vcEnv) seededVM(name string) string { return e.refByName("VirtualMachine", name).Value }
func (e *vcEnv) seededHost(name string) string {
	return e.refByName("HostSystem", name).Value
}

// ok fails the test unless the operation returned a succeeded task.
func ok(t *testing.T, what string, task *vp.Task, err error) *vp.Task {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if task == nil || task.State != vp.TaskSucceeded {
		t.Fatalf("%s: task not succeeded: %+v", what, task)
	}
	return task
}

// must returns a checker for a (task, err) pair: must(t, "op")(p.Op(...)).
func must(t *testing.T, what string) func(*vp.Task, error) *vp.Task {
	t.Helper()
	return func(task *vp.Task, err error) *vp.Task {
		t.Helper()
		return ok(t, what, task, err)
	}
}

// wantErr fails the test unless err is (wraps) the wanted sentinel AND no task was
// returned.
func wantErr(t *testing.T, what string, task *vp.Task, err, want error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error %v, got SUCCESS (task=%+v)", what, want, task)
	}
	if !errors.Is(err, want) {
		t.Fatalf("%s: error = %v, want %v", what, err, want)
	}
	if task != nil {
		t.Fatalf("%s: a task was returned alongside the error: %+v", what, task)
	}
}

// createStopped creates a small powered-off VM with one 1 GB disk and one NIC and
// returns its real moRef.
func (e *vcEnv) createStopped(name string) string {
	e.t.Helper()
	task, err := e.p.CreateVM(ctxT(e.t), vp.VMSpec{
		Name: name, VCPUs: 1, MemoryMB: 512,
		HostID: e.seededHost("DC0_H0"),
		Disks:  []vp.DiskSpec{{CapacityGB: 1}},
		NICs:   []vp.NICSpec{{NetworkID: "VM Network"}},
	})
	ok(e.t, "CreateVM("+name+")", task, err)
	return task.EntityID
}

// --- tests ---

func TestLiveCaps(t *testing.T) {
	want := FullCaps | vp.CapHotPlug | vp.CapDiskResize | vp.CapMaintenance | vp.CapTemplates | vp.CapResourceControl
	if LiveCaps != want {
		t.Fatalf("LiveCaps = %b, want %b", LiveCaps, want)
	}
	for name, bit := range map[string]vp.CapabilityMatrix{
		"metrics": vp.CapMetrics, "clone": vp.CapClone, "migrate": vp.CapMigrate, "events": vp.CapEvents,
	} {
		if !LiveCaps.Has(bit) {
			t.Errorf("LiveCaps must advertise %s (implemented and tested against vcsim)", name)
		}
	}
	for name, bit := range map[string]vp.CapabilityMatrix{
		"console": vp.CapConsole, "network_write": vp.CapNetworkWrite, "storage_write": vp.CapStorageWrite,
		"guest_agent": vp.CapGuestAgent, "disk_qos": vp.CapDiskQoS, "storage_migrate": vp.CapStorageMigrate,
		"disk_import": vp.CapDiskImport,
	} {
		if LiveCaps.Has(bit) {
			t.Errorf("LiveCaps must NOT advertise %s (not implemented for vSphere)", name)
		}
	}
}

// TestLive_Inventory compares every inventory read with vcsim's own state.
func TestLive_Inventory(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)

	vms, err := e.p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	if len(vms) != 4 {
		t.Fatalf("ListVMs returned %d VMs, vcsim VPX model has 4", len(vms))
	}
	for _, v := range vms {
		sim := e.vm(v.ID)
		if v.Name != sim.Name {
			t.Errorf("VM %s name=%q, vcsim says %q", v.ID, v.Name, sim.Name)
		}
		if v.StateRaw != string(sim.Runtime.PowerState) || v.State != vp.StateRunning {
			t.Errorf("VM %s state=%s/%s, vcsim says %s", v.ID, v.State, v.StateRaw, sim.Runtime.PowerState)
		}
		if v.HostID != sim.Runtime.Host.Value {
			t.Errorf("VM %s host=%q, vcsim says %q", v.ID, v.HostID, sim.Runtime.Host.Value)
		}
		if v.VCPUs != int(sim.Config.Hardware.NumCPU) || v.MemoryMB != int64(sim.Config.Hardware.MemoryMB) {
			t.Errorf("VM %s hw=%d/%d, vcsim says %d/%d", v.ID, v.VCPUs, v.MemoryMB,
				sim.Config.Hardware.NumCPU, sim.Config.Hardware.MemoryMB)
		}
		sd, sn := simDisks(sim), simNICs(sim)
		if len(v.Disks) != len(sd) || len(v.NICs) != len(sn) || len(sd) == 0 || len(sn) == 0 {
			t.Fatalf("VM %s disks/nics=%d/%d, vcsim says %d/%d", v.ID, len(v.Disks), len(v.NICs), len(sd), len(sn))
		}
		if v.Disks[0].Path != diskFile(sd[0]) || v.Disks[0].StorageID != diskDatastore(sd[0]) {
			t.Errorf("VM %s disk=%+v, vcsim says %s on %s", v.ID, v.Disks[0], diskFile(sd[0]), diskDatastore(sd[0]))
		}
		if v.NICs[0].MAC != sn[0].GetVirtualEthernetCard().MacAddress {
			t.Errorf("VM %s nic mac=%q, vcsim says %q", v.ID, v.NICs[0].MAC, sn[0].GetVirtualEthernetCard().MacAddress)
		}
		// Cluster membership follows the host's parent in vcsim.
		wantCluster := ""
		if p := e.host(v.HostID).Parent; p != nil && p.Type == "ClusterComputeResource" {
			wantCluster = p.Value
		}
		if v.ClusterID != wantCluster {
			t.Errorf("VM %s cluster=%q, vcsim says %q", v.ID, v.ClusterID, wantCluster)
		}
	}

	// Filters apply to real data.
	h0 := e.seededHost("DC0_H0")
	onH0, err := e.p.ListVMs(ctx, vp.ListOptions{HostID: h0})
	if err != nil || len(onH0) != len(e.host(h0).Vm) {
		t.Fatalf("ListVMs(host=%s) = %d (err %v), vcsim host.vm has %d", h0, len(onH0), err, len(e.host(h0).Vm))
	}

	hosts, err := e.p.ListHosts(ctx)
	if err != nil {
		t.Fatalf("ListHosts: %v", err)
	}
	if len(hosts) != 4 {
		t.Fatalf("ListHosts returned %d hosts, vcsim has 4", len(hosts))
	}
	for _, h := range hosts {
		sim := e.host(h.ID)
		if h.Name != sim.Name || h.VMCount != len(sim.Vm) || h.State != vp.NodeUp {
			t.Errorf("host %s = %q/%d VMs/%s, vcsim says %q/%d VMs", h.ID, h.Name, h.VMCount, h.State, sim.Name, len(sim.Vm))
		}
		if h.CPUCores <= 0 || h.MemoryMB <= 0 {
			t.Errorf("host %s has no hardware figures: %+v", h.ID, h)
		}
	}

	clusters, err := e.p.ListClusters(ctx)
	if err != nil || len(clusters) != 1 {
		t.Fatalf("ListClusters = %d (err %v), vcsim has 1", len(clusters), err)
	}
	clusterRef := e.refByName("ClusterComputeResource", "DC0_C0")
	if clusters[0].ID != clusterRef.Value || len(clusters[0].HostIDs) != 3 {
		t.Errorf("cluster = %+v, vcsim says %s with 3 hosts", clusters[0], clusterRef.Value)
	}

	pools, err := e.p.ListStorage(ctx)
	if err != nil || len(pools) != 2 {
		t.Fatalf("ListStorage = %d (err %v), vcsim has 2 datastores", len(pools), err)
	}
	for _, sp := range pools {
		if sp.ID != e.refByName("Datastore", sp.Name).Value || sp.CapacityGB <= 0 || !sp.Accessible {
			t.Errorf("datastore %+v does not match vcsim", sp)
		}
	}

	nets, err := e.p.ListNetworks(ctx)
	if err != nil {
		t.Fatalf("ListNetworks: %v", err)
	}
	kinds := map[string]string{}
	for _, n := range nets {
		kinds[n.Name] = n.Type
	}
	if kinds["VM Network"] != "portgroup" || kinds["DC0_DVPG0"] != "dvportgroup" {
		t.Errorf("networks = %v, want VM Network=portgroup and DC0_DVPG0=dvportgroup", kinds)
	}

	// Topology: nodes are the cluster's hosts, placement is vcsim's runtime.host.
	top, err := e.p.GetClusterTopology(ctx, clusterRef.Value)
	if err != nil {
		t.Fatalf("GetClusterTopology: %v", err)
	}
	if len(top.Nodes) != 3 || len(top.Placement) != 2 {
		t.Fatalf("topology = %d nodes / %d placements, want 3 / 2", len(top.Nodes), len(top.Placement))
	}
	for vmID, hostID := range top.Placement {
		if got := e.vm(vmID).Runtime.Host.Value; got != hostID {
			t.Errorf("placement %s -> %s, vcsim says %s", vmID, hostID, got)
		}
	}
	if _, err := e.p.GetClusterTopology(ctx, "domain-c-missing"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetClusterTopology(missing) = %v, want ErrNotFound", err)
	}
	ns, err := e.p.NodeState(ctx, h0)
	if err != nil || ns.State != vp.NodeUp || ns.VMCount != len(e.host(h0).Vm) {
		t.Errorf("NodeState(%s) = %+v (err %v)", h0, ns, err)
	}
	if _, err := e.p.NodeState(ctx, "host-missing"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("NodeState(missing) = %v, want ErrNotFound", err)
	}
	if _, err := e.p.GetVM(ctx, "vm-missing"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM(missing) = %v, want ErrNotFound", err)
	}
}

// TestLive_InventoryFailureIsAnError: when vSphere cannot be reached the inventory
// calls return an ERROR — never an empty (and therefore "everything is gone") list.
func TestLive_InventoryFailureIsAnError(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	if hs, _ := e.p.HealthCheck(ctx); !hs.Healthy || hs.Version == "" {
		t.Fatalf("expected a healthy connection before the outage: %+v", hs)
	}

	// A cancelled caller context is honoured (propagated to the SOAP round-trip).
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if vms, err := e.p.ListVMs(cctx, vp.ListOptions{}); err == nil {
		t.Fatalf("ListVMs with a cancelled context returned %d VMs and no error", len(vms))
	}
	task, err := e.p.CreateVM(cctx, vp.VMSpec{Name: "never-created", VCPUs: 1, MemoryMB: 256})
	if err == nil {
		t.Fatalf("CreateVM with a cancelled context succeeded: %+v", task)
	}
	if _, found := e.lookup("VirtualMachine", "never-created"); found {
		t.Fatal("a VM was created although the caller's context was cancelled")
	}

	e.closeServer() // the vCenter goes away
	if vms, err := e.p.ListVMs(ctx, vp.ListOptions{}); err == nil {
		t.Fatalf("ListVMs after connection loss returned %d VMs and NO error", len(vms))
	}
	if _, err := e.p.ListHosts(ctx); err == nil {
		t.Fatal("ListHosts after connection loss returned no error")
	}
	if _, err := e.p.ListClusters(ctx); err == nil {
		t.Fatal("ListClusters after connection loss returned no error")
	}
	if _, err := e.p.ListStorage(ctx); err == nil {
		t.Fatal("ListStorage after connection loss returned no error")
	}
	if _, err := e.p.ListNetworks(ctx); err == nil {
		t.Fatal("ListNetworks after connection loss returned no error")
	}
	if _, err := e.p.GetVM(ctx, "vm-1"); err == nil || errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("GetVM after connection loss = %v, want a transport error (not 'not found')", err)
	}
	if task, err := e.p.PowerOp(ctx, "vm-1", vp.PowerStart); err == nil {
		t.Fatalf("PowerOp after connection loss succeeded: %+v", task)
	}
	hs, err := e.p.HealthCheck(ctx)
	if err != nil || hs.Healthy || hs.Message == "" {
		t.Fatalf("HealthCheck after connection loss = %+v (err %v), want unhealthy with a reason", hs, err)
	}
}

// TestLive_SessionRelogin: a session terminated on the server is re-established
// transparently (NotAuthenticated -> re-login -> replay).
func TestLive_SessionRelogin(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)

	mine, err := e.lb.client.SessionManager.UserSession(ctx)
	if err != nil || mine == nil {
		t.Fatalf("provider session: %v / %v", mine, err)
	}
	// An administrator kills the provider's session from another connection.
	if err := session.NewManager(e.vc.Client).TerminateSession(ctx, []string{mine.Key}); err != nil {
		t.Fatalf("TerminateSession: %v", err)
	}
	if s, _ := e.lb.client.SessionManager.UserSession(ctx); s != nil {
		t.Fatalf("session should be gone after TerminateSession, still have %s", s.Key)
	}

	vms, err := e.p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs after session loss: %v (expected a transparent re-login)", err)
	}
	if len(vms) != 4 {
		t.Fatalf("ListVMs after re-login returned %d VMs, want 4", len(vms))
	}
	again, err := e.lb.client.SessionManager.UserSession(ctx)
	if err != nil || again == nil {
		t.Fatalf("no session after re-login: %v / %v", again, err)
	}
	if again.Key == mine.Key {
		t.Fatalf("session key unchanged (%s): the session was not really re-established", again.Key)
	}

	// A write operation also survives a second session loss.
	if err := session.NewManager(e.vc.Client).TerminateSession(ctx, []string{again.Key}); err != nil {
		t.Fatalf("TerminateSession #2: %v", err)
	}
	id := e.seededVM("DC0_H0_VM0")
	must(t, "PowerOp(stop) after session loss")(e.p.PowerOp(ctx, id, vp.PowerStop))
	if got := e.power(id); got != types.VirtualMachinePowerStatePoweredOff {
		t.Fatalf("after stop vcsim power state = %s", got)
	}

	// HealthCheck re-logs in too.
	third, _ := e.lb.client.SessionManager.UserSession(ctx)
	if err := session.NewManager(e.vc.Client).TerminateSession(ctx, []string{third.Key}); err != nil {
		t.Fatalf("TerminateSession #3: %v", err)
	}
	if hs, err := e.p.HealthCheck(ctx); err != nil || !hs.Healthy {
		t.Fatalf("HealthCheck after session loss = %+v (err %v), want healthy after re-login", hs, err)
	}
	if s, _ := e.lb.client.SessionManager.UserSession(ctx); s == nil {
		t.Fatal("HealthCheck reported healthy without an authenticated session")
	}
}

// TestLive_CreateVM: a created VM really has the requested CPU, memory, firmware,
// SCSI controller, disks (datastore / size / provisioning) and NICs (network / model
// / MAC), and the task carries the moRef vCenter assigned.
func TestLive_CreateVM(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	host := e.seededHost("DC0_C0_H1")
	ds0 := e.refByName("Datastore", "LocalDS_0")
	ds1 := e.refByName("Datastore", "LocalDS_1")
	stdNet := e.refByName("Network", "VM Network")
	dvpg := e.refByName("DistributedVirtualPortgroup", "DC0_DVPG0")

	task, err := e.p.CreateVM(ctx, vp.VMSpec{
		Name: "created-full", HostID: host, VCPUs: 2, MemoryMB: 2048,
		GuestOS: "ubuntu64Guest", Firmware: vp.FirmwareUEFI,
		Disks: []vp.DiskSpec{
			{CapacityGB: 2, StorageID: ds1.Value},                                  // by moRef, thin (default)
			{CapacityGB: 1, StorageID: "LocalDS_0", Provisioning: "thick"},         // by name, thick
			{CapacityGB: 3, QoS: &vp.DiskQoS{TotalIOPS: 500}, Format: vp.DiskVMDK}, // VM home datastore
			{CapacityGB: 0.5, StorageID: ds1.Value, Provisioning: "thin", Discard: true},
		},
		NICs: []vp.NICSpec{
			{NetworkID: stdNet.Value, MAC: "00:50:56:aa:bb:cc"}, // standard port group, default model
			{NetworkID: dvpg.Value, Model: "e1000"},             // distributed port group
			{NetworkID: "VM Network", Model: "e1000e"},          // by name
		},
		Labels: map[string]string{"unihv.pool": "gold", "env": "test"},
	})
	ok(t, "CreateVM", task, err)

	// The task's entity is the REAL moRef: vcsim knows it under the requested name.
	byName := e.refByName("VirtualMachine", "created-full")
	if task.EntityID != byName.Value {
		t.Fatalf("task.EntityID = %q, vcsim created %q", task.EntityID, byName.Value)
	}
	sim := e.vm(task.EntityID)
	if sim.Config.Hardware.NumCPU != 2 || sim.Config.Hardware.MemoryMB != 2048 {
		t.Errorf("hardware = %d vCPU / %d MB, want 2 / 2048", sim.Config.Hardware.NumCPU, sim.Config.Hardware.MemoryMB)
	}
	if sim.Config.Firmware != "efi" || sim.Config.GuestId != "ubuntu64Guest" {
		t.Errorf("firmware/guest = %q/%q, want efi/ubuntu64Guest", sim.Config.Firmware, sim.Config.GuestId)
	}
	if sim.Runtime.Host == nil || sim.Runtime.Host.Value != host {
		t.Errorf("host = %v, want %s", sim.Runtime.Host, host)
	}
	if sim.Runtime.PowerState != types.VirtualMachinePowerStatePoweredOff {
		t.Errorf("a freshly created VM must be powered off, vcsim says %s", sim.Runtime.PowerState)
	}
	if !strings.HasPrefix(sim.Config.Files.VmPathName, "[LocalDS_1]") {
		t.Errorf("VM home = %q, want it on the first disk's datastore LocalDS_1", sim.Config.Files.VmPathName)
	}

	// SCSI controller: exactly one paravirtual controller, and every disk hangs off it.
	var scsiKey int32
	for _, d := range sim.Config.Hardware.Device {
		if c, isPV := d.(*types.ParaVirtualSCSIController); isPV {
			if scsiKey != 0 {
				t.Fatal("more than one paravirtual SCSI controller")
			}
			scsiKey = c.Key
		}
	}
	if scsiKey == 0 {
		t.Fatal("the created VM has no paravirtual SCSI controller")
	}

	disks := simDisks(sim)
	if len(disks) != 4 {
		t.Fatalf("created VM has %d disks in vcsim, want 4", len(disks))
	}
	type wantDisk struct {
		kb   int64
		ds   string
		thin bool
	}
	wants := []wantDisk{
		{2 * 1024 * 1024, ds1.Value, true},
		{1 * 1024 * 1024, ds0.Value, false},
		{3 * 1024 * 1024, ds1.Value, true}, // VM home datastore
		{512 * 1024, ds1.Value, true},
	}
	units := map[int32]bool{}
	files := map[string]bool{}
	for i, d := range disks {
		w := wants[i]
		b := d.Backing.(*types.VirtualDiskFlatVer2BackingInfo)
		if d.CapacityInKB != w.kb {
			t.Errorf("disk %d capacity = %d KB, want %d", i, d.CapacityInKB, w.kb)
		}
		if diskDatastore(d) != w.ds {
			t.Errorf("disk %d datastore = %s, want %s (file %s)", i, diskDatastore(d), w.ds, b.FileName)
		}
		if b.ThinProvisioned == nil || *b.ThinProvisioned != w.thin {
			t.Errorf("disk %d thin = %v, want %v", i, b.ThinProvisioned, w.thin)
		}
		if d.ControllerKey != scsiKey {
			t.Errorf("disk %d controller = %d, want the SCSI controller %d", i, d.ControllerKey, scsiKey)
		}
		if d.UnitNumber == nil || units[*d.UnitNumber] || *d.UnitNumber == 7 {
			t.Errorf("disk %d has a bad/duplicate unit number %v", i, d.UnitNumber)
		} else {
			units[*d.UnitNumber] = true
		}
		if !strings.HasSuffix(b.FileName, ".vmdk") || files[b.FileName] {
			t.Errorf("disk %d file %q is not a distinct vmdk", i, b.FileName)
		}
		files[b.FileName] = true
		if !e.fileExists(b.FileName) {
			t.Errorf("disk %d: %s does not exist on the datastore", i, b.FileName)
		}
	}
	if q := disks[2].StorageIOAllocation; q == nil || q.Limit == nil || *q.Limit != 500 {
		t.Errorf("disk 2 IOPS limit = %+v, want 500", q)
	}

	nics := simNICs(sim)
	if len(nics) != 3 {
		t.Fatalf("created VM has %d NICs in vcsim, want 3", len(nics))
	}
	if _, isVmxnet3 := nics[0].(*types.VirtualVmxnet3); !isVmxnet3 {
		t.Errorf("NIC 0 is %T, want the default vmxnet3", nics[0])
	}
	c0 := nics[0].GetVirtualEthernetCard()
	if c0.MacAddress != "00:50:56:aa:bb:cc" || c0.AddressType != "manual" {
		t.Errorf("NIC 0 MAC = %q (%s), want the requested manual MAC", c0.MacAddress, c0.AddressType)
	}
	if b, isStd := c0.Backing.(*types.VirtualEthernetCardNetworkBackingInfo); !isStd || b.Network == nil || *b.Network != stdNet {
		t.Errorf("NIC 0 backing = %+v, want standard network %s", c0.Backing, stdNet.Value)
	}
	if _, isE1000 := nics[1].(*types.VirtualE1000); !isE1000 {
		t.Errorf("NIC 1 is %T, want e1000", nics[1])
	}
	c1 := nics[1].GetVirtualEthernetCard()
	if b, isDV := c1.Backing.(*types.VirtualEthernetCardDistributedVirtualPortBackingInfo); !isDV || b.Port.PortgroupKey != dvpg.Value {
		t.Errorf("NIC 1 backing = %+v, want distributed port group %s", c1.Backing, dvpg.Value)
	}
	if c1.MacAddress == "" {
		t.Error("NIC 1 has no generated MAC")
	}
	if _, isE1000e := nics[2].(*types.VirtualE1000e); !isE1000e {
		t.Errorf("NIC 2 is %T, want e1000e", nics[2])
	}

	// Labels are persisted in the VM (ExtraConfig) and read back by the Provider.
	extra := map[string]string{}
	for _, o := range sim.Config.ExtraConfig {
		if v, isStr := o.GetOptionValue().Value.(string); isStr {
			extra[o.GetOptionValue().Key] = v
		}
	}
	if extra["unihv.label.unihv.pool"] != "gold" || extra["unihv.label.env"] != "test" {
		t.Errorf("labels not persisted in vcsim ExtraConfig: %v", extra)
	}
	d, err := e.p.GetVM(ctx, task.EntityID)
	if err != nil {
		t.Fatalf("GetVM(created): %v", err)
	}
	if d.Labels["unihv.pool"] != "gold" || d.Labels["env"] != "test" || len(d.Disks) != 4 || len(d.NICs) != 3 {
		t.Errorf("GetVM(created) = labels %v, %d disks, %d NICs", d.Labels, len(d.Disks), len(d.NICs))
	}
	byLabel, err := e.p.ListVMs(ctx, vp.ListOptions{Labels: map[string]string{"unihv.pool": "gold"}})
	if err != nil || len(byLabel) != 1 || byLabel[0].ID != task.EntityID {
		t.Errorf("ListVMs(label unihv.pool=gold) = %d VMs (err %v), want exactly the created VM", len(byLabel), err)
	}

	// Placement by cluster, CPU topology, secure boot, boot ISO, template flag.
	cluster := e.refByName("ClusterComputeResource", "DC0_C0")
	task2, err := e.p.CreateVM(ctx, vp.VMSpec{
		Name: "created-tpl", ClusterID: cluster.Value, VCPUs: 1, MemoryMB: 1024,
		CPU:        &vp.CPUSpec{Sockets: 2, CoresPerSocket: 2},
		SecureBoot: true, BootISO: "[LocalDS_0] iso/install.iso", IsTemplate: true,
		Disks: []vp.DiskSpec{{CapacityGB: 1}},
	})
	ok(t, "CreateVM(template)", task2, err)
	sim2 := e.vm(task2.EntityID)
	if sim2.Config.Hardware.NumCPU != 4 || sim2.Config.Hardware.NumCoresPerSocket == nil || *sim2.Config.Hardware.NumCoresPerSocket != 2 {
		t.Errorf("CPU topology = %d vCPU / %v cores per socket, want 4 / 2", sim2.Config.Hardware.NumCPU, sim2.Config.Hardware.NumCoresPerSocket)
	}
	if sim2.Config.Firmware != "efi" || sim2.Config.BootOptions == nil || sim2.Config.BootOptions.EfiSecureBootEnabled == nil || !*sim2.Config.BootOptions.EfiSecureBootEnabled {
		t.Errorf("secure boot not set in vcsim: firmware=%q bootOptions=%+v", sim2.Config.Firmware, sim2.Config.BootOptions)
	}
	if !sim2.Config.Template {
		t.Error("IsTemplate was requested but vcsim config.template is false")
	}
	isoSeen := false
	for _, dev := range sim2.Config.Hardware.Device {
		if cd, isCD := dev.(*types.VirtualCdrom); isCD {
			if b, isISO := cd.Backing.(*types.VirtualCdromIsoBackingInfo); isISO && b.FileName == "[LocalDS_0] iso/install.iso" {
				isoSeen = true
			}
		}
	}
	if !isoSeen {
		t.Error("the boot ISO is not inserted in a CD-ROM of the created VM")
	}
	hostOfVM2 := e.host(sim2.Runtime.Host.Value)
	if hostOfVM2.Parent == nil || hostOfVM2.Parent.Value != cluster.Value {
		t.Errorf("VM placed by cluster landed on host %s outside cluster %s", hostOfVM2.Name, cluster.Value)
	}

	// --- negative cases: nothing may be created, an error must come back ---
	before, _ := e.p.ListVMs(ctx, vp.ListOptions{})
	base := vp.VMSpec{Name: "neg", VCPUs: 1, MemoryMB: 256, HostID: host}
	cases := []struct {
		name string
		mut  func(*vp.VMSpec)
		want error
	}{
		{"duplicate name", func(s *vp.VMSpec) { s.Name = "created-full" }, vp.ErrConflict},
		{"empty name", func(s *vp.VMSpec) { s.Name = " " }, vp.ErrInvalidSpec},
		{"zero vcpus", func(s *vp.VMSpec) { s.VCPUs = 0 }, vp.ErrInvalidSpec},
		{"unknown host", func(s *vp.VMSpec) { s.HostID = "host-999999" }, vp.ErrInvalidSpec},
		{"unknown cluster", func(s *vp.VMSpec) { s.HostID = ""; s.ClusterID = "domain-c999999" }, vp.ErrInvalidSpec},
		{"unknown datastore", func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{CapacityGB: 1, StorageID: "datastore-nope"}} }, vp.ErrInvalidSpec},
		{"zero-size disk", func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{}} }, vp.ErrInvalidSpec},
		{"non-vmdk disk", func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{CapacityGB: 1, Format: vp.DiskQcow2}} }, vp.ErrInvalidSpec},
		{"bad provisioning", func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{CapacityGB: 1, Provisioning: "sparse"}} }, vp.ErrInvalidSpec},
		{"unsupported qos", func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{CapacityGB: 1, QoS: &vp.DiskQoS{ReadIOPS: 10}}} }, vp.ErrInvalidSpec},
		{"unknown network", func(s *vp.VMSpec) { s.NICs = []vp.NICSpec{{NetworkID: "network-nope"}} }, vp.ErrInvalidSpec},
		{"unknown nic model", func(s *vp.VMSpec) { s.NICs = []vp.NICSpec{{NetworkID: "VM Network", Model: "rtl8139"}} }, vp.ErrInvalidSpec},
		{"vTPM", func(s *vp.VMSpec) { s.TPM = true }, vp.ErrInvalidSpec},
		{"cloud-init", func(s *vp.VMSpec) { s.CloudInit = &vp.CloudInitSpec{Hostname: "x"} }, vp.ErrInvalidSpec},
	}
	for _, c := range cases {
		spec := base
		c.mut(&spec)
		task, err := e.p.CreateVM(ctx, spec)
		wantErr(t, "CreateVM("+c.name+")", task, err, c.want)
	}
	after, _ := e.p.ListVMs(ctx, vp.ListOptions{})
	if len(after) != len(before) {
		t.Fatalf("failed creates left VMs behind: %d before, %d after", len(before), len(after))
	}
	if _, found := e.lookup("VirtualMachine", "neg"); found {
		t.Fatal("a rejected create still produced a VM named 'neg' in vcsim")
	}
}

// TestLive_PowerOps: every power op drives the real vSphere task and a refused
// transition is an error.
func TestLive_PowerOps(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	id := e.seededVM("DC0_H0_VM0")
	ref := vmRef(id)
	on, off, susp := types.VirtualMachinePowerStatePoweredOn, types.VirtualMachinePowerStatePoweredOff, types.VirtualMachinePowerStateSuspended

	// start an already-running VM -> InvalidPowerState -> ErrConflict, state untouched.
	task, err := e.p.PowerOp(ctx, id, vp.PowerStart)
	wantErr(t, "PowerOp(start) on a running VM", task, err, vp.ErrConflict)
	if e.power(id) != on {
		t.Fatalf("VM should still be poweredOn, vcsim says %s", e.power(id))
	}
	// resume a VM that is not suspended.
	task, err = e.p.PowerOp(ctx, id, vp.PowerResume)
	wantErr(t, "PowerOp(resume) on a running VM", task, err, vp.ErrConflict)

	// reset is a REAL ResetVM_Task: the VM is power-cycled (bootTime moves, vcsim
	// records a power-off + power-on) and ends poweredOn.
	bootBefore := e.vm(id).Runtime.BootTime
	evBefore := e.eventTypes(ref)
	time.Sleep(10 * time.Millisecond)
	must(t, "PowerOp(reset)")(e.p.PowerOp(ctx, id, vp.PowerReset))
	if e.power(id) != on {
		t.Fatalf("after reset vcsim power state = %s, want poweredOn", e.power(id))
	}
	evAfter := e.eventTypes(ref)
	if evAfter["VmPoweredOffEvent"] != evBefore["VmPoweredOffEvent"]+1 || evAfter["VmPoweredOnEvent"] != evBefore["VmPoweredOnEvent"]+1 {
		t.Fatalf("reset did not power-cycle the VM in vcsim: events before %v, after %v", evBefore, evAfter)
	}
	if bootAfter := e.vm(id).Runtime.BootTime; bootBefore != nil && (bootAfter == nil || !bootAfter.After(*bootBefore)) {
		t.Errorf("bootTime did not move across reset: %v -> %v", bootBefore, bootAfter)
	}

	// suspend / resume.
	must(t, "PowerOp(suspend)")(e.p.PowerOp(ctx, id, vp.PowerSuspend))
	if e.power(id) != susp {
		t.Fatalf("after suspend vcsim power state = %s", e.power(id))
	}
	if d, _ := e.p.GetVM(ctx, id); d == nil || d.State != vp.StateSuspended {
		t.Errorf("Provider does not report the suspended state: %+v", d)
	}
	task, err = e.p.PowerOp(ctx, id, vp.PowerSuspend)
	wantErr(t, "PowerOp(suspend) on a suspended VM", task, err, vp.ErrConflict)
	must(t, "PowerOp(resume)")(e.p.PowerOp(ctx, id, vp.PowerResume))
	if e.power(id) != on {
		t.Fatalf("after resume vcsim power state = %s", e.power(id))
	}

	// stop without VMware Tools: documented fallback to a hard PowerOffVM_Task.
	task, err = e.p.PowerOp(ctx, id, vp.PowerStop)
	ok(t, "PowerOp(stop)", task, err)
	if task.Message != "power-off" {
		t.Errorf("stop without tools: task message = %q, want power-off", task.Message)
	}
	if e.power(id) != off {
		t.Fatalf("after stop vcsim power state = %s", e.power(id))
	}
	if n := e.eventTypes(ref)["VmGuestShutdownEvent"]; n != 0 {
		t.Errorf("a guest shutdown was attempted although tools are not running (%d events)", n)
	}
	// stop / reset / suspend a powered-off VM are refused by vSphere.
	task, err = e.p.PowerOp(ctx, id, vp.PowerStop)
	wantErr(t, "PowerOp(stop) on a stopped VM", task, err, vp.ErrConflict)
	task, err = e.p.PowerOp(ctx, id, vp.PowerReset)
	wantErr(t, "PowerOp(reset) on a stopped VM", task, err, vp.ErrConflict)
	task, err = e.p.PowerOp(ctx, id, vp.PowerSuspend)
	wantErr(t, "PowerOp(suspend) on a stopped VM", task, err, vp.ErrConflict)
	if e.power(id) != off {
		t.Fatalf("refused transitions changed the state to %s", e.power(id))
	}
	must(t, "PowerOp(start)")(e.p.PowerOp(ctx, id, vp.PowerStart))
	if e.power(id) != on {
		t.Fatalf("after start vcsim power state = %s", e.power(id))
	}

	// stop WITH VMware Tools running: a real ShutdownGuest (graceful), not a power-off.
	id2 := e.seededVM("DC0_H0_VM1")
	e.setToolsRunning(id2)
	task, err = e.p.PowerOp(ctx, id2, vp.PowerStop)
	ok(t, "PowerOp(stop, tools running)", task, err)
	if task.Message != "guest-shutdown" {
		t.Errorf("stop with tools: task message = %q, want guest-shutdown", task.Message)
	}
	if e.power(id2) != off {
		t.Fatalf("after guest shutdown vcsim power state = %s", e.power(id2))
	}
	if n := e.eventTypes(vmRef(id2))["VmGuestShutdownEvent"]; n != 1 {
		t.Errorf("vcsim recorded %d VmGuestShutdownEvent, want 1 (ShutdownGuest was not used)", n)
	}

	// unknown VM / invalid op.
	task, err = e.p.PowerOp(ctx, "vm-999999", vp.PowerStart)
	wantErr(t, "PowerOp(missing VM)", task, err, vp.ErrNotFound)
	task, err = e.p.PowerOp(ctx, id, vp.PowerOp("explode"))
	wantErr(t, "PowerOp(invalid op)", task, err, vp.ErrInvalidSpec)
}

// TestLive_DeleteVM: a deleted VM is really gone; DeleteDisks decides whether its
// VMDK is destroyed (Destroy_Task) or kept (UnregisterVM).
func TestLive_DeleteVM(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)

	// Destroy with disks.
	id := e.createStopped("del-with-disks")
	vmdk := diskFile(simDisks(e.vm(id))[0])
	if !e.fileExists(vmdk) {
		t.Fatalf("precondition: %s should exist", vmdk)
	}
	must(t, "DeleteVM(DeleteDisks)")(e.p.DeleteVM(ctx, id, vp.DeleteOptions{DeleteDisks: true}))
	if e.vmExists(id) {
		t.Fatal("deleted VM still exists in vcsim")
	}
	if e.fileExists(vmdk) {
		t.Errorf("DeleteDisks=true but %s is still on the datastore", vmdk)
	}
	if _, err := e.p.GetVM(ctx, id); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM(deleted) = %v, want ErrNotFound", err)
	}

	// Unregister, keeping the disks.
	id2 := e.createStopped("del-keep-disks")
	vmdk2 := diskFile(simDisks(e.vm(id2))[0])
	must(t, "DeleteVM(keep disks)")(e.p.DeleteVM(ctx, id2, vp.DeleteOptions{}))
	if e.vmExists(id2) {
		t.Fatal("unregistered VM still exists in vcsim")
	}
	if !e.fileExists(vmdk2) {
		t.Errorf("DeleteDisks=false but %s was removed from the datastore", vmdk2)
	}

	// A running VM is refused without Force and stays untouched.
	running := e.seededVM("DC0_H0_VM0")
	task, err := e.p.DeleteVM(ctx, running, vp.DeleteOptions{DeleteDisks: true})
	wantErr(t, "DeleteVM(running, no force)", task, err, vp.ErrConflict)
	if !e.vmExists(running) || e.power(running) != types.VirtualMachinePowerStatePoweredOn {
		t.Fatal("a refused delete altered the running VM")
	}
	// Force powers it off, then destroys it.
	must(t, "DeleteVM(running, force)")(e.p.DeleteVM(ctx, running, vp.DeleteOptions{Force: true, DeleteDisks: true}))
	if e.vmExists(running) {
		t.Fatal("force-deleted VM still exists in vcsim")
	}
	all, err := e.p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	for _, v := range all {
		if v.ID == id || v.ID == id2 || v.ID == running {
			t.Errorf("deleted VM %s is still listed", v.ID)
		}
	}

	task, err = e.p.DeleteVM(ctx, "vm-999999", vp.DeleteOptions{Force: true})
	wantErr(t, "DeleteVM(missing)", task, err, vp.ErrNotFound)
	task, err = e.p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true})
	wantErr(t, "DeleteVM(already deleted)", task, err, vp.ErrNotFound)
}

// TestLive_ReconfigureVM: CPU, memory, added disks/NICs, labels and resource
// allocation really reach the VM.
func TestLive_ReconfigureVM(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	id := e.createStopped("reconf")
	ds1 := e.refByName("Datastore", "LocalDS_1")
	dvpg := e.refByName("DistributedVirtualPortgroup", "DC0_DVPG0")

	cpus, mem := 4, int64(4096)
	must(t, "ReconfigureVM")(e.p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{
		VCPUs: &cpus, MemoryMB: &mem,
		AddDisks: []vp.DiskSpec{{CapacityGB: 2, StorageID: ds1.Value}, {CapacityGB: 1}},
		AddNICs:  []vp.NICSpec{{NetworkID: dvpg.Value, Model: "e1000"}},
		Labels:   map[string]string{"unihv.pool": "silver"},
		Resources: &vp.ResourceSpec{CPUShares: 2000, CPUReservationMHz: 500, CPULimitMHz: 3000,
			MemoryReservationMB: 1024},
	}))
	sim := e.vm(id)
	if sim.Config.Hardware.NumCPU != 4 || sim.Config.Hardware.MemoryMB != 4096 {
		t.Errorf("hardware after reconfigure = %d/%d, want 4/4096", sim.Config.Hardware.NumCPU, sim.Config.Hardware.MemoryMB)
	}
	disks := simDisks(sim)
	if len(disks) != 3 {
		t.Fatalf("VM has %d disks after adding 2, want 3", len(disks))
	}
	if disks[1].CapacityInKB != 2*1024*1024 || diskDatastore(disks[1]) != ds1.Value {
		t.Errorf("added disk 1 = %d KB on %s, want 2 GB on %s", disks[1].CapacityInKB, diskDatastore(disks[1]), ds1.Value)
	}
	if disks[2].CapacityInKB != 1024*1024 {
		t.Errorf("added disk 2 = %d KB, want 1 GB", disks[2].CapacityInKB)
	}
	units := map[int32]bool{}
	for i, d := range disks {
		if d.ControllerKey != disks[0].ControllerKey || d.UnitNumber == nil || units[*d.UnitNumber] {
			t.Errorf("disk %d: controller %d unit %v clashes", i, d.ControllerKey, d.UnitNumber)
			continue
		}
		units[*d.UnitNumber] = true
		if !e.fileExists(diskFile(d)) {
			t.Errorf("disk %d file %s missing on the datastore", i, diskFile(d))
		}
	}
	nics := simNICs(sim)
	if len(nics) != 2 {
		t.Fatalf("VM has %d NICs after adding 1, want 2", len(nics))
	}
	if b, isDV := nics[1].GetVirtualEthernetCard().Backing.(*types.VirtualEthernetCardDistributedVirtualPortBackingInfo); !isDV || b.Port.PortgroupKey != dvpg.Value {
		t.Errorf("added NIC backing = %+v, want %s", nics[1].GetVirtualEthernetCard().Backing, dvpg.Value)
	}
	ca, ma := sim.Config.CpuAllocation, sim.Config.MemoryAllocation
	if ca == nil || ca.Shares == nil || ca.Shares.Shares != 2000 || ca.Reservation == nil || *ca.Reservation != 500 || ca.Limit == nil || *ca.Limit != 3000 {
		t.Errorf("CPU allocation in vcsim = %+v", ca)
	}
	if ma == nil || ma.Reservation == nil || *ma.Reservation != 1024 {
		t.Errorf("memory allocation in vcsim = %+v", ma)
	}
	d, err := e.p.GetVM(ctx, id)
	if err != nil || d.VCPUs != 4 || d.MemoryMB != 4096 || len(d.Disks) != 3 || len(d.NICs) != 2 || d.Labels["unihv.pool"] != "silver" {
		t.Errorf("Provider view after reconfigure = %+v (err %v)", d, err)
	}

	// Relabel: the value is replaced in the VM.
	must(t, "ReconfigureVM(relabel)")(e.p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{Labels: map[string]string{"unihv.pool": "bronze"}}))
	if d, _ := e.p.GetVM(ctx, id); d == nil || d.Labels["unihv.pool"] != "bronze" {
		t.Errorf("label not replaced: %+v", d)
	}

	// --- negative ---
	zero, neg := 0, int64(-1)
	task, err := e.p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{VCPUs: &zero})
	wantErr(t, "ReconfigureVM(0 vCPU)", task, err, vp.ErrInvalidSpec)
	task, err = e.p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{MemoryMB: &neg})
	wantErr(t, "ReconfigureVM(negative memory)", task, err, vp.ErrInvalidSpec)
	task, err = e.p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{AddNICs: []vp.NICSpec{{NetworkID: "network-nope"}}})
	wantErr(t, "ReconfigureVM(unknown network)", task, err, vp.ErrInvalidSpec)
	task, err = e.p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{AddDisks: []vp.DiskSpec{{CapacityGB: 1, StorageID: "nope"}}})
	wantErr(t, "ReconfigureVM(unknown datastore)", task, err, vp.ErrInvalidSpec)
	task, err = e.p.ReconfigureVM(ctx, "vm-999999", vp.VMReconfigureSpec{VCPUs: &cpus})
	wantErr(t, "ReconfigureVM(missing VM)", task, err, vp.ErrNotFound)
	sim = e.vm(id)
	if sim.Config.Hardware.NumCPU != 4 || len(simDisks(sim)) != 3 || len(simNICs(sim)) != 2 {
		t.Fatal("a rejected reconfigure changed the VM")
	}
}

// snapTree flattens vcsim's snapshot tree: moRef -> node, plus parent links.
func snapTree(vm mo.VirtualMachine) (nodes map[string]types.VirtualMachineSnapshotTree, parent map[string]string, current string) {
	nodes, parent = map[string]types.VirtualMachineSnapshotTree{}, map[string]string{}
	if vm.Snapshot == nil {
		return
	}
	if vm.Snapshot.CurrentSnapshot != nil {
		current = vm.Snapshot.CurrentSnapshot.Value
	}
	var walk func([]types.VirtualMachineSnapshotTree, string)
	walk = func(tree []types.VirtualMachineSnapshotTree, p string) {
		for _, n := range tree {
			nodes[n.Snapshot.Value], parent[n.Snapshot.Value] = n, p
			walk(n.ChildSnapshotList, n.Snapshot.Value)
		}
	}
	walk(vm.Snapshot.RootSnapshotList, "")
	return
}

// TestLive_Snapshots: create (memory / quiesce honoured), list, revert, delete-one.
func TestLive_Snapshots(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	id := e.seededVM("DC0_C0_RP0_VM0") // powered on

	if snaps, err := e.p.ListSnapshots(ctx, id); err != nil || snaps == nil || len(snaps) != 0 {
		t.Fatalf("ListSnapshots on a VM without snapshots = %v (err %v), want an empty list", snaps, err)
	}
	must(t, "Snapshot(memory)")(e.p.Snapshot(ctx, id, vp.SnapshotOptions{Name: "with-mem", Description: "d1", Memory: true}))
	must(t, "Snapshot(quiesce)")(e.p.Snapshot(ctx, id, vp.SnapshotOptions{Name: "quiesced", Quiesce: true}))
	must(t, "Snapshot(plain)")(e.p.Snapshot(ctx, id, vp.SnapshotOptions{Name: "plain"}))

	nodes, parent, current := snapTree(e.vm(id))
	if len(nodes) != 3 {
		t.Fatalf("vcsim has %d snapshots, want 3", len(nodes))
	}
	byName := map[string]types.VirtualMachineSnapshotTree{}
	for _, n := range nodes {
		byName[n.Name] = n
	}
	mem, qui, plain := byName["with-mem"], byName["quiesced"], byName["plain"]
	if mem.State != types.VirtualMachinePowerStatePoweredOn {
		t.Errorf("Memory=true: vcsim snapshot state = %s, want poweredOn (memory captured)", mem.State)
	}
	if mem.Quiesced || mem.Description != "d1" {
		t.Errorf("with-mem: quiesced=%v description=%q", mem.Quiesced, mem.Description)
	}
	if !qui.Quiesced || qui.State != types.VirtualMachinePowerStatePoweredOff {
		t.Errorf("Quiesce=true/Memory=false: vcsim says quiesced=%v state=%s", qui.Quiesced, qui.State)
	}
	if plain.Quiesced || plain.State != types.VirtualMachinePowerStatePoweredOff {
		t.Errorf("plain snapshot: vcsim says quiesced=%v state=%s", plain.Quiesced, plain.State)
	}
	if current != plain.Snapshot.Value {
		t.Errorf("current snapshot = %s, want the last one %s", current, plain.Snapshot.Value)
	}

	// The Provider's listing mirrors vcsim's tree.
	snaps, err := e.p.ListSnapshots(ctx, id)
	if err != nil || len(snaps) != 3 {
		t.Fatalf("ListSnapshots = %d (err %v), want 3", len(snaps), err)
	}
	for _, s := range snaps {
		n, found := nodes[s.ID]
		if !found {
			t.Fatalf("listed snapshot %s does not exist in vcsim", s.ID)
		}
		if s.Name != n.Name || s.ParentID != parent[s.ID] || s.IsCurrent != (s.ID == current) ||
			s.HasMemory != (n.State == types.VirtualMachinePowerStatePoweredOn) || s.VMID != id || s.CreatedAt.IsZero() {
			t.Errorf("snapshot %+v does not match vcsim node %+v (parent %q, current %q)", s, n, parent[s.ID], current)
		}
	}
	if d, _ := e.p.GetVM(ctx, id); d == nil || d.SnapshotCount != 3 {
		t.Errorf("GetVM SnapshotCount = %+v, want 3", d)
	}

	// Revert: the reverted snapshot becomes current in vcsim.
	must(t, "RevertSnapshot")(e.p.RevertSnapshot(ctx, id, mem.Snapshot.Value))
	if _, _, cur := snapTree(e.vm(id)); cur != mem.Snapshot.Value {
		t.Fatalf("after revert vcsim current snapshot = %s, want %s", cur, mem.Snapshot.Value)
	}
	snaps, _ = e.p.ListSnapshots(ctx, id)
	for _, s := range snaps {
		if s.IsCurrent != (s.ID == mem.Snapshot.Value) {
			t.Errorf("after revert snapshot %s IsCurrent=%v", s.Name, s.IsCurrent)
		}
	}
	task, err := e.p.RevertSnapshot(ctx, id, "snapshot-999999")
	wantErr(t, "RevertSnapshot(unknown)", task, err, vp.ErrNotFound)
	// A snapshot of ANOTHER VM is not accepted.
	other := e.seededVM("DC0_C0_RP0_VM1")
	must(t, "Snapshot(other VM)")(e.p.Snapshot(ctx, other, vp.SnapshotOptions{Name: "other"}))
	otherSnaps, _ := e.p.ListSnapshots(ctx, other)
	task, err = e.p.RevertSnapshot(ctx, id, otherSnaps[0].ID)
	wantErr(t, "RevertSnapshot(snapshot of another VM)", task, err, vp.ErrNotFound)
	if _, _, cur := snapTree(e.vm(id)); cur != mem.Snapshot.Value {
		t.Fatal("a refused revert changed the current snapshot")
	}

	// Delete ONE snapshot (the middle one): it is gone, its child is kept.
	must(t, "DeleteSnapshot")(e.p.DeleteSnapshot(ctx, id, qui.Snapshot.Value))
	nodes, parent, _ = snapTree(e.vm(id))
	if len(nodes) != 2 {
		t.Fatalf("vcsim has %d snapshots after deleting one, want 2", len(nodes))
	}
	if _, still := nodes[qui.Snapshot.Value]; still {
		t.Fatal("the deleted snapshot is still in vcsim's tree")
	}
	if _, kept := nodes[plain.Snapshot.Value]; !kept {
		t.Fatal("deleting a snapshot removed its child too")
	}
	if parent[plain.Snapshot.Value] != mem.Snapshot.Value {
		t.Errorf("child was re-parented to %q, want %q", parent[plain.Snapshot.Value], mem.Snapshot.Value)
	}
	task, err = e.p.DeleteSnapshot(ctx, id, qui.Snapshot.Value)
	wantErr(t, "DeleteSnapshot(already deleted)", task, err, vp.ErrNotFound)
	task, err = e.p.DeleteSnapshot(ctx, id, " ")
	wantErr(t, "DeleteSnapshot(blank id)", task, err, vp.ErrInvalidSpec)

	// Unknown VM.
	task, err = e.p.Snapshot(ctx, "vm-999999", vp.SnapshotOptions{Name: "x"})
	wantErr(t, "Snapshot(missing VM)", task, err, vp.ErrNotFound)
	task, err = e.p.RevertSnapshot(ctx, "vm-999999", "s")
	wantErr(t, "RevertSnapshot(missing VM)", task, err, vp.ErrNotFound)
	task, err = e.p.DeleteSnapshot(ctx, "vm-999999", "s")
	wantErr(t, "DeleteSnapshot(missing VM)", task, err, vp.ErrNotFound)
	if _, err := e.p.ListSnapshots(ctx, "vm-999999"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ListSnapshots(missing VM) = %v, want ErrNotFound", err)
	}
}

// TestLive_Clone: a clone is a new VM with its OWN disks.
func TestLive_Clone(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	src := e.seededVM("DC0_C0_RP0_VM0")
	simSrc := e.vm(src)

	task, err := e.p.Clone(ctx, src, vp.CloneSpec{Name: "clone-full"})
	ok(t, "Clone", task, err)
	if task.EntityID == src || task.EntityID != e.refByName("VirtualMachine", "clone-full").Value {
		t.Fatalf("clone task entity = %q (source %q): not the new VM's moRef", task.EntityID, src)
	}
	simClone := e.vm(task.EntityID)
	if simClone.Config.Hardware.NumCPU != simSrc.Config.Hardware.NumCPU || simClone.Config.Hardware.MemoryMB != simSrc.Config.Hardware.MemoryMB ||
		simClone.Config.GuestId != simSrc.Config.GuestId {
		t.Errorf("clone hardware differs from its source")
	}
	if simClone.Runtime.PowerState != types.VirtualMachinePowerStatePoweredOff {
		t.Errorf("clone without PowerOn is %s", simClone.Runtime.PowerState)
	}
	srcDisks, cloneDisks := simDisks(simSrc), simDisks(simClone)
	if len(cloneDisks) != len(srcDisks) || len(cloneDisks) == 0 {
		t.Fatalf("clone has %d disks, source has %d", len(cloneDisks), len(srcDisks))
	}
	for i := range cloneDisks {
		if diskFile(cloneDisks[i]) == diskFile(srcDisks[i]) {
			t.Errorf("clone disk %d shares the source's VMDK %s", i, diskFile(srcDisks[i]))
		}
		if cloneDisks[i].CapacityInKB != srcDisks[i].CapacityInKB {
			t.Errorf("clone disk %d capacity %d != source %d", i, cloneDisks[i].CapacityInKB, srcDisks[i].CapacityInKB)
		}
		if b := cloneDisks[i].Backing.(*types.VirtualDiskFlatVer2BackingInfo); b.Parent != nil {
			t.Errorf("full clone disk %d has a parent backing", i)
		}
		if !e.fileExists(diskFile(cloneDisks[i])) {
			t.Errorf("clone disk %d file %s does not exist", i, diskFile(cloneDisks[i]))
		}
	}
	if len(simNICs(simClone)) != len(simNICs(simSrc)) {
		t.Errorf("clone has %d NICs, source %d", len(simNICs(simClone)), len(simNICs(simSrc)))
	}
	// The source is untouched and still running.
	if e.power(src) != types.VirtualMachinePowerStatePoweredOn || diskFile(simDisks(e.vm(src))[0]) != diskFile(srcDisks[0]) {
		t.Error("cloning altered the source VM")
	}

	// PowerOn + placement on another host and datastore.
	target := e.seededHost("DC0_H0") // a different compute resource
	ds1 := e.refByName("Datastore", "LocalDS_1")
	task, err = e.p.Clone(ctx, src, vp.CloneSpec{Name: "clone-on", PowerOn: true, HostID: target, StorageID: ds1.Value})
	ok(t, "Clone(PowerOn, host, datastore)", task, err)
	on := e.vm(task.EntityID)
	if on.Runtime.PowerState != types.VirtualMachinePowerStatePoweredOn {
		t.Errorf("PowerOn clone is %s in vcsim", on.Runtime.PowerState)
	}
	if on.Runtime.Host == nil || on.Runtime.Host.Value != target {
		t.Errorf("clone host = %v, want %s", on.Runtime.Host, target)
	}
	if got := diskDatastore(simDisks(on)[0]); got != ds1.Value {
		t.Errorf("clone disk datastore = %s, want %s", got, ds1.Value)
	}

	// Linked clone request (after a snapshot exists): accepted, still a distinct VM.
	// vcsim does not model DiskMoveType, so the linked-disk layout itself is asserted
	// on the request spec in TestBuildCloneSpec.
	must(t, "Snapshot(for linked clone)")(e.p.Snapshot(ctx, src, vp.SnapshotOptions{Name: "base"}))
	task, err = e.p.Clone(ctx, src, vp.CloneSpec{Name: "clone-linked", Linked: true})
	ok(t, "Clone(linked)", task, err)
	if !e.vmExists(task.EntityID) || e.vm(task.EntityID).Name != "clone-linked" {
		t.Error("linked clone not present in vcsim")
	}

	// --- negative ---
	n := len(e.model.Map().All("VirtualMachine"))
	task, err = e.p.Clone(ctx, src, vp.CloneSpec{Name: "clone-full"})
	wantErr(t, "Clone(duplicate name)", task, err, vp.ErrConflict)
	task, err = e.p.Clone(ctx, src, vp.CloneSpec{Name: "  "})
	wantErr(t, "Clone(blank name)", task, err, vp.ErrInvalidSpec)
	task, err = e.p.Clone(ctx, "vm-999999", vp.CloneSpec{Name: "x"})
	wantErr(t, "Clone(missing source)", task, err, vp.ErrNotFound)
	task, err = e.p.Clone(ctx, src, vp.CloneSpec{Name: "clone-bad-host", HostID: "host-999999"})
	wantErr(t, "Clone(unknown host)", task, err, vp.ErrInvalidSpec)
	task, err = e.p.Clone(ctx, src, vp.CloneSpec{Name: "clone-bad-ds", StorageID: "datastore-nope"})
	wantErr(t, "Clone(unknown datastore)", task, err, vp.ErrInvalidSpec)
	if got := len(e.model.Map().All("VirtualMachine")); got != n {
		t.Fatalf("failed clones created VMs: %d before, %d after", n, got)
	}
}

// TestBuildCloneSpec pins the CloneVM_Task request: linked only when asked AND a
// snapshot exists; otherwise a full copy.
func TestBuildCloneSpec(t *testing.T) {
	snap := &types.ManagedObjectReference{Type: "VirtualMachineSnapshot", Value: "snapshot-1"}
	host := &types.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}

	linked := buildCloneSpec(vp.CloneSpec{Name: "c", Linked: true, PowerOn: true}, snap, host, nil, nil)
	if linked.Snapshot != snap || linked.Location.DiskMoveType != "createNewChildDiskBacking" || !linked.PowerOn || linked.Location.Host != host {
		t.Errorf("linked clone spec = %+v", linked)
	}
	noSnap := buildCloneSpec(vp.CloneSpec{Name: "c", Linked: true}, nil, nil, nil, nil)
	if noSnap.Snapshot != nil || noSnap.Location.DiskMoveType != "" {
		t.Errorf("linked without a snapshot must fall back to a full clone: %+v", noSnap)
	}
	full := buildCloneSpec(vp.CloneSpec{Name: "c"}, snap, nil, nil, nil)
	if full.Snapshot != nil || full.Location.DiskMoveType != "" || full.PowerOn {
		t.Errorf("full clone spec = %+v", full)
	}
}

// TestLive_MigrateVM: RelocateVM_Task really moves the VM (host, pool, datastore).
func TestLive_MigrateVM(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	id := e.seededVM("DC0_C0_RP0_VM0")
	from := e.vm(id).Runtime.Host.Value

	// Another host of the same cluster.
	var target string
	for _, name := range []string{"DC0_C0_H0", "DC0_C0_H1", "DC0_C0_H2"} {
		if h := e.seededHost(name); h != from {
			target = h
			break
		}
	}
	must(t, "MigrateVM(live, same cluster)")(e.p.MigrateVM(ctx, id, target, vp.MigrateOptions{Live: true}))
	if got := e.vm(id).Runtime.Host.Value; got != target {
		t.Fatalf("after vMotion vcsim runtime.host = %s, want %s", got, target)
	}
	if e.power(id) != types.VirtualMachinePowerStatePoweredOn {
		t.Error("a live migration must leave the VM running")
	}
	if n := e.eventTypes(vmRef(id))["VmMigratedEvent"]; n != 1 {
		t.Errorf("vcsim recorded %d VmMigratedEvent, want 1", n)
	}
	if d, _ := e.p.GetVM(ctx, id); d == nil || d.HostID != target {
		t.Errorf("Provider reports host %+v after migration, want %s", d, target)
	}

	// To the standalone host (another compute resource): the pool must follow, and
	// the storage moves to the requested datastore.
	standalone := e.seededHost("DC0_H0")
	ds1 := e.refByName("Datastore", "LocalDS_1")
	must(t, "MigrateVM(cross compute resource + storage)")(e.p.MigrateVM(ctx, id, standalone, vp.MigrateOptions{TargetStorage: ds1.Value}))
	sim := e.vm(id)
	if sim.Runtime.Host.Value != standalone {
		t.Fatalf("vcsim runtime.host = %s, want %s", sim.Runtime.Host.Value, standalone)
	}
	var cr mo.ComputeResource
	if err := property.DefaultCollector(e.vc.Client).RetrieveOne(ctx, *e.host(standalone).Parent, []string{"resourcePool"}, &cr); err != nil {
		t.Fatalf("read compute resource: %v", err)
	}
	if sim.ResourcePool == nil || *sim.ResourcePool != *cr.ResourcePool {
		t.Errorf("resource pool = %v, want the target host's pool %v", sim.ResourcePool, cr.ResourcePool)
	}
	if len(sim.Datastore) != 1 || sim.Datastore[0] != ds1 {
		t.Errorf("vm.datastore = %v, want [%s]", sim.Datastore, ds1.Value)
	}

	// --- negative ---
	task, err := e.p.MigrateVM(ctx, id, "host-999999", vp.MigrateOptions{})
	wantErr(t, "MigrateVM(unknown host)", task, err, vp.ErrInvalidSpec)
	task, err = e.p.MigrateVM(ctx, "vm-999999", target, vp.MigrateOptions{})
	wantErr(t, "MigrateVM(missing VM)", task, err, vp.ErrNotFound)
	task, err = e.p.MigrateVM(ctx, id, target, vp.MigrateOptions{TargetStorage: "datastore-nope"})
	wantErr(t, "MigrateVM(unknown datastore)", task, err, vp.ErrInvalidSpec)
	if got := e.vm(id).Runtime.Host.Value; got != standalone {
		t.Fatalf("a refused migration moved the VM to %s", got)
	}
}

// TestLive_GetMetrics: samples come from vcsim's PerformanceManager.
func TestLive_GetMetrics(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	id := e.seededVM("DC0_H0_VM0")
	until := time.Now().UTC().Truncate(time.Second)
	since := until.Add(-10 * time.Minute)
	window := vp.MetricWindow{Since: since, Until: until}

	series, err := e.p.GetMetrics(ctx, id, window)
	if err != nil {
		t.Fatalf("GetMetrics(VM): %v", err)
	}
	if series.EntityID != id {
		t.Errorf("series entity = %q", series.EntityID)
	}

	// Independent reference: the same QueryPerf through the verification session.
	pm := performance.NewManager(e.vc.Client)
	raw, err := pm.SampleByName(ctx, types.PerfQuerySpec{StartTime: &since, EndTime: &until, IntervalId: 20, MaxSample: 1000,
		MetricId: []types.PerfMetricId{{Instance: ""}}}, []string{"cpu.usage.average"}, []types.ManagedObjectReference{vmRef(id)})
	if err != nil {
		t.Fatalf("reference QueryPerf: %v", err)
	}
	ref, err := pm.ToMetricSeries(ctx, raw)
	if err != nil || len(ref) != 1 || len(ref[0].SampleInfo) == 0 {
		t.Fatalf("reference series: %v (%d)", err, len(ref))
	}
	want := make([]time.Time, 0, len(ref[0].SampleInfo))
	for _, si := range ref[0].SampleInfo {
		want = append(want, si.Timestamp.UTC())
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Before(want[j]) })
	if len(series.Samples) != len(want) {
		t.Fatalf("GetMetrics returned %d samples, vcsim QueryPerf has %d for the same window", len(series.Samples), len(want))
	}
	if len(series.Samples) != 31 { // 10 minutes of 20 s real-time samples, inclusive
		t.Errorf("got %d samples for a 10 min window at 20 s, want 31", len(series.Samples))
	}
	// vcsim's VM cpu.usage data set tops out well below 100 %.
	var cpuSum, memSum, netSum, diskSum float64
	for i, s := range series.Samples {
		if !s.Timestamp.Equal(want[i]) {
			t.Fatalf("sample %d timestamp %s, vcsim sample is at %s", i, s.Timestamp, want[i])
		}
		if i > 0 && !s.Timestamp.After(series.Samples[i-1].Timestamp) {
			t.Fatalf("samples are not in ascending time order at %d", i)
		}
		if s.Timestamp.Before(since) || s.Timestamp.After(until) {
			t.Errorf("sample %d (%s) is outside the requested window", i, s.Timestamp)
		}
		if s.CPUPercent < 0 || s.CPUPercent > 100 {
			t.Errorf("sample %d CPU = %.2f%%, outside 0..100", i, s.CPUPercent)
		}
		if s.MemLimitBytes != uint64(e.vm(id).Config.Hardware.MemoryMB)<<20 {
			t.Errorf("sample %d MemLimitBytes = %d, want the VM's configured memory", i, s.MemLimitBytes)
		}
		cpuSum += s.CPUPercent
		memSum += float64(s.MemUsageBytes)
		netSum += float64(s.NetRxBytes + s.NetTxBytes)
		diskSum += float64(s.DiskReadBytes + s.DiskWriteBytes)
	}
	if cpuSum == 0 || memSum == 0 || netSum == 0 || diskSum == 0 {
		t.Errorf("vcsim serves CPU, memory, network and disk statistics but the series is flat: cpu=%v mem=%v net=%v disk=%v",
			cpuSum, memSum, netSum, diskSum)
	}
	// It is NOT the simulator's hard-coded ramp (12, 18, 24, 30, 36 %).
	if len(series.Samples) == 5 && series.Samples[0].CPUPercent == 12 && series.Samples[4].CPUPercent == 36 {
		t.Fatal("GetMetrics served the in-memory simulator's fabricated ramp on the live path")
	}

	// Default window (zero value) = the last 5 minutes of real-time samples.
	def, err := e.p.GetMetrics(ctx, id, vp.MetricWindow{})
	if err != nil || len(def.Samples) != 16 {
		t.Errorf("GetMetrics(default window) = %d samples (err %v), want 16", len(def.Samples), err)
	}

	// An older window is served from a historical interval (5 min samples).
	oldUntil := until.Add(-3 * time.Hour)
	old, err := e.p.GetMetrics(ctx, id, vp.MetricWindow{Since: oldUntil.Add(-time.Hour), Until: oldUntil})
	if err != nil || len(old.Samples) != 13 {
		t.Fatalf("GetMetrics(historical) = %d samples (err %v), want 13 at 300 s", len(old.Samples), err)
	}
	if step := old.Samples[1].Timestamp.Sub(old.Samples[0].Timestamp); step != 5*time.Minute {
		t.Errorf("historical sample step = %s, want 5m", step)
	}

	// A powered-off VM has NO statistics: empty series, not invented numbers.
	must(t, "PowerOp(stop)")(e.p.PowerOp(ctx, id, vp.PowerStop))
	offSeries, err := e.p.GetMetrics(ctx, id, window)
	if err != nil {
		t.Fatalf("GetMetrics(powered-off VM): %v", err)
	}
	if offSeries.Samples == nil || len(offSeries.Samples) != 0 {
		t.Fatalf("a powered-off VM returned %d samples, want an empty list", len(offSeries.Samples))
	}

	// Host metrics.
	host := e.seededHost("DC0_C0_H0")
	hs, err := e.p.GetMetrics(ctx, host, window)
	if err != nil || len(hs.Samples) != 31 {
		t.Fatalf("GetMetrics(host) = %d samples (err %v), want 31", len(hs.Samples), err)
	}
	hostCPU := 0.0
	for _, s := range hs.Samples {
		hostCPU += s.CPUPercent
		if s.MemLimitBytes == 0 {
			t.Fatal("host sample has no memory size")
		}
	}
	if hostCPU == 0 {
		t.Error("host CPU series is flat although vcsim serves host statistics")
	}

	// --- negative ---
	if _, err := e.p.GetMetrics(ctx, "vm-999999", window); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetMetrics(unknown entity) = %v, want ErrNotFound", err)
	}
	if _, err := e.p.GetMetrics(ctx, host, vp.MetricWindow{Since: until, Until: since}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("GetMetrics(inverted window) = %v, want ErrInvalidSpec", err)
	}
}

// TestLive_StreamEvents: real EventManager events are streamed while things happen.
func TestLive_StreamEvents(t *testing.T) {
	e := newVCEnv(t)
	ctx, cancel := context.WithCancel(ctxT(t))
	defer cancel()
	id := e.seededVM("DC0_H0_VM0")

	ch, err := e.p.StreamEvents(ctx)
	if err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	// Collect in the background.
	type seen struct {
		kind   vp.EventKind
		entity string
		typ    string
	}
	got := make(chan seen, 256)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for ev := range ch {
			if ev.ProviderID != "esxi-vcsim" || ev.Timestamp.IsZero() || ev.Message == "" {
				t.Errorf("malformed event: %+v", ev)
			}
			typ := ""
			if i := strings.Index(string(ev.Data), `"type":"`); i >= 0 {
				typ = strings.SplitN(string(ev.Data)[i+8:], `"`, 2)[0]
			}
			got <- seen{ev.Kind, ev.EntityID, typ}
		}
	}()
	waitFor := func(what string, match func(seen) bool) {
		t.Helper()
		deadline := time.After(20 * time.Second)
		for {
			select {
			case s := <-got:
				if match(s) {
					return
				}
			case <-deadline:
				t.Fatalf("no %s event arrived on the stream", what)
			}
		}
	}

	time.Sleep(300 * time.Millisecond) // let the collector subscribe
	must(t, "PowerOp(stop)")(e.p.PowerOp(ctx, id, vp.PowerStop))
	waitFor("vm.state (VmPoweredOffEvent)", func(s seen) bool {
		return s.kind == vp.EventVMStateChanged && s.entity == id && s.typ == "VmPoweredOffEvent"
	})
	must(t, "PowerOp(start)")(e.p.PowerOp(ctx, id, vp.PowerStart))
	waitFor("vm.state (VmPoweredOnEvent)", func(s seen) bool {
		return s.kind == vp.EventVMStateChanged && s.entity == id && s.typ == "VmPoweredOnEvent"
	})
	created := e.createStopped("evt-created")
	waitFor("vm.created", func(s seen) bool { return s.kind == vp.EventVMCreated && s.entity == created })
	must(t, "DeleteVM")(e.p.DeleteVM(ctx, created, vp.DeleteOptions{DeleteDisks: true}))
	waitFor("vm.deleted", func(s seen) bool { return s.kind == vp.EventVMDeleted && s.entity == created })

	// Cancelling the context ends the stream.
	cancel()
	select {
	case <-closed:
	case <-time.After(15 * time.Second):
		t.Fatal("the event channel was not closed after the context was cancelled")
	}
}

// TestLive_Maintenance: Enter/ExitMaintenanceMode_Task, with real evacuation.
func TestLive_Maintenance(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	mp := vp.MaintenanceProvider(e.p)

	// A cluster host that runs VMs.
	vmA, vmB := e.seededVM("DC0_C0_RP0_VM0"), e.seededVM("DC0_C0_RP0_VM1")
	busy := e.vm(vmA).Runtime.Host.Value
	// Put both cluster VMs on the same host so the evacuation has two VMs to move.
	if e.vm(vmB).Runtime.Host.Value != busy {
		must(t, "MigrateVM(setup)")(e.p.MigrateVM(ctx, vmB, busy, vp.MigrateOptions{Live: true}))
	}

	// Without evacuation, running VMs block maintenance: ErrConflict, nothing changes.
	task, err := mp.EnterMaintenance(ctx, busy, false)
	wantErr(t, "EnterMaintenance(running VMs, no evacuation)", task, err, vp.ErrConflict)
	if e.host(busy).Runtime.InMaintenanceMode {
		t.Fatal("host entered maintenance although the call failed")
	}

	// With evacuation: both VMs are vMotioned to other hosts of the cluster, still
	// running, then the host is in maintenance mode in vcsim.
	task, err = mp.EnterMaintenance(ctx, busy, true)
	ok(t, "EnterMaintenance(evacuate)", task, err)
	if !strings.Contains(task.Message, "evacuated 2") {
		t.Errorf("task message = %q, want it to report 2 evacuated VMs", task.Message)
	}
	if !e.host(busy).Runtime.InMaintenanceMode {
		t.Fatal("vcsim host is NOT in maintenance mode")
	}
	cluster := e.host(busy).Parent.Value
	for _, id := range []string{vmA, vmB} {
		sim := e.vm(id)
		if sim.Runtime.Host.Value == busy {
			t.Errorf("VM %s was not evacuated from %s", id, busy)
		}
		if p := e.host(sim.Runtime.Host.Value).Parent; p == nil || p.Value != cluster {
			t.Errorf("VM %s was evacuated outside its cluster", id)
		}
		if sim.Runtime.PowerState != types.VirtualMachinePowerStatePoweredOn {
			t.Errorf("VM %s is %s after evacuation, want still running", id, sim.Runtime.PowerState)
		}
	}
	// The Provider reports the maintenance state.
	if ns, err := e.p.NodeState(ctx, busy); err != nil || ns.State != vp.NodeMaintenance {
		t.Errorf("NodeState = %+v (err %v), want maintenance", ns, err)
	}
	// Entering again is a no-op success.
	task, err = mp.EnterMaintenance(ctx, busy, false)
	ok(t, "EnterMaintenance(already in maintenance)", task, err)

	// Exit.
	must(t, "ExitMaintenance")(mp.ExitMaintenance(ctx, busy))
	if e.host(busy).Runtime.InMaintenanceMode {
		t.Fatal("vcsim host is still in maintenance mode after ExitMaintenance")
	}
	must(t, "ExitMaintenance(idempotent)")(mp.ExitMaintenance(ctx, busy))
	if ns, _ := e.p.NodeState(ctx, busy); ns == nil || ns.State != vp.NodeUp {
		t.Errorf("NodeState after exit = %+v, want up", ns)
	}

	// A standalone host has nowhere to evacuate to.
	standalone := e.seededHost("DC0_H0")
	task, err = mp.EnterMaintenance(ctx, standalone, true)
	wantErr(t, "EnterMaintenance(standalone, evacuate)", task, err, vp.ErrConflict)
	if e.host(standalone).Runtime.InMaintenanceMode {
		t.Fatal("standalone host entered maintenance although evacuation was impossible")
	}
	// Once its VMs are powered off, it can enter maintenance without evacuation.
	for _, name := range []string{"DC0_H0_VM0", "DC0_H0_VM1"} {
		must(t, "PowerOp(stop "+name+")")(e.p.PowerOp(ctx, e.seededVM(name), vp.PowerStop))
	}
	must(t, "EnterMaintenance(no running VMs)")(mp.EnterMaintenance(ctx, standalone, false))
	if !e.host(standalone).Runtime.InMaintenanceMode {
		t.Fatal("vcsim standalone host is NOT in maintenance mode")
	}
	// A VM cannot be powered on on a host in maintenance: the fault surfaces.
	task, err = e.p.PowerOp(ctx, e.seededVM("DC0_H0_VM0"), vp.PowerStart)
	wantErr(t, "PowerOp(start) on a host in maintenance", task, err, vp.ErrConflict)

	task, err = mp.EnterMaintenance(ctx, "host-999999", false)
	wantErr(t, "EnterMaintenance(unknown host)", task, err, vp.ErrNotFound)
	task, err = mp.ExitMaintenance(ctx, "host-999999")
	wantErr(t, "ExitMaintenance(unknown host)", task, err, vp.ErrNotFound)
}

// TestLive_Templates: MarkAsTemplate / MarkAsVirtualMachine.
func TestLive_Templates(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	tm := vp.TemplateManager(e.p)

	running := e.seededVM("DC0_H0_VM0")
	task, err := tm.MarkTemplate(ctx, running, true)
	wantErr(t, "MarkTemplate(running VM)", task, err, vp.ErrConflict)
	if e.vm(running).Config.Template {
		t.Fatal("a running VM became a template")
	}

	id := e.createStopped("golden")
	must(t, "MarkTemplate(true)")(tm.MarkTemplate(ctx, id, true))
	if !e.vm(id).Config.Template {
		t.Fatal("vcsim config.template is false after MarkTemplate(true)")
	}
	// The Provider lists it as a template (the label the API filters on).
	tpls, err := e.p.ListVMs(ctx, vp.ListOptions{Labels: map[string]string{"unihv.template": "true"}})
	if err != nil || len(tpls) != 1 || tpls[0].ID != id {
		t.Fatalf("ListVMs(templates) = %d (err %v), want exactly the template", len(tpls), err)
	}
	// Marking again is an idempotent success; a template cannot be powered on.
	must(t, "MarkTemplate(true) again")(tm.MarkTemplate(ctx, id, true))
	task, err = e.p.PowerOp(ctx, id, vp.PowerStart)
	wantErr(t, "PowerOp(start) on a template", task, err, vp.ErrConflict)

	// Clone-from-template yields a regular VM with its own disk.
	task, err = e.p.Clone(ctx, id, vp.CloneSpec{Name: "from-golden"})
	ok(t, "Clone(from template)", task, err)
	fromTpl := e.vm(task.EntityID)
	if fromTpl.Config.Template {
		t.Error("a clone of a template must be a regular VM")
	}
	if diskFile(simDisks(fromTpl)[0]) == diskFile(simDisks(e.vm(id))[0]) {
		t.Error("the clone shares the template's VMDK")
	}

	// Back to a VM: template flag cleared and a resource pool assigned.
	must(t, "MarkTemplate(false)")(tm.MarkTemplate(ctx, id, false))
	back := e.vm(id)
	if back.Config.Template || back.ResourcePool == nil {
		t.Fatalf("after MarkTemplate(false): template=%v pool=%v", back.Config.Template, back.ResourcePool)
	}
	must(t, "PowerOp(start) after unmarking")(e.p.PowerOp(ctx, id, vp.PowerStart))
	if e.power(id) != types.VirtualMachinePowerStatePoweredOn {
		t.Error("the converted VM could not be powered on")
	}

	task, err = tm.MarkTemplate(ctx, "vm-999999", true)
	wantErr(t, "MarkTemplate(missing VM)", task, err, vp.ErrNotFound)
}

// TestLive_Devices: hot-plug on a RUNNING VM — disks, NICs, ISO, plus disk resize.
func TestLive_Devices(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	dm, dr := vp.DeviceManager(e.p), vp.DiskResizer(e.p)
	id := e.seededVM("DC0_C0_RP0_VM1") // powered on
	ds1 := e.refByName("Datastore", "LocalDS_1")
	baseDisks, baseNICs := len(simDisks(e.vm(id))), len(simNICs(e.vm(id)))

	// Attach a disk.
	must(t, "AttachDisk")(dm.AttachDisk(ctx, id, vp.DiskSpec{CapacityGB: 2, StorageID: ds1.Value}))
	disks := simDisks(e.vm(id))
	if len(disks) != baseDisks+1 {
		t.Fatalf("vcsim has %d disks after AttachDisk, want %d", len(disks), baseDisks+1)
	}
	added := disks[len(disks)-1]
	if added.CapacityInKB != 2*1024*1024 || diskDatastore(added) != ds1.Value || !e.fileExists(diskFile(added)) {
		t.Fatalf("attached disk = %d KB on %s (%s)", added.CapacityInKB, diskDatastore(added), diskFile(added))
	}
	if e.power(id) != types.VirtualMachinePowerStatePoweredOn {
		t.Fatal("hot-plug must not power the VM off")
	}
	// The Provider exposes it under a stable id.
	d, err := e.p.GetVM(ctx, id)
	if err != nil || len(d.Disks) != baseDisks+1 {
		t.Fatalf("GetVM after AttachDisk: %d disks (err %v)", len(d.Disks), err)
	}
	diskID := d.Disks[len(d.Disks)-1].ID
	if d.Disks[len(d.Disks)-1].Path != diskFile(added) {
		t.Fatalf("Provider disk %s is not the attached one", diskID)
	}

	// Resize: grow works, shrink / same size is refused.
	must(t, "ResizeDisk(grow)")(dr.ResizeDisk(ctx, id, diskID, 5))
	if got := simDisks(e.vm(id))[baseDisks].CapacityInKB; got != 5*1024*1024 {
		t.Fatalf("after ResizeDisk vcsim capacity = %d KB, want 5 GB", got)
	}
	task, err := dr.ResizeDisk(ctx, id, diskID, 3)
	wantErr(t, "ResizeDisk(shrink)", task, err, vp.ErrInvalidSpec)
	task, err = dr.ResizeDisk(ctx, id, diskID, 5)
	wantErr(t, "ResizeDisk(same size)", task, err, vp.ErrInvalidSpec)
	task, err = dr.ResizeDisk(ctx, id, diskID, 0)
	wantErr(t, "ResizeDisk(zero)", task, err, vp.ErrInvalidSpec)
	task, err = dr.ResizeDisk(ctx, id, id+"-disk-999999", 9)
	wantErr(t, "ResizeDisk(unknown disk)", task, err, vp.ErrNotFound)
	task, err = dr.ResizeDisk(ctx, id, "not-a-disk-id", 9)
	wantErr(t, "ResizeDisk(malformed id)", task, err, vp.ErrInvalidSpec)
	if got := simDisks(e.vm(id))[baseDisks].CapacityInKB; got != 5*1024*1024 {
		t.Fatalf("a refused resize changed the capacity to %d KB", got)
	}

	// Detach: the device is gone, the VMDK is kept.
	must(t, "DetachDisk")(dm.DetachDisk(ctx, id, diskID))
	if got := len(simDisks(e.vm(id))); got != baseDisks {
		t.Fatalf("vcsim has %d disks after DetachDisk, want %d", got, baseDisks)
	}
	if !e.fileExists(diskFile(added)) {
		t.Errorf("DetachDisk destroyed %s; a detach must keep the file", diskFile(added))
	}
	task, err = dm.DetachDisk(ctx, id, diskID)
	wantErr(t, "DetachDisk(already detached)", task, err, vp.ErrNotFound)

	// Re-attach the EXISTING vmdk by path.
	must(t, "AttachDisk(existing vmdk)")(dm.AttachDisk(ctx, id, vp.DiskSpec{SourcePath: diskFile(added)}))
	disks = simDisks(e.vm(id))
	if len(disks) != baseDisks+1 || diskFile(disks[len(disks)-1]) != diskFile(added) {
		t.Fatalf("re-attached disk not found in vcsim (have %d disks)", len(disks))
	}

	// NIC attach / detach.
	must(t, "AttachNIC")(dm.AttachNIC(ctx, id, vp.NICSpec{NetworkID: "VM Network", Model: "e1000e", MAC: "00:50:56:11:22:33"}))
	nics := simNICs(e.vm(id))
	if len(nics) != baseNICs+1 {
		t.Fatalf("vcsim has %d NICs after AttachNIC, want %d", len(nics), baseNICs+1)
	}
	card := nics[len(nics)-1].GetVirtualEthernetCard()
	if _, isE1000e := nics[len(nics)-1].(*types.VirtualE1000e); !isE1000e || card.MacAddress != "00:50:56:11:22:33" {
		t.Errorf("attached NIC = %T mac %q", nics[len(nics)-1], card.MacAddress)
	}
	d, _ = e.p.GetVM(ctx, id)
	nicID := ""
	for _, n := range d.NICs {
		if n.MAC == "00:50:56:11:22:33" {
			nicID = n.ID
			if n.NetworkID != e.refByName("Network", "VM Network").Value || n.Model != "e1000e" {
				t.Errorf("Provider NIC = %+v", n)
			}
		}
	}
	if nicID == "" {
		t.Fatal("the attached NIC is not reported by the Provider")
	}
	// A disk id is not a NIC id.
	task, err = dm.DetachNIC(ctx, id, d.Disks[0].ID)
	wantErr(t, "DetachNIC(disk id)", task, err, vp.ErrInvalidSpec)
	must(t, "DetachNIC")(dm.DetachNIC(ctx, id, nicID))
	if got := len(simNICs(e.vm(id))); got != baseNICs {
		t.Fatalf("vcsim has %d NICs after DetachNIC, want %d", got, baseNICs)
	}
	task, err = dm.DetachNIC(ctx, id, nicID)
	wantErr(t, "DetachNIC(already detached)", task, err, vp.ErrNotFound)
	task, err = dm.AttachNIC(ctx, id, vp.NICSpec{NetworkID: "network-nope"})
	wantErr(t, "AttachNIC(unknown network)", task, err, vp.ErrInvalidSpec)
	task, err = dm.AttachDisk(ctx, id, vp.DiskSpec{})
	wantErr(t, "AttachDisk(no size)", task, err, vp.ErrInvalidSpec)

	// ISO mount / eject.
	cdISO := func() string {
		for _, dev := range e.vm(id).Config.Hardware.Device {
			if cd, isCD := dev.(*types.VirtualCdrom); isCD {
				if b, isISO := cd.Backing.(*types.VirtualCdromIsoBackingInfo); isISO {
					return b.FileName
				}
				return ""
			}
		}
		return "<no cdrom>"
	}
	const iso = "[LocalDS_0] iso/live.iso"
	must(t, "MountISO")(dm.MountISO(ctx, id, iso))
	if got := cdISO(); got != iso {
		t.Fatalf("vcsim CD-ROM media = %q, want %q", got, iso)
	}
	must(t, "UnmountISO")(dm.UnmountISO(ctx, id))
	if got := cdISO(); got != "" {
		t.Fatalf("vcsim CD-ROM media = %q after UnmountISO, want empty drive", got)
	}
	task, err = dm.MountISO(ctx, id, " ")
	wantErr(t, "MountISO(blank path)", task, err, vp.ErrInvalidSpec)

	// Unknown VM for each op.
	task, err = dm.AttachDisk(ctx, "vm-999999", vp.DiskSpec{CapacityGB: 1})
	wantErr(t, "AttachDisk(missing VM)", task, err, vp.ErrNotFound)
	task, err = dm.AttachNIC(ctx, "vm-999999", vp.NICSpec{NetworkID: "VM Network"})
	wantErr(t, "AttachNIC(missing VM)", task, err, vp.ErrNotFound)
	task, err = dm.MountISO(ctx, "vm-999999", iso)
	wantErr(t, "MountISO(missing VM)", task, err, vp.ErrNotFound)
	task, err = dm.UnmountISO(ctx, "vm-999999")
	wantErr(t, "UnmountISO(missing VM)", task, err, vp.ErrNotFound)
}

// TestLive_SetResources: CPU/memory reservation, limit and shares.
func TestLive_SetResources(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	rc := vp.ResourceController(e.p)
	id := e.seededVM("DC0_H0_VM1")

	must(t, "SetResources")(rc.SetResources(ctx, id, vp.ResourceSpec{
		CPUShares: 4000, CPUReservationMHz: 250, CPULimitMHz: 1500,
		MemoryShares: 800, MemoryReservationMB: 16, MemoryLimitMB: 32,
	}))
	sim := e.vm(id)
	ca, ma := sim.Config.CpuAllocation, sim.Config.MemoryAllocation
	if ca == nil || ca.Shares == nil || ca.Shares.Shares != 4000 || ca.Shares.Level != types.SharesLevelCustom ||
		ca.Reservation == nil || *ca.Reservation != 250 || ca.Limit == nil || *ca.Limit != 1500 {
		t.Errorf("vcsim CPU allocation = %+v", ca)
	}
	if ma == nil || ma.Shares == nil || ma.Shares.Shares != 800 || ma.Reservation == nil || *ma.Reservation != 16 ||
		ma.Limit == nil || *ma.Limit != 32 {
		t.Errorf("vcsim memory allocation = %+v", ma)
	}
	task, err := rc.SetResources(ctx, id, vp.ResourceSpec{CPULimitMHz: -5})
	wantErr(t, "SetResources(negative)", task, err, vp.ErrInvalidSpec)
	task, err = rc.SetResources(ctx, "vm-999999", vp.ResourceSpec{CPUShares: 10})
	wantErr(t, "SetResources(missing VM)", task, err, vp.ErrNotFound)
}

// TestLive_OptionalInterfacesAreGated: an optional operation is refused unless its
// capability bit is advertised AND the backend is the real one.
func TestLive_OptionalInterfacesAreGated(t *testing.T) {
	ctx := ctxT(t)
	call := func(p *Provider) map[string]error {
		out := map[string]error{}
		_, out["DeleteSnapshot"] = p.DeleteSnapshot(ctx, "vm-101", "s")
		_, out["EnterMaintenance"] = p.EnterMaintenance(ctx, "host-11", false)
		_, out["ExitMaintenance"] = p.ExitMaintenance(ctx, "host-11")
		_, out["ResizeDisk"] = p.ResizeDisk(ctx, "vm-101", "vm-101-disk-0", 100)
		_, out["MarkTemplate"] = p.MarkTemplate(ctx, "vm-101", true)
		_, out["SetResources"] = p.SetResources(ctx, "vm-101", vp.ResourceSpec{CPUShares: 1})
		_, out["AttachDisk"] = p.AttachDisk(ctx, "vm-101", vp.DiskSpec{CapacityGB: 1})
		_, out["DetachDisk"] = p.DetachDisk(ctx, "vm-101", "vm-101-disk-0")
		_, out["AttachNIC"] = p.AttachNIC(ctx, "vm-101", vp.NICSpec{NetworkID: "network-1"})
		_, out["DetachNIC"] = p.DetachNIC(ctx, "vm-101", "vm-101-nic-0")
		_, out["MountISO"] = p.MountISO(ctx, "vm-101", "[ds] a.iso")
		_, out["UnmountISO"] = p.UnmountISO(ctx, "vm-101")
		return out
	}
	// In-memory simulator, even with every bit forced on: not implemented there.
	sim := New("esxi-sim", WithCaps(LiveCaps))
	defer sim.Close()
	for op, err := range call(sim) {
		if !errors.Is(err, vp.ErrUnsupported) {
			t.Errorf("simulator backend: %s = %v, want ErrUnsupported", op, err)
		}
	}
	if sim.Capabilities().Has(vp.CapHotPlug) != LiveCaps.Has(vp.CapHotPlug) {
		t.Fatal("unexpected caps override")
	}
	if New("esxi-default").Capabilities().Has(vp.CapHotPlug | vp.CapMaintenance) {
		t.Error("the default (simulator) provider must not advertise live-only capabilities")
	}

	// Live backend with the extension bits withheld (read-only style matrix).
	e := newVCEnv(t)
	e.p.caps = vp.CapListVMs | vp.CapGetVM
	for op, err := range call(e.p) {
		if !errors.Is(err, vp.ErrUnsupported) {
			t.Errorf("live backend without the capability: %s = %v, want ErrUnsupported", op, err)
		}
	}
}

// TestMapVimErr pins the vim fault -> contract sentinel mapping for the three ways a
// fault reaches the client.
func TestMapVimErr(t *testing.T) {
	e := newVCEnv(t)
	ctx := ctxT(t)
	c := e.lb.client.Client

	// SOAP fault on a missing object.
	_, err := object.NewVirtualMachine(c, vmRef("vm-999999")).PowerOn(ctx)
	if err == nil || !errors.Is(mapVimErr(err), vp.ErrNotFound) {
		t.Errorf("missing object: %v -> %v, want ErrNotFound", err, mapVimErr(err))
	}
	// Task fault: powering on a running VM.
	task, err := object.NewVirtualMachine(c, vmRef(e.seededVM("DC0_H0_VM0"))).PowerOn(ctx)
	if err != nil {
		t.Fatalf("PowerOn call: %v", err)
	}
	err = task.Wait(ctx)
	if err == nil || !errors.Is(mapVimErr(err), vp.ErrConflict) {
		t.Errorf("InvalidPowerState task fault: %v -> %v, want ErrConflict", err, mapVimErr(err))
	}
	if !strings.Contains(mapVimErr(err).Error(), err.Error()) {
		t.Errorf("the mapped error lost the vSphere detail: %v", mapVimErr(err))
	}
	// Plain errors pass through untouched; nil stays nil.
	plain := errors.New("dial tcp: connection refused")
	if mapVimErr(plain) != plain || mapVimErr(nil) != nil {
		t.Error("mapVimErr must not rewrite non-vim errors")
	}
}
