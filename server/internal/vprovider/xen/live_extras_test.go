// live_extras_test.go covers the optional interfaces served by the live XAPI
// backend beyond the core contract - storage volumes / ISO media, ISO mount on a
// running VM, guest info, resource control, the console tunnel - plus the RRD row
// handling and the readable XAPI error messages. Like live_ops_test.go, every test
// drives the public Provider against the stateful fake XAPI and asserts the effect
// on the fake's records, including the negative paths.
package xen

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func volByID(vols []vp.Volume, id string) *vp.Volume {
	for i := range vols {
		if vols[i].ID == id {
			return &vols[i]
		}
	}
	return nil
}

// fakeCD returns the record of a VM's CD drive in the fake (nil when it has none).
func fakeCD(f *fakeXAPI, vm string) frec {
	for _, vbd := range strList(f.rec("VM", vm)["VBDs"]) {
		if r := f.rec("VBD", vbd); s(r["type"]) == "CD" {
			return r
		}
	}
	return nil
}

func TestLive_Volumes_ListISOAndDisks(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var sp vp.StorageProvider = p

	// --- an ISO library: its VDIs are ISO media ---
	vols, err := sp.ListVolumes(ctx, fkSRISO)
	if err != nil || len(vols) != 1 {
		t.Fatalf("ListVolumes(ISO SR) = %+v, %v", vols, err)
	}
	iso := vols[0]
	if iso.ID != fkISOUUID || iso.Path != fkISOUUID || iso.Name != "debian-12.iso" || !iso.IsISO ||
		iso.StorageID != fkSRISO || iso.Format != vp.DiskRaw || iso.CapacityGB != 700.0/1024 || iso.AllocGB != 700.0/1024 {
		t.Errorf("ISO volume = %+v", iso)
	}

	// --- the host's physical DVD drives (SR type udev, content iso) ---
	vols, err = sp.ListVolumes(ctx, fkSRDVD)
	if err != nil || len(vols) != 1 {
		t.Fatalf("ListVolumes(DVD drives) = %+v, %v", vols, err)
	}
	dvd := vols[0]
	if dvd.ID != fkDVDUUID || dvd.Name != "SCSI 1:0:0:0" || !dvd.IsISO || dvd.CapacityGB != 4 {
		t.Errorf("DVD drive volume = %+v", dvd)
	}

	// --- a disk SR: user disks only ---
	ok(t, nil2(p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: "mem", Memory: true}))) // adds snapshot + suspend VDIs
	vols, err = sp.ListVolumes(ctx, fkSR)
	if err != nil {
		t.Fatal(err)
	}
	runVDI, haltVDI := f.vmDisks(fkVMRun)[0][1], f.vmDisks(fkVMHalt)[0][1]
	if len(vols) != 2 || volByID(vols, f.str("VDI", runVDI, "uuid")) == nil || volByID(vols, f.str("VDI", haltVDI, "uuid")) == nil {
		t.Fatalf("a disk SR must list exactly the two user disks (no snapshot, suspend image or unmanaged base copy): %+v", vols)
	}
	d := volByID(vols, f.str("VDI", runVDI, "uuid"))
	if d.IsISO || d.Format != vp.DiskVHD || d.CapacityGB != 20 || d.AllocGB != 5 || d.Name != "disk-0" || d.StorageID != fkSR {
		t.Errorf("disk volume = %+v", *d)
	}
	// the listed id is the Disk.Path GetVM reports for the same disk
	if vm, _ := p.GetVM(ctx, fkVMRun); vm == nil || vm.Disks[0].Path != d.ID {
		t.Errorf("Volume.ID %q must equal the VM disk path", d.ID)
	}

	// --- failures are errors, never an empty list ---
	if _, err := sp.ListVolumes(ctx, "OpaqueRef:no-sr"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ListVolumes(unknown SR) = %v, want ErrNotFound", err)
	}
	f.failNext("VDI.get_all_records", "INTERNAL_ERROR", "boom")
	if vols, err := sp.ListVolumes(ctx, fkSR); err == nil || vols != nil {
		t.Errorf("a failed VDI read must be an error, got %+v, %v", vols, err)
	}
	if _, err := New("sim").ListVolumes(ctx, fkSR); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("simulator ListVolumes = %v, want ErrUnsupported", err)
	}

	// --- the listed id is accepted as a boot ISO (the create-VM wizard path) ---
	for _, medium := range []struct{ id, vdi string }{{iso.ID, fkISO}, {dvd.Path, fkDVD}} {
		ref := ok(t, nil2(p.CreateVM(ctx, vp.VMSpec{Name: "installer", VCPUs: 1, MemoryMB: 512,
			Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: fkSR}}, BootISO: medium.id}))).EntityID
		if cd := fakeCD(f, ref); cd == nil || s(cd["VDI"]) != medium.vdi || cd["empty"] != false || s(cd["mode"]) != "RO" {
			t.Errorf("CreateVM(BootISO=%s) must give the VM a CD drive holding %s: %+v", medium.id, medium.vdi, cd)
		}
	}
}

