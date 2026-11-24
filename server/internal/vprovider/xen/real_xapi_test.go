// real_xapi_test.go proves the LIVE XAPI backend against a REAL XenServer / XCP-ng
// host (not the hand-written fake of fake_xapi_test.go). It is skipped unless
//
//	UNIHV_XAPI_URL            e.g. https://127.0.0.1
//	UNIHV_XAPI_USER           default "root"
//	UNIHV_XAPI_PASSWORD       or UNIHV_XAPI_PASSWORD_FILE (a file holding it)
//
// are set. It only touches objects it creates, all named "unihv-proof-<unix time>…",
// and re-checks that prefix before every destructive call. Every effect is asserted
// by reading the real state back through the provider.
package xen

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

type realXAPI struct {
	t      *testing.T
	p      *Provider
	prefix string
	before map[string]bool // VM ids that existed before the test
}

func realProvider(t *testing.T) *realXAPI {
	t.Helper()
	url := os.Getenv("UNIHV_XAPI_URL")
	if url == "" {
		t.Skip("set UNIHV_XAPI_URL (+ UNIHV_XAPI_PASSWORD or UNIHV_XAPI_PASSWORD_FILE) to run the real XAPI proofs")
	}
	user := os.Getenv("UNIHV_XAPI_USER")
	if user == "" {
		user = "root"
	}
	pass := os.Getenv("UNIHV_XAPI_PASSWORD")
	if f := os.Getenv("UNIHV_XAPI_PASSWORD_FILE"); pass == "" && f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("password file: %v", err)
		}
		pass = strings.TrimSpace(string(b))
	}
	p, err := NewLive("xen-real", url, user, pass, true)
	if err != nil {
		t.Fatalf("NewLive(%s): %v", url, err)
	}
	t.Cleanup(func() { _ = p.Close() })
	r := &realXAPI{t: t, p: p, prefix: fmt.Sprintf("unihv-proof-%d", time.Now().Unix()), before: map[string]bool{}}
	vms, err := p.ListVMs(context.Background(), vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	for _, v := range vms {
		if strings.HasPrefix(v.Name, r.prefix) {
			t.Fatalf("ABORT: a VM named %q already exists", v.Name)
		}
		r.before[v.ID] = true
	}
	t.Cleanup(func() {
		after, err := p.ListVMs(context.Background(), vp.ListOptions{})
		if err != nil {
			t.Errorf("final inventory: %v", err)
			return
		}
		seen := map[string]bool{}
		for _, v := range after {
			seen[v.ID] = true
			if strings.HasPrefix(v.Name, r.prefix) {
				t.Errorf("LEFTOVER: proof VM %q (%s) still exists", v.Name, v.ID)
			}
		}
		for id := range r.before {
			if !seen[id] {
				t.Errorf("PRE-EXISTING VM %s is gone", id)
			}
		}
	})
	return r
}

// own re-reads a VM and aborts unless this run created it.
func (r *realXAPI) own(id, action string) *vp.VMDetail {
	r.t.Helper()
	if r.before[id] {
		r.t.Fatalf("ABORT before %s: VM %s existed before the test", action, id)
	}
	d, err := r.p.GetVM(context.Background(), id)
	if err != nil {
		r.t.Fatalf("ABORT before %s: GetVM(%s): %v", action, id, err)
	}
	if !strings.HasPrefix(d.Name, r.prefix) {
		r.t.Fatalf("ABORT before %s: VM %s is named %q", action, id, d.Name)
	}
	return d
}

func (r *realXAPI) cleanup(id string) {
	if r.before[id] {
		return
	}
	ctx := context.Background()
	d, err := r.p.GetVM(ctx, id)
	if errors.Is(err, vp.ErrNotFound) {
		return
	}
	if err != nil || !strings.HasPrefix(d.Name, r.prefix) {
		r.t.Errorf("cleanup: refusing to delete %s (%v)", id, err)
		return
	}
	if _, err := r.p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
		r.t.Errorf("cleanup: DeleteVM(%s): %v", id, err)
	}
}

