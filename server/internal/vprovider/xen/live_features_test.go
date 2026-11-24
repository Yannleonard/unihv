package xen

import (
	"context"
	"reflect"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// snapID returns the id of the snapshot named name.
func snapID(t *testing.T, p *Provider, vm, name string) string {
	t.Helper()
	snaps, err := p.ListSnapshots(context.Background(), vm)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range snaps {
		if s.Name == name {
			return s.ID
		}
	}
	t.Fatalf("no snapshot named %q in %+v", name, snaps)
	return ""
}

func TestLive_Snapshots_TreeRevertQuiesceCheckpoint(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()

	ok(t, nil2(p.Snapshot(ctx, fkVMHalt, vp.SnapshotOptions{Name: "s1", Description: "first"})))
	ok(t, nil2(p.Snapshot(ctx, fkVMHalt, vp.SnapshotOptions{Name: "s2"})))
	if c := f.callsOf("VM.snapshot"); len(c) != 2 || !reflect.DeepEqual(c[0].args, []any{fkVMHalt, "s1"}) {
		t.Fatalf("VM.snapshot calls = %+v", c)
	}
	s1, s2 := snapID(t, p, fkVMHalt, "s1"), snapID(t, p, fkVMHalt, "s2")
	if !f.exists("VM", s1) || f.rec("VM", s1)["is_a_snapshot"] != true || f.str("VM", s1, "snapshot_of") != fkVMHalt {
		t.Fatalf("s1 is not a real snapshot object in XAPI: %+v", f.rec("VM", s1))
	}
	if f.str("VM", s1, "name_description") != "first" {
		t.Error("snapshot description not set")
	}

	snaps, err := p.ListSnapshots(ctx, fkVMHalt)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("ListSnapshots: %+v, %v", snaps, err)
	}
	// the TREE: s1 is a root, s2 is its child and the current one
	if snaps[0].ID != s1 || snaps[0].ParentID != "" || snaps[0].IsCurrent || snaps[0].Description != "first" {
		t.Errorf("s1 wrong: %+v", snaps[0])
	}
	if snaps[1].ID != s2 || snaps[1].ParentID != s1 || !snaps[1].IsCurrent {
		t.Errorf("s2 must be a child of s1 and current: %+v", snaps[1])
	}
	for _, sn := range snaps {
		if sn.CreatedAt.IsZero() || sn.CreatedAt.Year() != 2026 || sn.VMID != fkVMHalt || sn.HasMemory {
			t.Errorf("snapshot fields wrong (CreatedAt comes from a XAPI dateTime): %+v", sn)
		}
	}
	if !snaps[0].CreatedAt.Before(snaps[1].CreatedAt) {
		t.Error("snapshots must be ordered by creation time")
	}
	if d, _ := p.GetVM(ctx, fkVMHalt); d == nil || d.SnapshotCount != 2 {
		t.Errorf("SnapshotCount = %+v, want 2", d)
	}
	// snapshots are not listed as VMs
	if vms, _ := p.ListVMs(ctx, vp.ListOptions{}); len(vms) != 3 {
		t.Errorf("snapshot VM objects leaked into ListVMs: %d", len(vms))
	}

	// revert to s1: really sent, VM state restored, s1 becomes current
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{VCPUs: ptr(6)})))
	ok(t, nil2(p.RevertSnapshot(ctx, fkVMHalt, s1)))
	if c := f.callsOf("VM.revert"); len(c) != 1 || !reflect.DeepEqual(c[0].args, []any{s1}) {
		t.Errorf("VM.revert calls = %+v", c)
	}
	if f.rec("VM", fkVMHalt)["_reverted_to"] != s1 || f.str("VM", fkVMHalt, "VCPUs_max") != "2" {
		t.Errorf("revert had no effect on the VM: %+v", f.rec("VM", fkVMHalt))
	}
	// a snapshot taken after the revert branches off s1
	ok(t, nil2(p.Snapshot(ctx, fkVMHalt, vp.SnapshotOptions{Name: "s3"})))
	s3 := snapID(t, p, fkVMHalt, "s3")
	snaps, _ = p.ListSnapshots(ctx, fkVMHalt)
	byID := map[string]vp.Snapshot{}
	for _, sn := range snaps {
		byID[sn.ID] = sn
	}
	if byID[s3].ParentID != s1 || byID[s2].ParentID != s1 || !byID[s3].IsCurrent || byID[s2].IsCurrent {
		t.Errorf("tree after revert+snapshot wrong: %+v", snaps)
	}

	// revert failures
	task, err := p.RevertSnapshot(ctx, fkVMRun, s1) // snapshot of ANOTHER VM
	fails(t, task, err, vp.ErrNotFound)
	task, err = p.RevertSnapshot(ctx, fkVMHalt, "OpaqueRef:no-snap")
	fails(t, task, err, vp.ErrNotFound)
	task, err = p.RevertSnapshot(ctx, fkVMHalt, fkVMRun) // a VM, not a snapshot
	fails(t, task, err, vp.ErrNotFound)
	task, err = p.RevertSnapshot(ctx, "OpaqueRef:nope", s1)
	fails(t, task, err, vp.ErrNotFound)
	f.failNext("VM.revert", "OTHER_OPERATION_IN_PROGRESS", "VM", fkVMHalt)
	task, err = p.RevertSnapshot(ctx, fkVMHalt, s2)
	fails(t, task, err, vp.ErrConflict)
	if len(f.callsOf("VM.revert")) != 2 {
		t.Errorf("only the valid reverts may reach XAPI, got %d VM.revert calls", len(f.callsOf("VM.revert")))
	}

	// checkpoint (memory): VM.checkpoint, HasMemory=true; needs a running VM
	ok(t, nil2(p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: "mem", Memory: true})))
	if c := f.callsOf("VM.checkpoint"); len(c) != 1 || !reflect.DeepEqual(c[0].args, []any{fkVMRun, "mem"}) {
		t.Errorf("VM.checkpoint calls = %+v", c)
	}
	rs, _ := p.ListSnapshots(ctx, fkVMRun)
	if len(rs) != 1 || !rs[0].HasMemory || !rs[0].IsCurrent {
		t.Errorf("checkpoint must report HasMemory: %+v", rs)
	}
	task, err = p.Snapshot(ctx, fkVMHalt, vp.SnapshotOptions{Name: "mem-halted", Memory: true})
	fails(t, task, err, vp.ErrConflict)

	// quiesce is NOT ignored: VM.snapshot_with_quiesce is sent; XAPI without VSS -> unsupported
	before := len(f.refs("VM"))
	task, err = p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: "q", Quiesce: true})
	fails(t, task, err, vp.ErrUnsupported)
	if len(f.callsOf("VM.snapshot_with_quiesce")) != 1 || len(f.refs("VM")) != before {
		t.Error("quiesce must be attempted via VM.snapshot_with_quiesce and create nothing on failure")
	}
	f.set("VM", fkVMRun, "_quiesce_ok", true)
	ok(t, nil2(p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: "q", Quiesce: true})))
	if f.rec("VM", snapID(t, p, fkVMRun, "q"))["_kind"] != "quiesce" {
		t.Error("quiesced snapshot was not taken with VM.snapshot_with_quiesce")
	}
	task, err = p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: "both", Memory: true, Quiesce: true})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: ""})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.Snapshot(ctx, "OpaqueRef:nope", vp.SnapshotOptions{Name: "x"})
	fails(t, task, err, vp.ErrNotFound)
	f.failNext("VM.snapshot", "SR_FULL", "1", "0")
	task, err = p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: "full"})
	fails(t, task, err, vp.ErrConflict)
	if _, err := p.ListSnapshots(ctx, "OpaqueRef:nope"); !isNotFound(err) {
		t.Errorf("ListSnapshots(unknown) = %v", err)
	}
}