func TestLive_Volumes_CreateDelete(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var sp vp.StorageProvider = p
	used := func() string { return f.str("SR", fkSR, "physical_utilisation") }
	before := used()

	// --- create: VDI.create on the SR, readable back, id = VDI uuid ---
	f.resetCalls()
	// The format is not something XAPI lets a caller choose: it is not sent.
	id := ok(t, nil2(sp.CreateVolume(ctx, vp.VolumeSpec{Name: "data-01", StorageID: fkSR, CapacityGB: 2, Format: vp.DiskQcow2}))).EntityID
	c := f.callsOf("VDI.create")
	if len(c) != 1 {
		t.Fatalf("VDI.create calls = %+v", c)
	}
	rec := c[0].args[0].(frec)
	if s(rec["SR"]) != fkSR || s(rec["virtual_size"]) != gib(2) || s(rec["name_label"]) != "data-01" || s(rec["type"]) != "user" {
		t.Errorf("VDI.create record = %+v", rec)
	}
	vols, err := sp.ListVolumes(ctx, fkSR)
	if err != nil {
		t.Fatal(err)
	}
	v := volByID(vols, id)
	if v == nil || v.Name != "data-01" || v.CapacityGB != 2 || v.IsISO || v.Format != vp.DiskVHD {
		t.Fatalf("created volume not listed under the returned id %q: %+v", id, vols)
	}
	if used() == before {
		t.Error("the SR usage did not grow")
	}
	// default SR when none is given
	id2 := ok(t, nil2(sp.CreateVolume(ctx, vp.VolumeSpec{Name: "data-02", CapacityGB: 1}))).EntityID

	// --- create failures create nothing ---
	vdis := f.refs("VDI")
	f.resetCalls()
	task, err := sp.CreateVolume(ctx, vp.VolumeSpec{Name: " ", StorageID: fkSR, CapacityGB: 1})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = sp.CreateVolume(ctx, vp.VolumeSpec{Name: "x", StorageID: fkSR})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = sp.CreateVolume(ctx, vp.VolumeSpec{Name: "x", StorageID: fkSR, CapacityGB: 1, Format: "bogus"})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = sp.CreateVolume(ctx, vp.VolumeSpec{Name: "x", StorageID: fkSRISO, CapacityGB: 1}) // an ISO library
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = sp.CreateVolume(ctx, vp.VolumeSpec{Name: "x", StorageID: fkSRDVD, CapacityGB: 1}) // the DVD drives
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = sp.CreateVolume(ctx, vp.VolumeSpec{Name: "x", StorageID: "OpaqueRef:no-sr", CapacityGB: 1})
	fails(t, task, err, vp.ErrNotFound)
	if n := len(f.callsOf("VDI.create")); n != 0 {
		t.Errorf("invalid volume specs reached VDI.create %d time(s)", n)
	}
	task, err = sp.CreateVolume(ctx, vp.VolumeSpec{Name: "big", StorageID: fkSRSmall, CapacityGB: 50}) // SR_FULL
	fails(t, task, err, vp.ErrConflict)
	if !strings.Contains(err.Error(), "storage repository is full") || !strings.Contains(err.Error(), "SR_FULL") {
		t.Errorf("SR_FULL must be readable and keep the XAPI code: %v", err)
	}
	if !reflect.DeepEqual(f.refs("VDI"), vdis) {
		t.Error("failed creates left VDIs behind")
	}

	// --- delete: VDI.destroy, the space comes back ---
	f.resetCalls()
	ok(t, nil2(sp.DeleteVolume(ctx, fkSR, id)))
	ok(t, nil2(sp.DeleteVolume(ctx, fkSR, id2)))
	if n := len(f.callsOf("VDI.destroy")); n != 2 {
		t.Errorf("%d VDI.destroy calls, want 2", n)
	}
	if vols, _ = sp.ListVolumes(ctx, fkSR); volByID(vols, id) != nil || volByID(vols, id2) != nil || used() != before {
		t.Errorf("deleted volumes still listed, or space not released (%s -> %s)", before, used())
	}
	task, err = sp.DeleteVolume(ctx, fkSR, id) // already gone
	fails(t, task, err, vp.ErrNotFound)

	// --- a volume a VM uses is refused BEFORE XAPI is asked (XAPI would drop the VBD
	// of a halted VM and delete the data) ---
	haltVBD, haltVDI := f.vmDisks(fkVMHalt)[0][0], f.vmDisks(fkVMHalt)[0][1]
	haltUUID := f.str("VDI", haltVDI, "uuid")
	f.resetCalls()
	task, err = sp.DeleteVolume(ctx, fkSR, haltUUID)
	fails(t, task, err, vp.ErrConflict)
	if !strings.Contains(err.Error(), "backup-02") || !strings.Contains(err.Error(), "detach") {
		t.Errorf("the refusal must name the VM and say what to do: %v", err)
	}
	task, err = sp.DeleteVolume(ctx, fkSR, f.str("VDI", f.vmDisks(fkVMRun)[0][1], "uuid")) // disk of a running VM
	fails(t, task, err, vp.ErrConflict)
	var dm vp.DeviceManager = p
	ok(t, nil2(dm.MountISO(ctx, fkVMHalt, fkISOUUID)))
	task, err = sp.DeleteVolume(ctx, fkSRISO, fkISOUUID) // an ISO sitting in a CD drive
	fails(t, task, err, vp.ErrConflict)
	if len(f.callsOf("VDI.destroy")) != 0 || !f.exists("VDI", haltVDI) || !f.exists("VBD", haltVBD) || !f.exists("VDI", fkISO) {
		t.Fatal("a refused delete reached XAPI or destroyed something")
	}

	// --- the gap this closes: a DETACHED disk can now be removed ---
	hd, err := p.GetVM(ctx, fkVMHalt)
	if err != nil || len(hd.Disks) != 1 {
		t.Fatalf("GetVM: %+v, %v", hd, err)
	}
	ok(t, nil2(dm.DetachDisk(ctx, fkVMHalt, hd.Disks[0].ID)))
	if vols, _ = sp.ListVolumes(ctx, fkSR); volByID(vols, hd.Disks[0].Path) == nil {
		t.Fatal("a detached disk must stay listed as a volume")
	}
	ok(t, nil2(sp.DeleteVolume(ctx, fkSR, hd.Disks[0].Path)))
	if f.exists("VDI", haltVDI) {
		t.Error("the detached disk was not destroyed")
	}
	// ...and an ejected ISO can be removed from its library
	ok(t, nil2(dm.UnmountISO(ctx, fkVMHalt)))
	ok(t, nil2(sp.DeleteVolume(ctx, fkSRISO, fkISO))) // by opaque ref
	if f.exists("VDI", fkISO) {
		t.Error("the ISO was not destroyed")
	}

	// --- other refusals ---
	runUUID := f.str("VDI", f.vmDisks(fkVMRun)[0][1], "uuid")
	task, err = sp.DeleteVolume(ctx, fkSRSmall, runUUID) // not on that SR
	fails(t, task, err, vp.ErrNotFound)
	task, err = sp.DeleteVolume(ctx, "OpaqueRef:no-sr", runUUID)
	fails(t, task, err, vp.ErrNotFound)
	task, err = sp.DeleteVolume(ctx, fkSR, "disk-0") // a NAME is never accepted for a delete
	fails(t, task, err, vp.ErrNotFound)
	task, err = sp.DeleteVolume(ctx, fkSR, "")
	fails(t, task, err, vp.ErrNotFound)
	task, err = sp.DeleteVolume(ctx, fkSR, fkBase) // unmanaged node of a VHD chain
	fails(t, task, err, vp.ErrConflict)
	ok(t, nil2(p.Snapshot(ctx, fkVMRun, vp.SnapshotOptions{Name: "s"})))
	snapVDI := f.vmDisks(snapID(t, p, fkVMRun, "s"))[0][1]
	task, err = sp.DeleteVolume(ctx, fkSR, f.str("VDI", snapVDI, "uuid")) // a snapshot's disk
	fails(t, task, err, vp.ErrConflict)
	task, err = sp.DeleteVolume(ctx, fkSRDVD, fkDVDUUID) // a physical drive: XAPI refuses
	fails(t, task, err, vp.ErrUnsupported)
	if !f.exists("VDI", fkBase) || !f.exists("VDI", snapVDI) || !f.exists("VDI", fkDVD) {
		t.Fatal("a refused delete destroyed a VDI")
	}
	id3 := ok(t, nil2(sp.CreateVolume(ctx, vp.VolumeSpec{Name: "busy", StorageID: fkSR, CapacityGB: 1}))).EntityID
	f.failNext("VDI.destroy", "VDI_IN_USE", "OpaqueRef:x", "destroy")
	task, err = sp.DeleteVolume(ctx, fkSR, id3)
	fails(t, task, err, vp.ErrConflict)
	if vols, _ = sp.ListVolumes(ctx, fkSR); volByID(vols, id3) == nil {
		t.Error("a failed VDI.destroy must leave the volume in place")
	}

	// --- ISO upload is not implemented: refused, nothing created ---
	vdis = f.refs("VDI")
	vol, err := sp.UploadISO(ctx, fkSRISO, "new.iso", 4, strings.NewReader("data"))
	if vol != nil || !errors.Is(err, vp.ErrUnsupported) || !reflect.DeepEqual(f.refs("VDI"), vdis) {
		t.Errorf("UploadISO = %+v, %v; want ErrUnsupported and no VDI", vol, err)
	}
	sim := New("sim")
	if _, err := sim.CreateVolume(ctx, vp.VolumeSpec{Name: "x", CapacityGB: 1}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("simulator CreateVolume = %v, want ErrUnsupported", err)
	}
	if _, err := sim.DeleteVolume(ctx, fkSR, "x"); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("simulator DeleteVolume = %v, want ErrUnsupported", err)
	}
}

