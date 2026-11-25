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
	// While the disk is attached its volume must be refused by DeleteVolume.
	r.ownVolume(sr.ID, second.Path, "the refused DeleteVolume")
	if _, err := p.DeleteVolume(ctx, sr.ID, second.Path); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("DeleteVolume of an attached disk = %v, want ErrConflict", err)
	}
	if d = r.own(vmID, "reading the refused DeleteVolume"); len(d.Disks) != 2 {
		t.Fatalf("a refused DeleteVolume removed a disk: %d disks left", len(d.Disks))
	}
	if _, err := p.DetachDisk(ctx, vmID, second.ID); err != nil {
		t.Fatalf("DetachDisk: %v", err)
	}
	// Detaching keeps the data: the volume is still listed, and DeleteVolume is what
	// removes it.
	r.ownVolume(sr.ID, second.Path, "DeleteVolume")
	if _, err := p.DeleteVolume(ctx, sr.ID, second.Path); err != nil {
		t.Errorf("DeleteVolume of the detached proof disk: %v", err)
	}
	if v := r.findVolume(sr.ID, second.Path); v != nil {
		t.Errorf("the deleted volume is still listed: %+v", *v)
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
			last := ms.Samples[len(ms.Samples)-1]
			t.Logf("VM metrics: %d sample(s), last %+v", len(ms.Samples), last)
			// A running VM always has a memory ceiling (384 MB here): an all-zero
			// sample is the defect this guards against.
			if last.MemLimitBytes == 0 {
				t.Errorf("running VM sample has MemLimitBytes 0: %+v", last)
			}
			break
		}
		if time.Now().After(end) {
			t.Errorf("no RRD sample for the running VM after 2 minutes")
			break
		}
	}
	if _, err := p.PowerOp(ctx, vmID, vp.PowerSuspend); err != nil {
		// A guest without PV drivers cannot suspend: XAPI says VM_LACKS_FEATURE, which
		// must come back as a conflict with a readable reason, not a bare failure.
		t.Logf("PowerOp(suspend) refused: %v", err)
		if !errors.Is(err, vp.ErrConflict) && !errors.Is(err, vp.ErrUnsupported) {
			t.Errorf("a refused suspend must map to ErrConflict / ErrUnsupported, got %v", err)
		}
		if d = r.own(vmID, "reading the refused suspend"); d.State != vp.StateRunning {
			t.Errorf("after a refused suspend the VM is %s, want running", d.State)
		}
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

// findVolume returns the volume with that id on an SR (nil when it is not listed).
func (r *realXAPI) findVolume(srID, id string) *vp.Volume {
	r.t.Helper()
	vols, err := r.p.ListVolumes(context.Background(), srID)
	if err != nil {
		r.t.Fatalf("ListVolumes(%s): %v", srID, err)
	}
	for i := range vols {
		if vols[i].ID == id {
			return &vols[i]
		}
	}
	return nil
}

// ownVolume aborts unless the volume is listed AND carries this run's name prefix.
func (r *realXAPI) ownVolume(srID, id, action string) *vp.Volume {
	r.t.Helper()
	v := r.findVolume(srID, id)
	if v == nil {
		r.t.Fatalf("ABORT before %s: volume %s is not listed on %s", action, id, srID)
	}
	if !strings.HasPrefix(v.Name, r.prefix) {
		r.t.Fatalf("ABORT before %s: volume %s is named %q", action, id, v.Name)
	}
	return v
}

// sweepVolumes removes every volume of this run still present on an SR (a detached
// disk survives its VM) and reports it as a leftover.
func (r *realXAPI) sweepVolumes(srID string) {
	ctx := context.Background()
	vols, err := r.p.ListVolumes(ctx, srID)
	if err != nil {
		r.t.Errorf("final volume inventory of %s: %v", srID, err)
		return
	}
	for _, v := range vols {
		if !strings.HasPrefix(v.Name, r.prefix) {
			continue
		}
		r.t.Errorf("LEFTOVER: proof volume %q (%s) still exists; removing it", v.Name, v.ID)
		if _, err := r.p.DeleteVolume(ctx, srID, v.ID); err != nil {
			r.t.Errorf("cleanup: DeleteVolume(%s): %v", v.ID, err)
		}
	}
}

// isoMedium returns one ISO medium XAPI offers (an ISO library image or the disc in
// a host DVD drive), logging every volume of the ISO-holding SRs on the way.
func (r *realXAPI) isoMedium() *vp.Volume {
	r.t.Helper()
	ctx := context.Background()
	pools, err := r.p.ListStorage(ctx)
	if err != nil {
		r.t.Fatalf("ListStorage: %v", err)
	}
	var found *vp.Volume
	for _, s := range pools {
		vols, err := r.p.ListVolumes(ctx, s.ID)
		if err != nil {
			r.t.Errorf("ListVolumes(%q): %v", s.Name, err)
			continue
		}
		isos := 0
		for i := range vols {
			if vols[i].IsISO {
				isos++
				r.t.Logf("ISO medium: SR %q (%s) id=%s name=%q size=%.2f GB", s.Name, s.Type, vols[i].ID, vols[i].Name, vols[i].CapacityGB)
				if found == nil {
					found = &vols[i]
				}
			}
		}
		r.t.Logf("SR %q (%s): %d volume(s), %d ISO", s.Name, s.Type, len(vols), isos)
		// (A udev SR is not necessarily optical: "Removable storage" holds USB disks.)
		if strings.EqualFold(string(s.Type), "iso") && isos != len(vols) {
			r.t.Errorf("SR %q is an ISO library but %d of its %d volumes are not flagged IsISO", s.Name, len(vols)-isos, len(vols))
		}
	}
	return found
}

// TestRealXAPI_VolumesAndISO proves the storage-volume surface: listing (ISO media
// included), CreateVolume, attaching the volume by its listed id, the refusal to
// delete an attached volume, DeleteVolume after a detach, and ISO mount / eject and
// boot-ISO by the listed id.
func TestRealXAPI_VolumesAndISO(t *testing.T) {
	r := realProvider(t)
	p, ctx := r.p, context.Background()
	sr := r.localSR()
	t.Cleanup(func() { r.sweepVolumes(sr.ID) }) // registered first: runs last

	// --- create a 1 GB volume and read it back ---
	volName := r.prefix + "-vol"
	task, err := p.CreateVolume(ctx, vp.VolumeSpec{Name: volName, StorageID: sr.ID, CapacityGB: 1})
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	volID := task.EntityID
	v := r.ownVolume(sr.ID, volID, "reading the created volume")
	t.Logf("created volume: %+v", *v)
	if v.Name != volName || v.CapacityGB < 0.99 || v.CapacityGB > 1.01 || v.IsISO || v.Path != volID {
		t.Errorf("created volume reads back as %+v", *v)
	}
	if _, err := p.CreateVolume(ctx, vp.VolumeSpec{Name: r.prefix + "-bad", StorageID: "OpaqueRef:00000000-0000-0000-0000-00000000dead", CapacityGB: 1}); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("CreateVolume on an unknown SR = %v, want ErrNotFound", err)
	}
	if _, err := p.DeleteVolume(ctx, sr.ID, "00000000-0000-0000-0000-00000000dead"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("DeleteVolume(unknown id) = %v, want ErrNotFound", err)
	}

	// --- a VM that uses the volume: by the listed id, as a second disk ---
	vt, err := p.CreateVM(ctx, vp.VMSpec{Name: r.prefix + "-volvm", VCPUs: 1, MemoryMB: 256, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: sr.ID}}})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	vmID := vt.EntityID
	t.Cleanup(func() { r.cleanup(vmID) })
	r.own(vmID, "AttachDisk")
	if _, err := p.AttachDisk(ctx, vmID, vp.DiskSpec{SourcePath: volID}); err != nil {
		t.Fatalf("AttachDisk(existing volume %s): %v", volID, err)
	}
	d := r.own(vmID, "reading AttachDisk")
	var attached *vp.Disk
	for i := range d.Disks {
		if d.Disks[i].Path == volID {
			attached = &d.Disks[i]
		}
	}
	if len(d.Disks) != 2 || attached == nil {
		t.Fatalf("after attaching volume %s the VM has disks %+v", volID, d.Disks)
	}
	r.ownVolume(sr.ID, volID, "the refused DeleteVolume")
	if _, err := p.DeleteVolume(ctx, sr.ID, volID); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("DeleteVolume of an attached volume = %v, want ErrConflict", err)
	}
	if r.findVolume(sr.ID, volID) == nil {
		t.Fatalf("the refused DeleteVolume removed the volume")
	}
	if _, err := p.DetachDisk(ctx, vmID, attached.ID); err != nil {
		t.Fatalf("DetachDisk: %v", err)
	}
	r.ownVolume(sr.ID, volID, "DeleteVolume")
	if _, err := p.DeleteVolume(ctx, sr.ID, volID); err != nil {
		t.Fatalf("DeleteVolume(detached volume): %v", err)
	}
	if v := r.findVolume(sr.ID, volID); v != nil {
		t.Errorf("deleted volume still listed: %+v", *v)
	}

	// --- ISO media: listed, mountable and usable as a boot ISO by the listed id ---
	iso := r.isoMedium()
	if iso == nil {
		t.Logf("no ISO medium on this host (no ISO library image, no disc in a DVD drive): ISO mount not exercised")
		return
	}
	cdState := func() (string, bool) {
		vbd, empty, err := p.live.cdDrive(ctx, vmID)
		if err != nil {
			t.Fatalf("reading the CD drive: %v", err)
		}
		return vbd, empty
	}
	r.own(vmID, "MountISO")
	if _, err := p.MountISO(ctx, vmID, iso.ID); err != nil {
		t.Fatalf("MountISO(%s %q) on a halted VM: %v", iso.ID, iso.Name, err)
	}
	if vbd, empty := cdState(); vbd == "" || empty {
		t.Errorf("after MountISO the VM has CD drive %q, empty=%v", vbd, empty)
	}
	if d = r.own(vmID, "reading MountISO"); len(d.Disks) != 1 {
		t.Errorf("the CD drive is counted as a disk: %+v", d.Disks)
	}
	if _, err := p.UnmountISO(ctx, vmID); err != nil {
		t.Fatalf("UnmountISO: %v", err)
	}
	if vbd, empty := cdState(); vbd == "" || !empty {
		t.Errorf("after UnmountISO the CD drive is %q, empty=%v", vbd, empty)
	}
	if _, err := p.UnmountISO(ctx, vmID); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("UnmountISO of an empty drive = %v, want ErrConflict", err)
	}
	bt, err := p.CreateVM(ctx, vp.VMSpec{Name: r.prefix + "-isovm", VCPUs: 1, MemoryMB: 256, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: sr.ID}}, BootISO: iso.ID})
	if err != nil {
		t.Fatalf("CreateVM(BootISO=%s): %v", iso.ID, err)
	}
	bootID := bt.EntityID
	t.Cleanup(func() { r.cleanup(bootID) })
	r.own(bootID, "reading the boot ISO")
	if vbd, empty, err := p.live.cdDrive(ctx, bootID); err != nil || vbd == "" || empty {
		t.Errorf("a VM created with a boot ISO has CD drive %q, empty=%v, err=%v", vbd, empty, err)
	}
	// The medium itself must be untouched by all of this.
	if still := r.findVolume(iso.StorageID, iso.ID); still == nil {
		t.Errorf("ISO medium %s is no longer listed", iso.ID)
	}
	for _, id := range []string{bootID, vmID} {
		r.own(id, "delete")
		if _, err := p.DeleteVM(ctx, id, vp.DeleteOptions{DeleteDisks: true}); err != nil {
			t.Errorf("DeleteVM(%s): %v", id, err)
		}
	}
	if still := r.findVolume(iso.StorageID, iso.ID); still == nil {
		t.Errorf("deleting the VMs removed ISO medium %s", iso.ID)
	}
}