func TestLive_DeleteSnapshot(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	for _, n := range []string{"s1", "s2", "s3"} {
		ok(t, nil2(p.Snapshot(ctx, fkVMHalt, vp.SnapshotOptions{Name: n})))
	}
	s1, s2, s3 := snapID(t, p, fkVMHalt, "s1"), snapID(t, p, fkVMHalt, "s2"), snapID(t, p, fkVMHalt, "s3")
	s2Disk := f.vmDisks(s2)[0][1]
	vmDisk := f.vmDisks(fkVMHalt)[0][1]

	var sm vp.SnapshotManager = p
	ok(t, nil2(sm.DeleteSnapshot(ctx, fkVMHalt, s2)))
	if f.exists("VM", s2) {
		t.Error("snapshot VM object still exists")
	}
	if f.exists("VDI", s2Disk) {
		t.Error("snapshot disk (VDI) was not destroyed")
	}
	if !f.exists("VDI", vmDisk) || !f.exists("VM", fkVMHalt) || !f.exists("VM", s1) || !f.exists("VM", s3) {
		t.Fatal("DeleteSnapshot destroyed more than the one snapshot")
	}
	snaps, _ := p.ListSnapshots(ctx, fkVMHalt)
	if len(snaps) != 2 || snaps[0].ID != s1 || snaps[1].ID != s3 || snaps[1].ParentID != s1 {
		t.Errorf("after deleting the middle snapshot, s3 must hang off s1: %+v", snaps)
	}

	// deleting a checkpoint also removes its suspend image
	ok(t, nil2(p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: "mem", Memory: true})))
	mem := snapID(t, p, fkVMRun, "mem")
	susp := f.str("VM", mem, "suspend_VDI")
	if !f.exists("VDI", susp) {
		t.Fatal("fake checkpoint has no suspend VDI")
	}
	ok(t, nil2(sm.DeleteSnapshot(ctx, fkVMRun, mem)))
	if f.exists("VM", mem) || f.exists("VDI", susp) {
		t.Error("checkpoint or its suspend image left behind")
	}

	task, err := sm.DeleteSnapshot(ctx, fkVMRun, s1) // belongs to the other VM
	fails(t, task, err, vp.ErrNotFound)
	task, err = sm.DeleteSnapshot(ctx, fkVMHalt, fkVMRun) // a real VM must never be destroyed this way
	fails(t, task, err, vp.ErrNotFound)
	if !f.exists("VM", fkVMRun) || !f.exists("VM", s1) {
		t.Fatal("a refused DeleteSnapshot destroyed something")
	}
	task, err = sm.DeleteSnapshot(ctx, fkVMHalt, "OpaqueRef:nope")
	fails(t, task, err, vp.ErrNotFound)
	f.failNext("VM.destroy", "OTHER_OPERATION_IN_PROGRESS", "VM", s1)
	task, err = sm.DeleteSnapshot(ctx, fkVMHalt, s1)
	fails(t, task, err, vp.ErrConflict)
	if !f.exists("VM", s1) || !f.exists("VDI", f.vmDisks(s1)[0][1]) {
		t.Error("failed snapshot delete must leave the snapshot and its disk intact")
	}
}