func TestLive_MountISO_RunningVM(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var dm vp.DeviceManager = p

	// A running VM without a CD drive: the drive is created, PLUGGED, then loaded.
	f.resetCalls()
	ok(t, nil2(dm.MountISO(ctx, fkVMRun, fkDVDUUID))) // the id ListVolumes gives for the DVD drive
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VBD.create", "VBD.plug", "VBD.insert"}) {
		t.Errorf("MountISO on a running VM sent %v", got)
	}
	cd := fakeCD(f, fkVMRun)
	if cd == nil || s(cd["VDI"]) != fkDVD || cd["empty"] != false || cd["currently_attached"] != true || s(cd["mode"]) != "RO" {
		t.Fatalf("CD drive of the running VM = %+v", cd)
	}
	// swapping the medium on the now existing drive: eject + insert, no new drive
	f.resetCalls()
	ok(t, nil2(dm.MountISO(ctx, fkVMRun, fkISOUUID)))
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VBD.eject", "VBD.insert"}) {
		t.Errorf("media swap sent %v", got)
	}
	ok(t, nil2(dm.UnmountISO(ctx, fkVMRun)))
	if cd = fakeCD(f, fkVMRun); cd == nil || cd["empty"] != true {
		t.Errorf("eject on a running VM: %+v", cd)
	}

	// The guest cannot take a hot-plugged drive (no PV drivers): the half-made drive
	// is removed and the error says what to do - the ISO must not look mounted.
	ok(t, nil2(p.PowerOp(ctx, fkVMHalt, vp.PowerStart)))
	vbds := len(strList(f.rec("VM", fkVMHalt)["VBDs"]))
	f.failNext("VBD.plug", "VM_MISSING_PV_DRIVERS", fkVMHalt)
	task, err := dm.MountISO(ctx, fkVMHalt, fkISOUUID)
	fails(t, task, err, vp.ErrConflict)
	if !strings.Contains(err.Error(), "stop the VM") || !strings.Contains(err.Error(), "VM_MISSING_PV_DRIVERS") {
		t.Errorf("error must be actionable and keep the XAPI code: %v", err)
	}
	if fakeCD(f, fkVMHalt) != nil || len(strList(f.rec("VM", fkVMHalt)["VBDs"])) != vbds {
		t.Error("a failed hot-add left a CD drive behind")
	}
}

