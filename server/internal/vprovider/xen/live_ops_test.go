// live_ops_test.go drives every LIVE XAPI operation through the public Provider
// (constructed by the production NewLive) against the stateful fake XAPI
// (fake_xapi_test.go) and asserts the REAL effect on the fake's records, plus the
// negative paths: a XAPI Failure must surface as an error mapped to the right
// contract sentinel, and must leave no partial state behind.
package xen

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func newLiveTest(t *testing.T) (*fakeXAPI, *Provider) {
	t.Helper()
	f := newFakeXAPI(t)
	p, err := NewLive("xen-live", f.url(), "root", "pass", true)
	if err != nil {
		t.Fatalf("NewLive: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return f, p
}

// result carries a (task, err) pair so a call can be passed straight to ok().
type result struct {
	task *vp.Task
	err  error
}

// nil2 wraps the two return values of a provider call: ok(t, nil2(p.X(...))).
func nil2(task *vp.Task, err error) result { return result{task, err} }

// ok asserts the operation really succeeded and returns its task.
func ok(t *testing.T, r result) *vp.Task {
	t.Helper()
	if r.err != nil {
		t.Fatalf("unexpected error: %v", r.err)
	}
	if r.task == nil || r.task.State != vp.TaskSucceeded {
		t.Fatalf("expected a succeeded task, got %+v", r.task)
	}
	return r.task
}

// fails asserts the operation returned NO task and an error matching the sentinel.
func fails(t *testing.T, task *vp.Task, err, sentinel error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %v, got success (task %+v)", sentinel, task)
	}
	if task != nil {
		t.Errorf("a failed operation must not return a task, got %+v", task)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want it to match %v", err, sentinel)
	}
}

func ptr[T any](v T) *T { return &v }

func gib(n int64) string { return strconv.FormatInt(n*fkGiB, 10) }

func TestLive_Capabilities(t *testing.T) {
	_, p := newLiveTest(t)
	caps := p.Capabilities()
	if caps != LiveCaps {
		t.Fatalf("live provider caps = %v, want LiveCaps", caps)
	}
	for name, bit := range map[string]vp.CapabilityMatrix{
		"metrics": vp.CapMetrics, "clone": vp.CapClone, "migrate": vp.CapMigrate, "export": vp.CapExport,
		"events": vp.CapEvents, "snapshot": vp.CapSnapshot, "maintenance": vp.CapMaintenance,
		"templates": vp.CapTemplates, "disk_resize": vp.CapDiskResize, "hotplug": vp.CapHotPlug,
	} {
		if !caps.Has(bit) {
			t.Errorf("LiveCaps must advertise %s", name)
		}
	}
	// Not implemented for XAPI: must NOT be advertised.
	for name, bit := range map[string]vp.CapabilityMatrix{
		"console": vp.CapConsole, "network_write": vp.CapNetworkWrite, "storage_write": vp.CapStorageWrite,
		"guest_agent": vp.CapGuestAgent, "resource_control": vp.CapResourceControl, "disk_qos": vp.CapDiskQoS,
		"storage_migrate": vp.CapStorageMigrate, "disk_import": vp.CapDiskImport,
	} {
		if caps.Has(bit) {
			t.Errorf("LiveCaps must not advertise %s", name)
		}
	}
	// The simulator never advertises the live-only extensions.
	sim := New("sim")
	if _, err := sim.EnterMaintenance(context.Background(), "OpaqueRef:host-1", false); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("simulator EnterMaintenance = %v, want ErrUnsupported", err)
	}
}