func TestLive_Clone(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	srcDisk := f.vmDisks(fkVMHalt)[0][1]

	// linked clone -> VM.clone(vm, name)
	ref := ok(t, nil2(p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "linked", Linked: true}))).EntityID
	if c := f.callsOf("VM.clone"); len(c) != 1 || !reflect.DeepEqual(c[0].args, []any{fkVMHalt, "linked"}) {
		t.Fatalf("VM.clone calls = %+v", c)
	}
	cl := f.rec("VM", ref)
	if cl == nil || cl["_origin"] != "clone:"+fkVMHalt || s(cl["name_label"]) != "linked" || s(cl["power_state"]) != "Halted" {
		t.Fatalf("linked clone not created by XAPI: %+v", cl)
	}
	cd := f.vmDisks(ref)
	if len(cd) != 1 || cd[0][1] == srcDisk || f.rec("VDI", cd[0][1])["_copied_from"] != srcDisk {
		t.Errorf("clone must own a NEW disk derived from the source: %+v", cd)
	}
	if d, err := p.GetVM(ctx, ref); err != nil || d.Name != "linked" || len(d.Disks) != 1 || d.Disks[0].CapacityGB != 10 {
		t.Errorf("clone not readable back: %+v, %v", d, err)
	}

	// full clone -> VM.copy(vm, name, sr); no SR => NULL ref (keep the source SR)
	ref = ok(t, nil2(p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "full"}))).EntityID
	if c := f.callsOf("VM.copy"); len(c) != 1 || !reflect.DeepEqual(c[0].args, []any{fkVMHalt, "full", nullRef}) {
		t.Fatalf("VM.copy calls = %+v", c)
	}
	if f.rec("VM", ref)["_origin"] != "copy:"+fkVMHalt || f.str("VDI", f.vmDisks(ref)[0][1], "SR") != fkSR {
		t.Errorf("full clone wrong: %+v", f.rec("VM", ref))
	}

	// full clone onto another SR, pinned to a host and powered on
	ref = ok(t, nil2(p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "moved", StorageID: fkSRISO, HostID: fkHost2, PowerOn: true}))).EntityID
	if got := f.str("VDI", f.vmDisks(ref)[0][1], "SR"); got != fkSRISO {
		t.Errorf("clone disk is on %s, want the requested SR", got)
	}
	if f.str("VM", ref, "affinity") != fkHost2 || f.str("VM", ref, "power_state") != "Running" || f.str("VM", ref, "resident_on") != fkHost2 {
		t.Errorf("clone not started on the requested host: %+v", f.rec("VM", ref))
	}
	if c := f.callsOf("VM.start_on"); len(c) != 1 || !reflect.DeepEqual(c[0].args, []any{ref, fkHost2, false, false}) {
		t.Errorf("VM.start_on calls = %+v", c)
	}

	// failures create nothing
	vms := f.refs("VM")
	task, err := p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "nospace", StorageID: fkSRSmall}) // 10 GiB disk, 5 GiB SR
	fails(t, task, err, vp.ErrConflict)
	task, err = p.Clone(ctx, fkVMRun, vp.CloneSpec{Name: "hot", Linked: true}) // XAPI needs a halted source
	fails(t, task, err, vp.ErrConflict)
	task, err = p.Clone(ctx, fkVMRun, vp.CloneSpec{Name: "hot"})
	fails(t, task, err, vp.ErrConflict)
	task, err = p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "x", Linked: true, StorageID: fkSR})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "x", StorageID: "OpaqueRef:no-sr"})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "x", HostID: "OpaqueRef:no-host"})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "  "})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.Clone(ctx, "OpaqueRef:nope", vp.CloneSpec{Name: "x"})
	fails(t, task, err, vp.ErrNotFound)
	task, err = p.Clone(ctx, "OpaqueRef:nope", vp.CloneSpec{Name: ""})
	fails(t, task, err, vp.ErrNotFound)
	if !reflect.DeepEqual(f.refs("VM"), vms) {
		t.Errorf("failed clones created VMs: %v", f.refs("VM"))
	}

	// clone-from-template yields a provisioned NON-template VM
	var tm vp.TemplateManager = p
	ok(t, nil2(tm.MarkTemplate(ctx, fkVMHalt, true)))
	ref = ok(t, nil2(p.Clone(ctx, fkVMHalt, vp.CloneSpec{Name: "from-tmpl", Linked: true}))).EntityID
	if r := f.rec("VM", ref); r["is_a_template"] != false || r["_provisioned"] != true {
		t.Errorf("clone-from-template must be provisioned and not a template: %+v", r)
	}
}