func TestLive_GetMetrics_VMRowsWithoutGuestTools(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	base := time.Now().Add(-10*time.Minute).Unix() / 60 * 60
	vm := "AVERAGE:vm:vm-uuid-run:"
	f.configure(func() {
		f.rrdStep = 60
		// What a guest WITHOUT the Xen tools publishes: no cpuN on some XAPI versions
		// (cpu_usage instead), no memory_internal_free, an emulated disk (hda).
		f.rrdLegend = []string{vm + "cpu_usage", vm + "memory", vm + "memory_target", vm + "runstate_fullrun",
			vm + "vif_0_rx", vm + "vbd_hda_write"}
		f.rrdRows = []fakeRRDRow{
			{base, []string{"NaN", "NaN", "NaN", "NaN", "NaN", "NaN"}},              // nothing at all
			{base + 60, []string{"NaN", "NaN", "4294967296", "0.5", "NaN", "NaN"}},  // only columns we do not report
			{base + 120, []string{"0.25", "NaN", "4294967296", "0.5", "10", "100"}}, // no memory figure in the RRD
			{base + 180, []string{"0.0", "2147483648", "NaN", "NaN", "NaN", "NaN"}}, // an idle VM is a real sample
		}
	})
	f.set("VM", fkVMRun, "memory_dynamic_max", gib(3))

	ms, err := p.GetMetrics(ctx, fkVMRun, vp.MetricWindow{Since: time.Unix(base-1, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if len(ms.Samples) != 2 {
		t.Fatalf("rows with no reportable value must be dropped, not turned into zero samples: %+v", ms.Samples)
	}
	a, b := ms.Samples[0], ms.Samples[1]
	// MemLimitBytes comes from the VM record (memory_dynamic_max) when the RRD has no
	// "memory" value; MemUsageBytes stays unknown (0) rather than being invented.
	if !a.Timestamp.Equal(time.Unix(base+120, 0)) || !floatEq(a.CPUPercent, 25) || a.MemLimitBytes != 3<<30 ||
		a.MemUsageBytes != 0 || a.NetRxBytes != 600 || a.DiskWriteBytes != 6000 {
		t.Errorf("sample without an RRD memory value = %+v", a)
	}
	// With "memory" but no memory_internal_free: the memory the domain holds.
	if !b.Timestamp.Equal(time.Unix(base+180, 0)) || b.CPUPercent != 0 || b.MemLimitBytes != 2<<30 || b.MemUsageBytes != 2<<30 {
		t.Errorf("sample of an idle VM without guest tools = %+v", b)
	}
}

func TestLive_GuestInfo(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var ga vp.GuestAgentProvider = p

	// loopback addresses are not guest addresses
	f.configure(func() {
		f.objs["VM_guest_metrics"]["OpaqueRef:gm-run"]["networks"].(frec)["1/ip"] = "127.0.0.1"
	})
	gi, err := ga.GuestInfo(ctx, fkVMRun)
	if err != nil {
		t.Fatal(err)
	}
	if !gi.AgentConnected || gi.OS != "Debian GNU/Linux 12 (bookworm)" || gi.Hostname != "prod-web-01" ||
		!reflect.DeepEqual(gi.IPAddresses, []string{"10.0.0.11", "fe80::1"}) || !strings.Contains(gi.Note, "8.4.0-1") {
		t.Errorf("GuestInfo(running VM with tools) = %+v", gi)
	}

	// a stopped VM: not connected, with the reason - not an error
	gi, err = ga.GuestInfo(ctx, fkVMHalt)
	if err != nil || gi == nil || gi.AgentConnected || !strings.Contains(gi.Note, "halted") || gi.OS != "" || len(gi.IPAddresses) != 0 {
		t.Errorf("GuestInfo(halted VM) = %+v, %v", gi, err)
	}
	// a running VM whose guest never published anything
	ok(t, nil2(p.PowerOp(ctx, fkVMHalt, vp.PowerStart)))
	gi, err = ga.GuestInfo(ctx, fkVMHalt)
	if err != nil || gi.AgentConnected || !strings.Contains(gi.Note, "not connected") {
		t.Errorf("GuestInfo(no guest metrics) = %+v, %v", gi, err)
	}
	// an empty guest-metrics record (HVM guest without PV drivers) is not "connected"
	f.configure(func() {
		f.put("VM_guest_metrics", "OpaqueRef:gm-empty", frec{"uuid": "gm-uuid-empty", "networks": frec{},
			"os_version": frec{}, "PV_drivers_version": frec{}, "PV_drivers_detected": false})
		f.objs["VM"][fkVMHalt]["guest_metrics"] = "OpaqueRef:gm-empty"
	})
	gi, err = ga.GuestInfo(ctx, fkVMHalt)
	if err != nil || gi.AgentConnected || !strings.Contains(gi.Note, "not connected") {
		t.Errorf("GuestInfo(empty guest metrics) = %+v, %v", gi, err)
	}
	// PV drivers present but nothing else reported yet
	f.set("VM_guest_metrics", "OpaqueRef:gm-empty", "PV_drivers_detected", true)
	gi, err = ga.GuestInfo(ctx, fkVMHalt)
	if err != nil || !gi.AgentConnected || gi.OS != "" || !strings.Contains(gi.Note, "PV drivers detected") {
		t.Errorf("GuestInfo(PV drivers only) = %+v, %v", gi, err)
	}
	// a guest-metrics ref that no longer exists is the soft state too
	f.set("VM", fkVMHalt, "guest_metrics", "OpaqueRef:gm-gone")
	gi, err = ga.GuestInfo(ctx, fkVMHalt)
	if err != nil || gi.AgentConnected {
		t.Errorf("GuestInfo(dangling guest metrics) = %+v, %v", gi, err)
	}

	// real failures stay errors
	if gi, err := ga.GuestInfo(ctx, "OpaqueRef:nope"); gi != nil || !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GuestInfo(unknown VM) = %+v, %v", gi, err)
	}
	f.failNext("VM_guest_metrics.get_record", "INTERNAL_ERROR", "boom")
	if gi, err := ga.GuestInfo(ctx, fkVMRun); gi != nil || err == nil {
		t.Errorf("a failed guest-metrics read must be an error, got %+v, %v", gi, err)
	}
	if _, err := New("sim").GuestInfo(ctx, fkVMRun); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("simulator GuestInfo = %v, want ErrUnsupported", err)
	}
}

func TestLive_SetResources(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	var rc vp.ResourceController = p
	sched := func(vm string) frec { return f.rec("VM", vm)["VCPUs_params"].(frec) }
	labels := func(vm string) map[string]string {
		d, err := p.GetVM(ctx, vm)
		if err != nil {
			t.Fatal(err)
		}
		return d.Labels
	}

	// XAPI reports the CPU speed as a decimal string ("2900.012")
	if hosts, err := p.ListHosts(ctx); err != nil || hosts[0].CPUMHz != 2900 {
		t.Fatalf("host CPU speed = %+v, %v; want 2900 MHz", hosts, err)
	}

	// --- CPU: shares -> weight; limit in MHz -> cap in % of one 2900 MHz CPU ---
	f.resetCalls()
	ok(t, nil2(rc.SetResources(ctx, fkVMRun, vp.ResourceSpec{CPUShares: 512, CPULimitMHz: 1450})))
	if got := sched(fkVMRun); !reflect.DeepEqual(got, frec{"weight": "512", "cap": "50"}) {
		t.Fatalf("VCPUs_params = %+v, want weight 512 / cap 50", got)
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VM.remove_from_VCPUs_params", "VM.add_to_VCPUs_params",
		"VM.remove_from_VCPUs_params", "VM.add_to_VCPUs_params"}) {
		t.Errorf("SetResources sent %v", got)
	}
	l := labels(fkVMRun)
	if l[labelCPUShares] != "512" || l[labelCPUCapPct] != "50" || l["team"] != "web" {
		t.Errorf("applied values must be readable back as labels (and keep the VM's own): %+v", l)
	}
	if oc := f.rec("VM", fkVMRun)["other_config"].(frec); !reflect.DeepEqual(oc, frec{"team": "web"}) {
		t.Errorf("the resource labels must not be written into other_config: %+v", oc)
	}
	// a zero field is left alone; an existing key is replaced, not duplicated
	ok(t, nil2(rc.SetResources(ctx, fkVMRun, vp.ResourceSpec{CPUShares: 256})))
	if got := sched(fkVMRun); !reflect.DeepEqual(got, frec{"weight": "256", "cap": "50"}) {
		t.Errorf("VCPUs_params = %+v, want weight 256 / cap 50", got)
	}
	// a limit above what 4 vCPUs can use is the VM's ceiling
	ok(t, nil2(rc.SetResources(ctx, fkVMRun, vp.ResourceSpec{CPULimitMHz: 1000000})))
	if got := s(sched(fkVMRun)["cap"]); got != "400" {
		t.Errorf("cap = %s, want 400 (4 vCPUs)", got)
	}

	// --- memory: reservation / limit -> the dynamic range ---
	f.set("VM", fkVMHalt, "memory_static_min", strconv.FormatInt(512<<20, 10))
	f.resetCalls()
	ok(t, nil2(rc.SetResources(ctx, fkVMHalt, vp.ResourceSpec{MemoryReservationMB: 1024, MemoryLimitMB: 1536})))
	if c := f.callsOf("VM.set_memory_dynamic_range"); len(c) != 1 ||
		!reflect.DeepEqual(c[0].args, []any{fkVMHalt, strconv.FormatInt(1024<<20, 10), strconv.FormatInt(1536<<20, 10)}) {
		t.Fatalf("VM.set_memory_dynamic_range(vm, min, max) args = %+v", c)
	}
	if f.str("VM", fkVMHalt, "memory_dynamic_min") != gib(1) || f.str("VM", fkVMHalt, "memory_static_max") != gib(2) {
		t.Errorf("dynamic range not applied (or static range touched): %+v", f.rec("VM", fkVMHalt))
	}
	if l = labels(fkVMHalt); l[labelMemResMB] != "1024" || l[labelMemLimMB] != "1536" {
		t.Errorf("memory labels = %+v", l)
	}
	ok(t, nil2(rc.SetResources(ctx, fkVMHalt, vp.ResourceSpec{MemoryLimitMB: 2048}))) // reservation left alone
	if f.str("VM", fkVMHalt, "memory_dynamic_min") != gib(1) || f.str("VM", fkVMHalt, "memory_dynamic_max") != gib(2) {
		t.Errorf("only the limit must change: %+v", f.rec("VM", fkVMHalt))
	}
	if l = labels(fkVMHalt); l[labelMemLimMB] != "" {
		t.Errorf("a limit equal to the VM's memory is no limit: %+v", l)
	}
	// through ReconfigureVM as well
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{Resources: &vp.ResourceSpec{CPUShares: 300}})))
	if got := s(sched(fkVMHalt)["weight"]); got != "300" {
		t.Errorf("ReconfigureVM(Resources) weight = %q", got)
	}

	// --- refusals: validated before anything is sent ---
	f.resetCalls()
	for _, bad := range []vp.ResourceSpec{
		{MemoryReservationMB: 4096},                      // above the static maximum
		{MemoryReservationMB: 256},                       // below the static minimum
		{MemoryReservationMB: 1500, MemoryLimitMB: 1200}, // reservation > limit
		{CPUShares: -1}, {CPUShares: 70000},
	} {
		task, err := rc.SetResources(ctx, fkVMHalt, bad)
		fails(t, task, err, vp.ErrInvalidSpec)
	}
	for _, none := range []vp.ResourceSpec{{CPUReservationMHz: 100}, {MemoryShares: 10}, {CPUShares: 10, CPUReservationMHz: 1}} {
		task, err := rc.SetResources(ctx, fkVMHalt, none) // no Xen equivalent: never approximated
		fails(t, task, err, vp.ErrUnsupported)
	}
	task, err := rc.SetResources(ctx, "OpaqueRef:nope", vp.ResourceSpec{CPUShares: 10})
	fails(t, task, err, vp.ErrNotFound)
	task, err = rc.SetResources(ctx, fkDom0, vp.ResourceSpec{CPUShares: 10})
	fails(t, task, err, vp.ErrConflict)
	f.set("host", fkHost1, "cpu_info", frec{"cpu_count": "16"}) // speed unknown: MHz cannot become a cap
	task, err = rc.SetResources(ctx, fkVMRun, vp.ResourceSpec{CPULimitMHz: 1000})
	fails(t, task, err, vp.ErrUnsupported)
	if got := f.methods(); len(got) != 0 {
		t.Errorf("refused resource specs sent %v", got)
	}
	// XAPI's own refusal surfaces with its sentinel
	f.failNext("VM.set_memory_dynamic_range", "MEMORY_CONSTRAINT_VIOLATION", "x")
	task, err = rc.SetResources(ctx, fkVMHalt, vp.ResourceSpec{MemoryLimitMB: 1536})
	fails(t, task, err, vp.ErrInvalidSpec)
	if _, err := New("sim").SetResources(ctx, fkVMRun, vp.ResourceSpec{CPUShares: 10}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("simulator SetResources = %v, want ErrUnsupported", err)
	}
}