func TestLive_Inventory(t *testing.T) {
	_, p := newLiveTest(t)
	ctx := context.Background()

	hs, err := p.HealthCheck(ctx)
	if err != nil || !hs.Healthy || hs.Version != "8.3" {
		t.Fatalf("HealthCheck = %+v, %v", hs, err)
	}

	hosts, err := p.ListHosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 {
		t.Fatalf("hosts = %+v", hosts)
	}
	h1 := hosts[0]
	if h1.ID != fkHost1 || h1.Name != "xcp-host-1" || h1.State != vp.NodeUp || h1.CPUCores != 16 ||
		h1.MemoryMB != 64*1024 || h1.MemUsedMB != 16*1024 || h1.VMCount != 1 || h1.ClusterID != fkPool {
		t.Errorf("host-1 normalized wrong: %+v", h1)
	}
	if hosts[1].VMCount != 0 {
		t.Errorf("host-2 VMCount = %d, want 0", hosts[1].VMCount)
	}

	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]vp.VM{}
	for _, v := range vms {
		byID[v.ID] = v
	}
	if len(vms) != 3 || byID[fkTmpl].ID != "" {
		t.Fatalf("expected run+halt+dom0 (built-in template hidden), got %d: %+v", len(vms), vms)
	}
	run := byID[fkVMRun]
	if run.Name != "prod-web-01" || run.State != vp.StateRunning || run.StateRaw != "Running" ||
		run.VCPUs != 4 || run.MemoryMB != 4096 || run.HostID != fkHost1 || run.ClusterID != fkPool ||
		run.Firmware != vp.FirmwareUEFI || run.GuestOS != "Debian GNU/Linux 12 (bookworm)" ||
		run.Labels["team"] != "web" || run.Protected {
		t.Errorf("running VM normalized wrong: %+v", run)
	}
	if !reflect.DeepEqual(run.IPAddresses, []string{"10.0.0.11", "fe80::1"}) {
		t.Errorf("guest IPs = %v", run.IPAddresses)
	}
	if len(run.Disks) != 1 || run.Disks[0].CapacityGB != 20 || run.Disks[0].StorageID != fkSR ||
		run.Disks[0].Label != "0" || run.Disks[0].Path == "" {
		t.Errorf("disk detail (from VBD+VDI records) wrong: %+v", run.Disks)
	}
	if len(run.NICs) != 1 || run.NICs[0].MAC != "aa:bb:cc:00:00:01" || run.NICs[0].NetworkID != fkNet1 || !run.NICs[0].Connected {
		t.Errorf("NIC detail (from VIF record) wrong: %+v", run.NICs)
	}
	if halt := byID[fkVMHalt]; halt.State != vp.StateStopped || halt.HostID != "" || halt.Firmware != vp.FirmwareBIOS {
		t.Errorf("halted VM normalized wrong: %+v", halt)
	}
	if !byID[fkDom0].Protected {
		t.Error("control domain must be Protected")
	}

	stopped, err := p.ListVMs(ctx, vp.ListOptions{State: vp.StateStopped})
	if err != nil || len(stopped) != 1 || stopped[0].ID != fkVMHalt {
		t.Errorf("state filter: %+v, %v", stopped, err)
	}

	d, err := p.GetVM(ctx, fkVMRun)
	if err != nil || d.ID != fkVMRun || len(d.Disks) != 1 || len(d.NICs) != 1 || len(d.Raw) == 0 {
		t.Errorf("GetVM: %+v, %v", d, err)
	}
	if _, err := p.GetVM(ctx, "OpaqueRef:nope"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM(unknown) = %v, want ErrNotFound", err)
	}
	if _, err := p.GetVM(ctx, fkTmpl); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM(built-in template) = %v, want ErrNotFound", err)
	}

	cl, err := p.ListClusters(ctx)
	if err != nil || len(cl) != 1 || cl[0].ID != fkPool || cl[0].Name != "xcp-pool" ||
		!reflect.DeepEqual(cl[0].HostIDs, []string{fkHost1, fkHost2}) {
		t.Errorf("clusters: %+v, %v", cl, err)
	}

	srs, err := p.ListStorage(ctx)
	if err != nil || len(srs) != 3 {
		t.Fatalf("storage: %+v, %v", srs, err)
	}
	for _, sr := range srs {
		switch sr.ID {
		case fkSR:
			// 30 GiB are used by the two seeded disks
			if sr.Type != "nfs" || sr.CapacityGB != 500 || sr.FreeGB != 470 || !sr.Accessible ||
				!reflect.DeepEqual(sr.HostIDs, []string{fkHost1, fkHost2}) {
				t.Errorf("main SR wrong: %+v", sr)
			}
		case fkSRSmall:
			if sr.Accessible || len(sr.HostIDs) != 0 {
				t.Errorf("SR with a detached PBD must not be accessible: %+v", sr)
			}
		}
	}

	nets, err := p.ListNetworks(ctx)
	if err != nil || len(nets) != 2 {
		t.Fatalf("networks: %+v, %v", nets, err)
	}
	for _, n := range nets {
		if n.ID == fkNetVLAN && (n.VLAN != 42 || n.Type != "vlan") {
			t.Errorf("VLAN network (from PIF record) wrong: %+v", n)
		}
		if n.ID == fkNet1 && (n.VLAN != 0 || n.Type != "bridge") {
			t.Errorf("bridge network wrong: %+v", n)
		}
	}

	top, err := p.GetClusterTopology(ctx, fkPool)
	if err != nil || len(top.Nodes) != 2 || top.Placement[fkVMRun] != fkHost1 {
		t.Errorf("topology: %+v, %v", top, err)
	}
	if _, ok := top.Placement[fkVMHalt]; ok {
		t.Error("a halted VM is not placed on any host")
	}
	if _, err := p.GetClusterTopology(ctx, "OpaqueRef:other"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("topology(unknown) = %v", err)
	}
	if _, err := p.NodeState(ctx, "OpaqueRef:nope"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("NodeState(unknown) = %v", err)
	}
}

// A failing inventory call must be an ERROR, never an empty list.
func TestLive_InventoryFailureIsAnError(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	for _, method := range []string{"VM.get_all_records", "VBD.get_all_records", "VDI.get_all_records",
		"VIF.get_all_records", "VM_guest_metrics.get_all_records"} {
		f.failNext(method, "INTERNAL_ERROR", "database unavailable")
		vms, err := p.ListVMs(ctx, vp.ListOptions{})
		if err == nil || vms != nil {
			t.Errorf("%s failing: ListVMs = %v, %v; want nil + error", method, vms, err)
		} else if !strings.Contains(err.Error(), "INTERNAL_ERROR") {
			t.Errorf("%s failing: error lost the XAPI code: %v", method, err)
		}
	}
	checks := map[string]func() (int, error){
		"host.get_all_records":         func() (int, error) { v, err := p.ListHosts(ctx); return len(v), err },
		"host_metrics.get_all_records": func() (int, error) { v, err := p.ListHosts(ctx); return len(v), err },
		"SR.get_all_records":           func() (int, error) { v, err := p.ListStorage(ctx); return len(v), err },
		"PBD.get_all_records":          func() (int, error) { v, err := p.ListStorage(ctx); return len(v), err },
		"network.get_all_records":      func() (int, error) { v, err := p.ListNetworks(ctx); return len(v), err },
		"pool.get_all_records":         func() (int, error) { v, err := p.ListClusters(ctx); return len(v), err },
	}
	for method, fn := range checks {
		f.failNext(method, "INTERNAL_ERROR", "database unavailable")
		if n, err := fn(); err == nil || n != 0 {
			t.Errorf("%s failing: got %d items and err=%v; want an error", method, n, err)
		}
	}
	// and it recovers once XAPI answers again
	if vms, err := p.ListVMs(ctx, vp.ListOptions{}); err != nil || len(vms) != 3 {
		t.Errorf("after recovery: %d VMs, %v", len(vms), err)
	}
}