func TestLive_Migrate(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()

	ok(t, nil2(p.MigrateVM(ctx, fkVMRun, fkHost2, vp.MigrateOptions{Live: true})))
	if got := f.str("VM", fkVMRun, "resident_on"); got != fkHost2 {
		t.Fatalf("VM is resident on %s, want host-2", got)
	}
	c := f.callsOf("VM.pool_migrate")
	if len(c) != 1 || c[0].args[0] != fkVMRun || c[0].args[1] != fkHost2 ||
		!reflect.DeepEqual(c[0].args[2], frec{"live": "true"}) {
		t.Errorf("VM.pool_migrate(vm, host, options) args = %+v", c)
	}
	if vms, _ := p.ListVMs(ctx, vp.ListOptions{HostID: fkHost2}); len(vms) != 1 || vms[0].ID != fkVMRun {
		t.Errorf("inventory does not show the VM on host-2: %+v", vms)
	}

	task, err := p.MigrateVM(ctx, fkVMHalt, fkHost2, vp.MigrateOptions{Live: true}) // halted: XAPI refuses
	fails(t, task, err, vp.ErrConflict)
	task, err = p.MigrateVM(ctx, fkVMRun, "OpaqueRef:no-host", vp.MigrateOptions{})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.MigrateVM(ctx, "OpaqueRef:nope", fkHost1, vp.MigrateOptions{})
	fails(t, task, err, vp.ErrNotFound)
	task, err = p.MigrateVM(ctx, fkVMRun, fkHost1, vp.MigrateOptions{TargetStorage: fkSRSmall})
	fails(t, task, err, vp.ErrUnsupported)
	f.set("host", fkHost1, "enabled", false)
	task, err = p.MigrateVM(ctx, fkVMRun, fkHost1, vp.MigrateOptions{Live: true})
	fails(t, task, err, vp.ErrConflict)
	f.set("host", fkHost1, "enabled", true)
	f.failNext("VM.pool_migrate", "HOST_NOT_ENOUGH_FREE_MEMORY", "1", "0")
	task, err = p.MigrateVM(ctx, fkVMRun, fkHost1, vp.MigrateOptions{Live: true})
	fails(t, task, err, vp.ErrConflict)
	if got := f.str("VM", fkVMRun, "resident_on"); got != fkHost2 {
		t.Errorf("failed migrations moved the VM to %s", got)
	}
}