func TestLive_ConsoleStream_TunnelNotAContractConsole(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()

	// The contract console (a host:port for a VNC client) is NOT offered.
	if p.Capabilities().Has(vp.CapConsole) {
		t.Fatal("CapConsole must not be advertised: XAPI has no dialable VNC port")
	}
	if _, isConsole := any(p).(vp.ConsoleProvider); isConsole {
		t.Fatal("the provider must not implement vp.ConsoleProvider")
	}

	// The stream console IS offered, through the additive stream contract.
	if _, isStream := any(p).(vp.ConsoleStreamProvider); !isStream || !p.Capabilities().Has(vp.CapConsoleStream) {
		t.Fatal("a live XAPI provider must implement vp.ConsoleStreamProvider and advertise CapConsoleStream")
	}
	if New("sim").Capabilities().Has(vp.CapConsoleStream) {
		t.Fatal("the simulator has no console stream and must not advertise one")
	}
	// The tunnel itself works: CONNECT /console?uuid=..., then raw RFB both ways.
	f.resetCalls()
	stream, err := p.ConsoleStream(ctx, fkVMRun)
	if err != nil {
		t.Fatal(err)
	}
	banner := make([]byte, len(fakeRFBBanner))
	if _, err := io.ReadFull(stream, banner); err != nil || string(banner) != fakeRFBBanner {
		t.Fatalf("first bytes of the console = %q, %v; want the RFB banner", banner, err)
	}
	if _, err := stream.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(stream, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("console did not carry the client bytes: %q, %v", echo, err)
	}
	if err := stream.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	reqs := f.httpRequests("/console")
	consoleRef := strList(f.rec("VM", fkVMRun)["consoles"])[0]
	if len(reqs) != 1 || !reqs[0].viaCookie || reqs[0].viaQuery || reqs[0].query["uuid"] != f.str("console", consoleRef, "uuid") {
		t.Errorf("console request = %+v; want one CONNECT with the console uuid and the session as a cookie", reqs)
	}

	// no console without a running VM
	if st, err := p.ConsoleStream(ctx, fkVMHalt); st != nil || !errors.Is(err, vp.ErrConflict) {
		t.Errorf("ConsoleStream(halted VM) = %v, %v; want ErrConflict", st, err)
	}
	if st, err := p.ConsoleStream(ctx, "OpaqueRef:nope"); st != nil || !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ConsoleStream(unknown VM) = %v, %v; want ErrNotFound", st, err)
	}
	// XAPI refusing the session is an error, not a dead stream
	f.configure(func() { f.rejectCookie = true })
	if st, err := p.ConsoleStream(ctx, fkVMRun); st != nil || err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("ConsoleStream(refused session) = %v, %v", st, err)
	}
	f.configure(func() { f.rejectCookie = false; f.dropConsoles(fkVMRun) })
	if st, err := p.ConsoleStream(ctx, fkVMRun); st != nil || !errors.Is(err, vp.ErrConflict) {
		t.Errorf("ConsoleStream(VM without an rfb console) = %v, %v; want ErrConflict", st, err)
	}
	if _, err := New("sim").ConsoleStream(ctx, fkVMRun); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("simulator ConsoleStream = %v, want ErrUnsupported", err)
	}
}