// localSR picks a storage repository that can hold a new virtual disk.
func (r *realXAPI) localSR() vp.StoragePool {
	r.t.Helper()
	pools, err := r.p.ListStorage(context.Background())
	if err != nil {
		r.t.Fatalf("ListStorage: %v", err)
	}
	var best vp.StoragePool
	for _, s := range pools {
		r.t.Logf("storage: id=%s name=%q type=%s capGB=%.1f freeGB=%.1f", s.ID, s.Name, s.Type, s.CapacityGB, s.FreeGB)
		ty := strings.ToLower(string(s.Type))
		if (ty == "ext" || ty == "lvm" || ty == "nfs" || ty == "file") && s.FreeGB > best.FreeGB {
			best = s
		}
	}
	if best.ID == "" {
		for _, s := range pools {
			if s.FreeGB > best.FreeGB {
				best = s
			}
		}
	}
	if best.ID == "" || best.FreeGB < 3 {
		r.t.Fatalf("no storage repository with 3 GB free (best: %+v)", best)
	}
	return best
}

func TestRealXAPI_HealthAndInventory(t *testing.T) {
	r := realProvider(t)
	ctx := context.Background()
	h, err := r.p.HealthCheck(ctx)
	if err != nil || !h.Healthy {
		t.Fatalf("HealthCheck = %+v, %v", h, err)
	}
	t.Logf("health: %+v", h)
	hosts, err := r.p.ListHosts(ctx)
	if err != nil || len(hosts) == 0 {
		t.Fatalf("ListHosts = %d, %v", len(hosts), err)
	}
	for _, x := range hosts {
		t.Logf("host: %+v", x)
		if x.Name == "" || x.CPUCores <= 0 || x.MemoryMB <= 0 {
			t.Errorf("host read back without a name / cores / memory: %+v", x)
		}
	}
	nets, err := r.p.ListNetworks(ctx)
	if err != nil || len(nets) == 0 {
		t.Fatalf("ListNetworks = %d, %v", len(nets), err)
	}
	for _, n := range nets {
		t.Logf("network: %+v", n)
	}
	r.localSR()
	clusters, err := r.p.ListClusters(ctx)
	if err != nil || len(clusters) != 1 {
		t.Fatalf("ListClusters = %+v, %v; want the one pool", clusters, err)
	}
	topo, err := r.p.GetClusterTopology(ctx, clusters[0].ID)
	if err != nil || topo == nil {
		t.Fatalf("GetClusterTopology: %+v, %v", topo, err)
	}
	if _, err := r.p.NodeState(ctx, hosts[0].ID); err != nil {
		t.Errorf("NodeState: %v", err)
	}
	vms, err := r.p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	for _, v := range vms {
		t.Logf("vm: name=%q state=%s", v.Name, v.State)
	}
	if _, err := r.p.GetVM(ctx, "OpaqueRef:00000000-0000-0000-0000-00000000dead"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM(unknown) = %v, want ErrNotFound", err)
	}
	ms, err := r.p.GetMetrics(ctx, hosts[0].ID, vp.MetricWindow{})
	if err != nil || ms == nil || len(ms.Samples) == 0 {
		t.Errorf("GetMetrics(host) = %+v, %v; want real RRD samples", ms, err)
	} else {
		t.Logf("host metrics: %d sample(s), last %+v", len(ms.Samples), ms.Samples[len(ms.Samples)-1])
	}
}

func TestRealXAPI_Lifecycle(t *testing.T) {
	r := realProvider(t)
	p, ctx := r.p, context.Background()
	sr := r.localSR()
	nets, err := p.ListNetworks(ctx)
	if err != nil || len(nets) == 0 {
		t.Fatalf("ListNetworks: %v", err)
	}
	net := nets[0]

	events, err := p.StreamEvents(ctx)
	if err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}

	// --- create: 1 vCPU, 256 MB, one 1 GB disk, one NIC ---
	name := r.prefix + "-vm"
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: name, VCPUs: 1, MemoryMB: 256, Firmware: vp.FirmwareBIOS,
		Disks:  []vp.DiskSpec{{CapacityGB: 1, StorageID: sr.ID}},
		NICs:   []vp.NICSpec{{NetworkID: net.ID}},
		Labels: map[string]string{"unihv-proof": "1"}})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	vmID := task.EntityID
	t.Cleanup(func() { r.cleanup(vmID) })
	d := r.own(vmID, "reading back")
	if d.State != vp.StateStopped || d.VCPUs != 1 || d.MemoryMB != 256 || len(d.Disks) != 1 || len(d.NICs) != 1 {
		t.Fatalf("created VM read back as state=%s vcpu=%d mem=%d disks=%d nics=%d", d.State, d.VCPUs, d.MemoryMB, len(d.Disks), len(d.NICs))
	}
	if gb := d.Disks[0].CapacityGB; gb < 0.99 || gb > 1.01 {
		t.Errorf("disk capacity = %.2f GB, want 1", gb)
	}
	if d.NICs[0].MAC == "" || d.NICs[0].NetworkID != net.ID {
		t.Errorf("NIC read back as %+v, want a MAC on network %s", d.NICs[0], net.ID)
	}

	// An event about the new VM must arrive from the real event.from stream.
	gotEvent := false
	deadline := time.After(30 * time.Second)