func TestLive_Maintenance(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var mp vp.MaintenanceProvider = p
	nodeState := func(h string) vp.NodeStateKind {
		ns, err := p.NodeState(ctx, h)
		if err != nil {
			t.Fatal(err)
		}
		return ns.State
	}

	// without evacuation: host disabled, VMs stay
	f.resetCalls()
	ok(t, nil2(mp.EnterMaintenance(ctx, fkHost1, false)))
	if f.rec("host", fkHost1)["enabled"] != false || f.str("VM", fkVMRun, "resident_on") != fkHost1 {
		t.Error("EnterMaintenance(evacuate=false) must disable the host and leave VMs in place")
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"host.disable"}) {
		t.Errorf("sent %v", got)
	}
	if nodeState(fkHost1) != vp.NodeMaintenance {
		t.Errorf("NodeState = %s, want maintenance", nodeState(fkHost1))
	}
	ok(t, nil2(mp.ExitMaintenance(ctx, fkHost1)))
	if f.rec("host", fkHost1)["enabled"] != true || nodeState(fkHost1) != vp.NodeUp {
		t.Error("ExitMaintenance must re-enable the host")
	}

	// with evacuation: host.disable then host.evacuate, the VM really moves
	f.resetCalls()
	ok(t, nil2(mp.EnterMaintenance(ctx, fkHost1, true)))
	if got := f.methods(); !reflect.DeepEqual(got, []string{"host.disable", "host.evacuate"}) {
		t.Errorf("sent %v", got)
	}
	if f.str("VM", fkVMRun, "resident_on") != fkHost2 || f.rec("host", fkHost1)["enabled"] != false {
		t.Error("evacuation did not move the VM off the host")
	}
	ok(t, nil2(mp.ExitMaintenance(ctx, fkHost1)))

	// evacuation impossible (no other enabled host): error, host re-enabled, VM not moved
	f.set("host", fkHost1, "enabled", false)
	task, err := mp.EnterMaintenance(ctx, fkHost2, true)
	fails(t, task, err, vp.ErrConflict)
	if f.rec("host", fkHost2)["enabled"] != true {
		t.Error("a failed evacuation must not leave the host disabled")
	}
	if f.str("VM", fkVMRun, "resident_on") != fkHost2 {
		t.Error("VM moved although the evacuation failed")
	}

	task, err = mp.EnterMaintenance(ctx, "OpaqueRef:nope", false)
	fails(t, task, err, vp.ErrNotFound)
	task, err = mp.ExitMaintenance(ctx, "OpaqueRef:nope")
	fails(t, task, err, vp.ErrNotFound)
	f.failNext("host.disable", "OTHER_OPERATION_IN_PROGRESS", "host", fkHost2)
	task, err = mp.EnterMaintenance(ctx, fkHost2, false)
	fails(t, task, err, vp.ErrConflict)
}