func TestLive_Suspend_GuestWithoutTools(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	f.set("VM", fkVMRun, "_no_tools", true)

	task, err := p.PowerOp(ctx, fkVMRun, vp.PowerSuspend)
	fails(t, task, err, vp.ErrConflict)
	if !strings.Contains(err.Error(), "guest tools") || !strings.Contains(err.Error(), "VM_LACKS_FEATURE") {
		t.Errorf("the refusal must say why in plain words and keep the XAPI code: %v", err)
	}
	if f.str("VM", fkVMRun, "power_state") != "Running" {
		t.Error("a refused suspend changed the VM state")
	}
	// stop still works for such a guest: clean shutdown refused -> hard shutdown
	ok(t, nil2(p.PowerOp(ctx, fkVMRun, vp.PowerStop)))
	if f.str("VM", fkVMRun, "power_state") != "Halted" || f.counter(fkVMRun, "_hard_shutdowns") != 1 {
		t.Error("stop of a guest without tools must fall back to a hard shutdown")
	}
}

func TestWire_FaultMessagesAreReadable(t *testing.T) {
	cases := []struct {
		params   []string
		sentinel error
		want     string
	}{
		{[]string{"VM_BAD_POWER_STATE", "OpaqueRef:vm", "running", "halted"}, vp.ErrConflict, "the VM is halted but this operation needs it running"},
		{[]string{"VM_LACKS_FEATURE", "OpaqueRef:vm"}, vp.ErrConflict, "Xen guest tools"},
		{[]string{"VM_LACKS_FEATURE_SUSPEND", "OpaqueRef:vm"}, vp.ErrConflict, "Xen guest tools"},
		{[]string{"HANDLE_INVALID", "VDI", "OpaqueRef:gone"}, vp.ErrNotFound, "the VDI object does not exist"},
		{[]string{"SR_FULL", "1000", "10"}, vp.ErrConflict, "1000 bytes requested, 10 available"},
		{[]string{"VDI_IN_USE", "OpaqueRef:vdi", "destroy"}, vp.ErrConflict, "the virtual disk is in use"},
		{[]string{"OPERATION_NOT_ALLOWED", "VBD still attached"}, vp.ErrConflict, "does not allow this operation"},
		{[]string{"VM_REQUIRES_SR", "OpaqueRef:vm", "OpaqueRef:sr"}, vp.ErrConflict, "the target host cannot see"},
		{[]string{"HOST_NOT_ENOUGH_FREE_MEMORY", "4096", "1024"}, vp.ErrConflict, "4096 bytes needed, 1024 free"},
		{[]string{"VM_NO_SUSPEND_SR", "OpaqueRef:vm"}, vp.ErrConflict, "no suspend-image storage repository"},
		{[]string{"SR_OPERATION_NOT_SUPPORTED", "OpaqueRef:sr"}, vp.ErrUnsupported, "does not support the operation"},
		{[]string{"MESSAGE_REMOVED"}, vp.ErrUnsupported, "does not provide the operation"},
		{[]string{"MEMORY_CONSTRAINT_VIOLATION", "x"}, vp.ErrInvalidSpec, "static_min <= dynamic_min"},
	}
	for _, c := range cases {
		err := mapXapiErr(&xapiFault{code: c.params[0], params: c.params})
		if !errors.Is(err, c.sentinel) {
			t.Errorf("%s -> %v, want sentinel %v", c.params[0], err, c.sentinel)
		}
		if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), c.params[0]) || faultCode(err) != c.params[0] {
			t.Errorf("%s message = %q; want %q, the code, and the fault kept", c.params[0], err, c.want)
		}
	}
	// A code with a hint but no sentinel stays sentinel-free (it is not a 4xx of ours).
	err := mapXapiErr(&xapiFault{code: "SESSION_INVALID", params: []string{"SESSION_INVALID", "OpaqueRef:s"}})
	if !strings.Contains(err.Error(), "session is no longer valid") || faultCode(err) != "SESSION_INVALID" {
		t.Errorf("SESSION_INVALID message = %v", err)
	}
	for _, sentinel := range []error{vp.ErrNotFound, vp.ErrConflict, vp.ErrInvalidSpec, vp.ErrUnsupported} {
		if errors.Is(err, sentinel) {
			t.Errorf("SESSION_INVALID must not match %v", sentinel)
		}
	}
}