// TestRealXAPI_GuestResourcesConsole proves guest info, resource control, the VNC
// console tunnel and ISO hot-mount on a real (OS-less) HVM guest.
func TestRealXAPI_GuestResourcesConsole(t *testing.T) {
	r := realProvider(t)
	p, ctx := r.p, context.Background()
	sr := r.localSR()
	t.Cleanup(func() { r.sweepVolumes(sr.ID) })
	hosts, err := p.ListHosts(ctx)
	if err != nil || len(hosts) == 0 {
		t.Fatalf("ListHosts: %v", err)
	}
	if hosts[0].CPUMHz <= 0 {
		t.Errorf("host CPU speed reads back as %d MHz", hosts[0].CPUMHz)
	}

	task, err := p.CreateVM(ctx, vp.VMSpec{Name: r.prefix + "-guest", VCPUs: 1, MemoryMB: 256, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: sr.ID}}})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	vmID := task.EntityID
	t.Cleanup(func() { r.cleanup(vmID) })

	// --- resource control (halted) ---
	r.own(vmID, "SetResources")
	spec := vp.ResourceSpec{CPUShares: 512, MemoryReservationMB: 256, MemoryLimitMB: 256}
	if hosts[0].CPUMHz > 0 {
		spec.CPULimitMHz = int64(hosts[0].CPUMHz / 2) // half a physical CPU -> cap 50
	}
	if _, err := p.SetResources(ctx, vmID, spec); err != nil {
		t.Fatalf("SetResources(%+v): %v", spec, err)
	}
	d := r.own(vmID, "reading SetResources")
	t.Logf("labels after SetResources: %v", d.Labels)
	if d.Labels[labelCPUShares] != "512" {
		t.Errorf("scheduler weight reads back as %q, want 512", d.Labels[labelCPUShares])
	}
	if spec.CPULimitMHz > 0 && d.Labels[labelCPUCapPct] != "50" {
		t.Errorf("scheduler cap reads back as %q, want 50", d.Labels[labelCPUCapPct])
	}
	if d.MemoryMB != 256 {
		t.Errorf("SetResources changed the VM memory to %d MB", d.MemoryMB)
	}
	if _, err := p.SetResources(ctx, vmID, vp.ResourceSpec{MemoryLimitMB: 1 << 20}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("a memory limit above the VM's memory = %v, want ErrInvalidSpec", err)
	}
	if _, err := p.SetResources(ctx, vmID, vp.ResourceSpec{CPUReservationMHz: 100}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("a CPU reservation = %v, want ErrUnsupported", err)
	}

	// --- guest info: halted, then running without an operating system ---
	gi, err := p.GuestInfo(ctx, vmID)
	if err != nil || gi == nil || gi.AgentConnected || gi.Note == "" {
		t.Errorf("GuestInfo(halted) = %+v, %v; want not connected with a note", gi, err)
	}
	if st, err := p.ConsoleStream(ctx, vmID); err == nil {
		_ = st.Close()
		t.Errorf("ConsoleStream of a halted VM succeeded")
	} else if !errors.Is(err, vp.ErrConflict) {
		t.Errorf("ConsoleStream(halted) = %v, want ErrConflict", err)
	}
	r.own(vmID, "start")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStart); err != nil {
		t.Fatalf("PowerOp(start): %v", err)
	}
	gi, err = p.GuestInfo(ctx, vmID)
	t.Logf("GuestInfo(running, no OS): %+v, %v", gi, err)
	if err != nil || gi == nil || gi.AgentConnected || gi.Note == "" || len(gi.IPAddresses) != 0 {
		t.Errorf("GuestInfo(running guest without tools) = %+v, %v; want not connected with a note", gi, err)
	}
	// A VM that does report tools, if the host has one, must read as connected.
	if vms, err := p.ListVMs(ctx, vp.ListOptions{State: vp.StateRunning}); err == nil {
		for _, v := range vms {
			if v.Protected || !r.before[v.ID] {
				continue
			}
			og, oerr := p.GuestInfo(ctx, v.ID) // read-only on a pre-existing VM
			t.Logf("GuestInfo(%q): %+v, %v", v.Name, og, oerr)
			if oerr != nil {
				t.Errorf("GuestInfo(%q): %v", v.Name, oerr)
			} else if len(v.IPAddresses) > 0 && !og.AgentConnected {
				t.Errorf("VM %q reports guest IPs %v but GuestInfo says not connected", v.Name, v.IPAddresses)
			}
		}
	}

	// --- the VNC console: an RFB server answers through the XAPI tunnel ---
	st, err := p.ConsoleStream(ctx, vmID)
	if err != nil {
		t.Errorf("ConsoleStream(running VM): %v", err)
	} else {
		banner := make([]byte, 12)
		if dl, isConn := st.(interface{ SetReadDeadline(time.Time) error }); isConn {
			_ = dl.SetReadDeadline(time.Now().Add(20 * time.Second))
		}
		n, rerr := io.ReadFull(st, banner)
		t.Logf("console banner: %q (%v)", banner[:n], rerr)
		if rerr != nil || !strings.HasPrefix(string(banner), "RFB ") {
			t.Errorf("the console tunnel did not deliver an RFB banner: %q, %v", banner[:n], rerr)
		}
		if cerr := st.Close(); cerr != nil {
			t.Errorf("closing the console: %v", cerr)
		}
	}

	// --- ISO on a RUNNING VM that has no CD drive: mounted for real, or refused
	// cleanly (a guest without PV drivers cannot take a hot-plugged drive) ---
	if iso := r.isoMedium(); iso != nil {
		r.own(vmID, "MountISO (running)")
		_, merr := p.MountISO(ctx, vmID, iso.ID)
		vbd, empty, cerr := p.live.cdDrive(ctx, vmID)
		if cerr != nil {
			t.Fatalf("reading the CD drive: %v", cerr)
		}
		switch {
		case merr == nil:
			t.Logf("hot MountISO succeeded: drive %s", vbd)
			if vbd == "" || empty || !xapiBool(p.live.fieldText(ctx, "VBD", vbd, "currently_attached")) {
				t.Errorf("hot MountISO reported success but the drive is %q empty=%v or not attached", vbd, empty)
			}
			if _, err := p.UnmountISO(ctx, vmID); err != nil {
				t.Errorf("UnmountISO (running): %v", err)
			}
		default:
			t.Logf("hot MountISO refused: %v", merr)
			if !errors.Is(merr, vp.ErrConflict) && !errors.Is(merr, vp.ErrUnsupported) {
				t.Errorf("a refused hot MountISO must map to ErrConflict / ErrUnsupported, got %v", merr)
			}
			if vbd != "" {
				t.Errorf("a refused hot MountISO left CD drive %s behind", vbd)
			}
		}
	}

	r.own(vmID, "stop")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStop); err != nil {
		t.Fatalf("PowerOp(stop): %v", err)
	}
	r.own(vmID, "delete")
	if _, err := p.DeleteVM(ctx, vmID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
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