func TestLive_ResizeDisk(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var dr vp.DiskResizer = p
	d, err := p.GetVM(ctx, fkVMRun)
	if err != nil || len(d.Disks) != 1 {
		t.Fatal(err)
	}
	diskID := d.Disks[0].ID // what the API hands back to ResizeDisk
	vdi := f.vmDisks(fkVMRun)[0][1]

	ok(t, nil2(dr.ResizeDisk(ctx, fkVMRun, diskID, 25)))
	if got := f.str("VDI", vdi, "virtual_size"); got != gib(25) {
		t.Fatalf("VDI size = %s, want 25 GiB", got)
	}
	if c := f.callsOf("VDI.resize"); len(c) != 1 || !reflect.DeepEqual(c[0].args, []any{vdi, gib(25)}) {
		t.Errorf("VDI.resize(vdi, size-as-string) args = %+v", c)
	}
	if d, _ := p.GetVM(ctx, fkVMRun); d.Disks[0].CapacityGB != 25 {
		t.Errorf("inventory still shows %v GB", d.Disks[0].CapacityGB)
	}

	task, err := dr.ResizeDisk(ctx, fkVMRun, diskID, 10) // shrink
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = dr.ResizeDisk(ctx, fkVMRun, diskID, 0)
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = dr.ResizeDisk(ctx, fkVMRun, diskID, 100000) // larger than the SR
	fails(t, task, err, vp.ErrConflict)
	task, err = dr.ResizeDisk(ctx, fkVMHalt, diskID, 30) // disk of another VM
	fails(t, task, err, vp.ErrNotFound)
	task, err = dr.ResizeDisk(ctx, fkVMRun, "OpaqueRef:no-disk", 30)
	fails(t, task, err, vp.ErrNotFound)
	task, err = dr.ResizeDisk(ctx, "OpaqueRef:nope", diskID, 30)
	fails(t, task, err, vp.ErrNotFound)
	if got := f.str("VDI", vdi, "virtual_size"); got != gib(25) {
		t.Errorf("failed resizes changed the disk to %s", got)
	}
}

func TestLive_MarkTemplate(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var tm vp.TemplateManager = p

	ok(t, nil2(tm.MarkTemplate(ctx, fkVMHalt, true)))
	if f.rec("VM", fkVMHalt)["is_a_template"] != true {
		t.Fatal("is_a_template not set in XAPI")
	}
	d, err := p.GetVM(ctx, fkVMHalt)
	if err != nil || d.Labels[templateLabel] != "true" {
		t.Errorf("a user template must stay visible and labelled: %+v, %v", d, err)
	}
	// a template cannot be started (XAPI VM_IS_TEMPLATE)
	task, err := p.PowerOp(ctx, fkVMHalt, vp.PowerStart)
	fails(t, task, err, vp.ErrConflict)

	ok(t, nil2(tm.MarkTemplate(ctx, fkVMHalt, false)))
	if f.rec("VM", fkVMHalt)["is_a_template"] != false {
		t.Fatal("is_a_template not cleared")
	}
	task, err = tm.MarkTemplate(ctx, fkVMRun, true) // running
	fails(t, task, err, vp.ErrConflict)
	if f.rec("VM", fkVMRun)["is_a_template"] != false || len(f.callsOf("VM.set_is_a_template")) != 2 {
		t.Error("a running VM must be refused before XAPI is asked")
	}
	task, err = tm.MarkTemplate(ctx, fkDom0, true)
	fails(t, task, err, vp.ErrConflict)
	task, err = tm.MarkTemplate(ctx, "OpaqueRef:nope", true)
	fails(t, task, err, vp.ErrNotFound)
}