// TestLive_ListClusters_UnnamedPool: a fresh XCP-ng pool has an empty name_label;
// the cluster is then named after the pool master, never left blank.
func TestLive_ListClusters_UnnamedPool(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()

	f.set("pool", fkPool, "name_label", "")
	cl, err := p.ListClusters(ctx)
	if err != nil || len(cl) != 1 || cl[0].ID != fkPool || cl[0].Name != "xcp-host-1" {
		t.Fatalf("unnamed pool: %+v, %v; want the master host's name_label", cl, err)
	}
	// the master is the one named, not merely the first host
	f.set("pool", fkPool, "master", fkHost2)
	if cl, err = p.ListClusters(ctx); err != nil || len(cl) != 1 || cl[0].Name != "xcp-host-2" {
		t.Fatalf("unnamed pool, master host-2: %+v, %v", cl, err)
	}
	// a named pool keeps its own name and costs no host lookup
	f.set("pool", fkPool, "name_label", "prod-pool")
	f.resetCalls()
	if cl, err = p.ListClusters(ctx); err != nil || len(cl) != 1 || cl[0].Name != "prod-pool" {
		t.Fatalf("named pool: %+v, %v", cl, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.method == "host.get_all_records" {
			t.Errorf("a named pool must not fetch the host records")
		}
	}
}