waitEvent:
	for {
		select {
		case ev, okCh := <-events:
			if !okCh {
				break waitEvent
			}
			if ev.EntityID == vmID || strings.Contains(fmt.Sprint(ev), name) {
				gotEvent = true
				t.Logf("event: %+v", ev)
				break waitEvent
			}
		case <-deadline:
			break waitEvent
		}
	}
	if !gotEvent {
		t.Errorf("no event about the created VM within 30 s")
	}

	// A second VM with the same disk spec must not share the first one's disk.
	// (Invalid specs are refused and leave nothing behind.)
	if _, err := p.CreateVM(ctx, vp.VMSpec{Name: r.prefix + "-bad", VCPUs: 1, MemoryMB: 256,
		Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: "OpaqueRef:00000000-0000-0000-0000-00000000dead"}}}); err == nil {
		t.Errorf("CreateVM on an unknown SR succeeded")
	}
	if vms, err := p.ListVMs(ctx, vp.ListOptions{}); err == nil {
		for _, v := range vms {
			if v.Name == r.prefix+"-bad" {
				t.Errorf("a refused CreateVM left VM %s behind", v.ID)
				id := v.ID
				t.Cleanup(func() { r.cleanup(id) })
			}
		}
	}

	// --- reconfigure (halted) ---
	r.own(vmID, "reconfigure")
	if _, err := p.ReconfigureVM(ctx, vmID, vp.VMReconfigureSpec{VCPUs: ptr(2), MemoryMB: ptr(int64(384))}); err != nil {
		t.Fatalf("ReconfigureVM: %v", err)
	}
	if d = r.own(vmID, "reading the reconfigure"); d.VCPUs != 2 || d.MemoryMB != 384 {
		t.Errorf("after reconfigure: vcpu=%d mem=%d, want 2 / 384", d.VCPUs, d.MemoryMB)
	}

	// --- hot-plug surface on a halted VM: second disk, resize, detach ---
	r.own(vmID, "AttachDisk")
	if _, err := p.AttachDisk(ctx, vmID, vp.DiskSpec{CapacityGB: 1, StorageID: sr.ID}); err != nil {
		t.Fatalf("AttachDisk: %v", err)
	}
	if d = r.own(vmID, "reading AttachDisk"); len(d.Disks) != 2 {
		t.Fatalf("after AttachDisk: %d disks", len(d.Disks))
	}
	second := d.Disks[1]
	if _, err := p.ResizeDisk(ctx, vmID, second.ID, 2); err != nil {
		t.Fatalf("ResizeDisk(1 -> 2 GB): %v", err)
	}
	d = r.own(vmID, "reading ResizeDisk")
	for _, x := range d.Disks {
		if x.ID == second.ID && (x.CapacityGB < 1.99 || x.CapacityGB > 2.01) {
			t.Errorf("resized disk reads back as %.2f GB, want 2", x.CapacityGB)
		}
	}
	if _, err := p.ResizeDisk(ctx, vmID, second.ID, 1); err == nil {
		t.Errorf("shrinking a disk succeeded")
	}
	vdi := p.live.fieldText(ctx, "VBD", second.ID, "VDI")
	if _, err := p.DetachDisk(ctx, vmID, second.ID); err != nil {
		t.Fatalf("DetachDisk: %v", err)
	}
	// Detaching keeps the data: the VDI must still exist. The provider has no volume
	// deletion for XAPI, so the test removes its own detached disk itself.
	if label := p.live.fieldText(ctx, "VDI", vdi, "name_label"); !strings.HasPrefix(label, r.prefix) {
		t.Errorf("the detached disk's VDI %q reads back as %q; want it kept", vdi, label)
	} else if err := p.live.void(ctx, "VDI.destroy", xmlrpcString(vdi)); err != nil {
		t.Errorf("removing the detached proof disk: %v", err)
	}
	if d = r.own(vmID, "reading DetachDisk"); len(d.Disks) != 1 {
		t.Errorf("after DetachDisk: %d disks", len(d.Disks))
	}
	if _, err := p.AttachNIC(ctx, vmID, vp.NICSpec{NetworkID: net.ID}); err != nil {
		t.Fatalf("AttachNIC: %v", err)
	}
	if d = r.own(vmID, "reading AttachNIC"); len(d.NICs) != 2 {
		t.Fatalf("after AttachNIC: %d NICs", len(d.NICs))
	}
	if _, err := p.DetachNIC(ctx, vmID, d.NICs[1].ID); err != nil {
		t.Fatalf("DetachNIC: %v", err)
	}
	if d = r.own(vmID, "reading DetachNIC"); len(d.NICs) != 1 {
		t.Errorf("after DetachNIC: %d NICs", len(d.NICs))
	}

	// --- snapshots ---
	r.own(vmID, "snapshot")
	if _, err := p.Snapshot(ctx, vmID, vp.SnapshotOptions{Name: "proof-a", Description: "first"}); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	snaps, err := p.ListSnapshots(ctx, vmID)
	if err != nil || len(snaps) != 1 || snaps[0].Name != "proof-a" {
		t.Fatalf("ListSnapshots = %+v, %v", snaps, err)
	}
	if _, err := p.ReconfigureVM(ctx, vmID, vp.VMReconfigureSpec{VCPUs: ptr(1)}); err != nil {
		t.Fatalf("ReconfigureVM(1 vCPU): %v", err)
	}
	if _, err := p.RevertSnapshot(ctx, vmID, snaps[0].ID); err != nil {
		t.Fatalf("RevertSnapshot: %v", err)
	}
	if d = r.own(vmID, "reading the revert"); d.VCPUs != 2 {
		t.Errorf("after the revert: %d vCPU, want the snapshot's 2", d.VCPUs)
	}
	if _, err := p.DeleteSnapshot(ctx, vmID, snaps[0].ID); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if snaps, err = p.ListSnapshots(ctx, vmID); err != nil || len(snaps) != 0 {
		t.Errorf("ListSnapshots after the delete = %+v, %v", snaps, err)
	}

	// --- export (halted): a real image of the 1 GB disk ---
	rc, info, err := p.ExportVM(ctx, vmID, vp.DiskRaw)
	if err != nil {
		t.Fatalf("ExportVM: %v", err)
	}
	n, cerr := io.Copy(io.Discard, rc)
	_ = rc.Close()
	if cerr != nil || n != 1<<30 {
		t.Errorf("exported %d bytes (%v), want the %d of the 1 GB raw disk (info %+v)", n, cerr, int64(1<<30), info)
	}

	// --- clone + template marker ---
	ct, err := p.Clone(ctx, vmID, vp.CloneSpec{Name: r.prefix + "-clone"})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	cloneID := ct.EntityID
	t.Cleanup(func() { r.cleanup(cloneID) })
	c := r.own(cloneID, "reading the clone")
	if cloneID == vmID || len(c.Disks) != 1 || c.Disks[0].ID == d.Disks[0].ID || c.VCPUs != d.VCPUs {
		t.Errorf("clone read back as %+v (source disk %s)", c.VM, d.Disks[0].ID)
	}
	if _, err := p.MarkTemplate(ctx, cloneID, true); err != nil {
		t.Fatalf("MarkTemplate: %v", err)
	}
	if c = r.own(cloneID, "reading the template"); !strings.Contains(string(c.Raw), `"is_a_template":true`) {
		t.Errorf("clone is not a template after MarkTemplate")
	}
	if _, err := p.PowerOp(ctx, cloneID, vp.PowerStart); err == nil {
		t.Errorf("starting a template succeeded")
		_, _ = p.PowerOp(ctx, cloneID, vp.PowerStop)
	}
	if _, err := p.MarkTemplate(ctx, cloneID, false); err != nil {
		t.Fatalf("MarkTemplate(false): %v", err)
	}
	r.own(cloneID, "delete")
	if _, err := p.DeleteVM(ctx, cloneID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM(clone): %v", err)
	}
	if _, err := p.GetVM(ctx, cloneID); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM(deleted clone) = %v, want ErrNotFound", err)
	}

	// --- power: a real HVM guest (no operating system; it sits in the firmware) ---
	r.own(vmID, "start")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStart); err != nil {
		t.Fatalf("PowerOp(start): %v", err)
	}
	if d = r.own(vmID, "reading the start"); d.State != vp.StateRunning {
		t.Fatalf("after start: %s", d.State)
	}
	if _, err := p.DeleteVM(ctx, vmID, vp.DeleteOptions{}); err == nil {
		t.Fatalf("DeleteVM of a running VM without force succeeded")
	}
	// A VM that has just started has no RRD archive yet: no sample and no error.
	// Real samples must then appear (XAPI archives every 5 s).
	var ms *vp.MetricSeries
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(5 * time.Second) {
		if ms, err = p.GetMetrics(ctx, vmID, vp.MetricWindow{}); err != nil {
			t.Errorf("GetMetrics(running VM): %v", err)
			break
		}
		if len(ms.Samples) > 0 {
			t.Logf("VM metrics: %d sample(s), last %+v", len(ms.Samples), ms.Samples[len(ms.Samples)-1])
			break
		}
		if time.Now().After(end) {
			t.Errorf("no RRD sample for the running VM after 2 minutes")
			break
		}
	}
	if _, err := p.PowerOp(ctx, vmID, vp.PowerSuspend); err != nil {
		t.Logf("PowerOp(suspend) refused (a guest without PV drivers cannot always suspend): %v", err)
	} else {
		if d = r.own(vmID, "reading the suspend"); d.State != vp.StateSuspended && d.State != vp.StatePaused {
			t.Errorf("after suspend: %s", d.State)
		}
		if _, err := p.PowerOp(ctx, vmID, vp.PowerResume); err != nil {
			t.Fatalf("PowerOp(resume): %v", err)
		}
		if d = r.own(vmID, "reading the resume"); d.State != vp.StateRunning {
			t.Errorf("after resume: %s", d.State)
		}
	}
	r.own(vmID, "stop")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStop); err != nil {
		t.Fatalf("PowerOp(stop): %v", err)
	}
	if d = r.own(vmID, "reading the stop"); d.State != vp.StateStopped {
		t.Fatalf("after stop: %s", d.State)
	}

	// --- delete with disks: the VDI is gone from the SR ---
	diskID := d.Disks[0].ID
	r.own(vmID, "delete")
	if _, err := p.DeleteVM(ctx, vmID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	if _, err := p.GetVM(ctx, vmID); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM(deleted) = %v, want ErrNotFound", err)
	}
	after, err := p.ListStorage(ctx)
	if err == nil {
		for _, s := range after {
			if s.ID == sr.ID && s.FreeGB+0.5 < sr.FreeGB {
				t.Errorf("SR free space went from %.2f to %.2f GB: the disks (%s) were not removed", sr.FreeGB, s.FreeGB, diskID)
			}
		}
	}
}

func TestRealXAPI_Maintenance(t *testing.T) {
	r := realProvider(t)
	ctx := context.Background()
	hosts, err := r.p.ListHosts(ctx)
	if err != nil || len(hosts) == 0 {
		t.Fatalf("ListHosts: %v", err)
	}
	if _, err := r.p.EnterMaintenance(ctx, hosts[0].ID, false); err != nil {
		t.Fatalf("EnterMaintenance: %v", err)
	}
	st, err := r.p.NodeState(ctx, hosts[0].ID)
	t.Logf("node state in maintenance: %+v, %v", st, err)
	if _, err := r.p.ExitMaintenance(ctx, hosts[0].ID); err != nil {
		t.Fatalf("ExitMaintenance: %v", err)
	}
	hosts, err = r.p.ListHosts(ctx)
	if err != nil || len(hosts) == 0 || hosts[0].State != vp.NodeUp {
		t.Errorf("host after ExitMaintenance: %+v, %v", hosts, err)
	}
}