func TestLive_HotPlugDevices(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var dm vp.DeviceManager = p

	// --- disk on a RUNNING VM: VDI.create + VBD.create + VBD.plug ---
	f.resetCalls()
	ok(t, nil2(dm.AttachDisk(ctx, fkVMRun, vp.DiskSpec{CapacityGB: 4, StorageID: fkSR})))
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VDI.create", "VBD.create", "VBD.plug"}) {
		t.Errorf("AttachDisk sent %v", got)
	}
	disks := f.vmDisks(fkVMRun)
	if len(disks) != 2 {
		t.Fatalf("VM has %d disks, want 2", len(disks))
	}
	newVBD, newVDI := disks[1][0], disks[1][1]
	if f.rec("VBD", newVBD)["currently_attached"] != true || f.str("VDI", newVDI, "virtual_size") != gib(4) {
		t.Errorf("hot-added disk not attached / wrong size")
	}
	d, _ := p.GetVM(ctx, fkVMRun)
	if len(d.Disks) != 2 || d.Disks[1].ID != newVBD {
		t.Fatalf("inventory does not show the new disk: %+v", d.Disks)
	}
	// detach by the id GetVM reports: unplug + destroy the VBD, KEEP the data
	f.resetCalls()
	ok(t, nil2(dm.DetachDisk(ctx, fkVMRun, d.Disks[1].ID)))
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VBD.unplug", "VBD.destroy"}) {
		t.Errorf("DetachDisk sent %v", got)
	}
	if f.exists("VBD", newVBD) || !f.exists("VDI", newVDI) || len(f.vmDisks(fkVMRun)) != 1 {
		t.Error("DetachDisk must remove the VBD and keep the VDI")
	}
	// plug failure: the VBD and the VDI created for it are rolled back
	vdis := f.refs("VDI")
	f.failNext("VBD.plug", "OTHER_OPERATION_IN_PROGRESS", "VBD", "x")
	task, err := dm.AttachDisk(ctx, fkVMRun, vp.DiskSpec{CapacityGB: 1})
	fails(t, task, err, vp.ErrConflict)
	if len(f.vmDisks(fkVMRun)) != 1 || !reflect.DeepEqual(f.refs("VDI"), vdis) {
		t.Error("failed AttachDisk leaked a VBD or a VDI")
	}
	// halted VM: created, not plugged
	f.resetCalls()
	ok(t, nil2(dm.AttachDisk(ctx, fkVMHalt, vp.DiskSpec{CapacityGB: 1})))
	if len(f.callsOf("VBD.plug")) != 0 || len(f.vmDisks(fkVMHalt)) != 2 {
		t.Error("AttachDisk on a halted VM must add the disk without plugging")
	}
	task, err = dm.AttachDisk(ctx, fkVMRun, vp.DiskSpec{CapacityGB: 50, StorageID: fkSRSmall})
	fails(t, task, err, vp.ErrConflict) // SR_FULL
	task, err = dm.AttachDisk(ctx, fkVMRun, vp.DiskSpec{})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = dm.AttachDisk(ctx, "OpaqueRef:nope", vp.DiskSpec{CapacityGB: 1})
	fails(t, task, err, vp.ErrNotFound)
	task, err = dm.DetachDisk(ctx, fkVMRun, "OpaqueRef:no-vbd")
	fails(t, task, err, vp.ErrNotFound)
	task, err = dm.DetachDisk(ctx, fkVMRun, f.vmDisks(fkVMHalt)[0][0]) // other VM's disk
	fails(t, task, err, vp.ErrNotFound)

	// --- NIC ---
	f.resetCalls()
	ok(t, nil2(dm.AttachNIC(ctx, fkVMRun, vp.NICSpec{NetworkID: fkNetVLAN, MAC: "aa:bb:cc:00:00:99"})))
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VIF.create", "VIF.plug"}) {
		t.Errorf("AttachNIC sent %v", got)
	}
	d, _ = p.GetVM(ctx, fkVMRun)
	if len(d.NICs) != 2 || d.NICs[1].MAC != "aa:bb:cc:00:00:99" || d.NICs[1].NetworkID != fkNetVLAN || !d.NICs[1].Connected {
		t.Fatalf("hot-added NIC wrong: %+v", d.NICs)
	}
	nic := d.NICs[1].ID
	f.resetCalls()
	ok(t, nil2(dm.DetachNIC(ctx, fkVMRun, nic)))
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VIF.unplug", "VIF.destroy"}) || f.exists("VIF", nic) {
		t.Errorf("DetachNIC sent %v", got)
	}
	task, err = dm.AttachNIC(ctx, fkVMRun, vp.NICSpec{NetworkID: fkNet1, MAC: "not-a-mac"})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = dm.AttachNIC(ctx, fkVMRun, vp.NICSpec{NetworkID: "OpaqueRef:no-net"})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = dm.AttachNIC(ctx, fkVMRun, vp.NICSpec{})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = dm.DetachNIC(ctx, fkVMRun, "OpaqueRef:no-vif")
	fails(t, task, err, vp.ErrNotFound)
	task, err = dm.DetachNIC(ctx, fkVMHalt, strList(f.rec("VM", fkVMRun)["VIFs"])[0])
	fails(t, task, err, vp.ErrNotFound)
	if len(strList(f.rec("VM", fkVMRun)["VIFs"])) != 1 {
		t.Error("failed NIC operations changed the VM")
	}

	// --- ISO ---
	cdOf := func(vm string) frec {
		for _, vbd := range strList(f.rec("VM", vm)["VBDs"]) {
			if r := f.rec("VBD", vbd); s(r["type"]) == "CD" {
				return r
			}
		}
		return nil
	}
	ok(t, nil2(dm.MountISO(ctx, fkVMHalt, "debian-12.iso"))) // by name; creates the CD drive
	if cd := cdOf(fkVMHalt); cd == nil || s(cd["VDI"]) != fkISO || cd["empty"] != false || s(cd["mode"]) != "RO" {
		t.Fatalf("ISO not inserted: %+v", cd)
	}
	if d, _ := p.GetVM(ctx, fkVMHalt); len(d.Disks) != 2 {
		t.Errorf("the CD drive must not be listed as a disk: %+v", d.Disks)
	}
	// mounting again replaces the media: eject + insert
	f.resetCalls()
	ok(t, nil2(dm.MountISO(ctx, fkVMHalt, fkISOUUID))) // by uuid
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VBD.eject", "VBD.insert"}) {
		t.Errorf("re-mount sent %v", got)
	}
	ok(t, nil2(dm.UnmountISO(ctx, fkVMHalt)))
	if cd := cdOf(fkVMHalt); cd == nil || cd["empty"] != true || s(cd["VDI"]) != nullRef {
		t.Fatalf("ISO not ejected: %+v", cd)
	}
	task, err = dm.UnmountISO(ctx, fkVMHalt) // already empty
	fails(t, task, err, vp.ErrConflict)
	task, err = dm.UnmountISO(ctx, fkVMRun) // no CD drive at all
	fails(t, task, err, vp.ErrConflict)
	task, err = dm.MountISO(ctx, fkVMHalt, "missing.iso")
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = dm.MountISO(ctx, "OpaqueRef:nope", fkISO)
	fails(t, task, err, vp.ErrNotFound)
	f.failNext("VBD.insert", "VDI_IN_USE", fkISO, "insert")
	task, err = dm.MountISO(ctx, fkVMHalt, fkISO) // by ref
	fails(t, task, err, vp.ErrConflict)
	if cd := cdOf(fkVMHalt); cd["empty"] != true {
		t.Error("a refused insert must leave the drive empty")
	}
}
