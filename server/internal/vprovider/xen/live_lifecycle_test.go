package xen

import (
	"context"
	"reflect"
	"strings"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func TestLive_CreateVM_DisksAndNICs(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	usedBefore := i64(f.rec("SR", fkSR)["physical_utilisation"])

	task, err := p.CreateVM(ctx, vp.VMSpec{
		Name: "new-vm", HostID: fkHost2, VCPUs: 2, MemoryMB: 2048, Firmware: vp.FirmwareUEFI,
		Disks:  []vp.DiskSpec{{CapacityGB: 30, StorageID: fkSR}, {CapacityGB: 5}}, // 2nd: pool default SR
		NICs:   []vp.NICSpec{{NetworkID: fkNet1, MAC: "aa:bb:cc:dd:ee:01"}, {NetworkID: fkNetVLAN}},
		Labels: map[string]string{"env": "test"},
	})
	ref := ok(t, nil2(task, err)).EntityID

	vm := f.rec("VM", ref)
	if vm == nil {
		t.Fatalf("task names VM %q but XAPI has no such VM", ref)
	}
	if s(vm["name_label"]) != "new-vm" || s(vm["VCPUs_max"]) != "2" || s(vm["VCPUs_at_startup"]) != "2" ||
		s(vm["memory_static_max"]) != gib(2) || s(vm["memory_dynamic_min"]) != gib(2) ||
		s(vm["affinity"]) != fkHost2 || s(vm["power_state"]) != "Halted" || vm["is_a_template"] != false {
		t.Errorf("VM record wrong: %+v", vm)
	}
	if s(vm["HVM_boot_params"].(frec)["firmware"]) != "uefi" || s(vm["HVM_boot_policy"]) != "BIOS order" {
		t.Errorf("UEFI firmware not requested: %+v", vm["HVM_boot_params"])
	}
	if s(vm["other_config"].(frec)["env"]) != "test" {
		t.Errorf("labels not stored in other_config: %+v", vm["other_config"])
	}

	// disks: one VDI per DiskSpec on the requested SR, one VBD each
	disks := f.vmDisks(ref)
	if len(disks) != 2 {
		t.Fatalf("VM has %d disk VBDs, want 2", len(disks))
	}
	wantSize := []string{gib(30), gib(5)}
	for i, d := range disks {
		vbd, vdi := f.rec("VBD", d[0]), f.rec("VDI", d[1])
		if vdi == nil {
			t.Fatalf("disk %d: VBD points to a missing VDI", i)
		}
		if s(vdi["SR"]) != fkSR || s(vdi["virtual_size"]) != wantSize[i] {
			t.Errorf("disk %d VDI wrong: %+v", i, vdi)
		}
		if s(vbd["type"]) != "Disk" || s(vbd["mode"]) != "RW" || vbd["bootable"] != (i == 0) ||
			s(vbd["userdevice"]) != []string{"0", "1"}[i] {
			t.Errorf("disk %d VBD wrong: %+v", i, vbd)
		}
	}
	if got := i64(f.rec("SR", fkSR)["physical_utilisation"]) - usedBefore; got != 35*fkGiB {
		t.Errorf("SR utilisation grew by %d, want 35 GiB", got)
	}

	// NICs: one VIF per NICSpec on the requested network
	vifs := strList(vm["VIFs"])
	if len(vifs) != 2 {
		t.Fatalf("VM has %d VIFs, want 2", len(vifs))
	}
	v0, v1 := f.rec("VIF", vifs[0]), f.rec("VIF", vifs[1])
	if s(v0["network"]) != fkNet1 || s(v0["MAC"]) != "aa:bb:cc:dd:ee:01" || s(v0["MTU"]) != "1500" || s(v0["device"]) != "0" {
		t.Errorf("VIF 0 wrong: %+v", v0)
	}
	if s(v1["network"]) != fkNetVLAN || s(v1["MAC"]) == "" || s(v1["MTU"]) != "9000" || s(v1["device"]) != "1" {
		t.Errorf("VIF 1 wrong (MAC must be XAPI-generated, MTU from the network): %+v", v1)
	}

	// the new VM is readable back through the provider with its real devices
	d, err := p.GetVM(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "new-vm" || d.VCPUs != 2 || d.MemoryMB != 2048 || d.Firmware != vp.FirmwareUEFI ||
		len(d.Disks) != 2 || d.Disks[0].CapacityGB != 30 || d.Disks[1].CapacityGB != 5 ||
		len(d.NICs) != 2 || d.NICs[0].MAC != "aa:bb:cc:dd:ee:01" || d.NICs[1].NetworkID != fkNetVLAN {
		t.Errorf("GetVM of the created VM: %+v", d.VM)
	}

	// a boot ISO becomes a read-only CD VBD; an existing VDI can be attached as a disk
	_, existing := f.vmDisks(fkVMHalt)[0][0], f.vmDisks(fkVMHalt)[0][1]
	task, err = p.CreateVM(ctx, vp.VMSpec{Name: "iso-vm", VCPUs: 1, MemoryMB: 512, BootISO: fkISOUUID, IsTemplate: true,
		Disks: []vp.DiskSpec{{SourcePath: f.str("VDI", existing, "uuid")}}})
	ref2 := ok(t, nil2(task, err)).EntityID
	var cd, disk frec
	for _, vbd := range strList(f.rec("VM", ref2)["VBDs"]) {
		if r := f.rec("VBD", vbd); s(r["type"]) == "CD" {
			cd = r
		} else {
			disk = r
		}
	}
	if cd == nil || s(cd["VDI"]) != fkISO || s(cd["mode"]) != "RO" || s(cd["userdevice"]) != "3" {
		t.Errorf("boot ISO VBD wrong: %+v", cd)
	}
	if disk == nil || s(disk["VDI"]) != existing {
		t.Errorf("SourcePath disk must attach the existing VDI: %+v", disk)
	}
	if f.rec("VM", ref2)["is_a_template"] != true {
		t.Error("IsTemplate not applied")
	}
}

func TestLive_CreateVM_FailureLeavesNothingBehind(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	vmsBefore, vdisBefore := f.refs("VM"), f.refs("VDI")
	usedBefore := s(f.rec("SR", fkSR)["physical_utilisation"])
	unchanged := func(what string) {
		t.Helper()
		if !reflect.DeepEqual(f.refs("VM"), vmsBefore) {
			t.Errorf("%s: VM set changed: %v", what, f.refs("VM"))
		}
		if !reflect.DeepEqual(f.refs("VDI"), vdisBefore) {
			t.Errorf("%s: VDI set changed (leaked disk): %v", what, f.refs("VDI"))
		}
		if got := s(f.rec("SR", fkSR)["physical_utilisation"]); got != usedBefore {
			t.Errorf("%s: SR utilisation %s, want %s", what, got, usedBefore)
		}
	}

	// SR_FULL on the SECOND disk: the VM and the first disk must be rolled back.
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: "too-big", VCPUs: 1, MemoryMB: 512,
		Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: fkSR}, {CapacityGB: 100, StorageID: fkSRSmall}}})
	fails(t, task, err, vp.ErrConflict)
	if !strings.Contains(err.Error(), "SR_FULL") {
		t.Errorf("error must name the XAPI code: %v", err)
	}
	unchanged("SR_FULL")

	// a XAPI fault while creating a VIF: same rollback
	f.failNext("VIF.create", "MAC_INVALID", "zz")
	task, err = p.CreateVM(ctx, vp.VMSpec{Name: "bad-nic", VCPUs: 1, MemoryMB: 512,
		Disks: []vp.DiskSpec{{CapacityGB: 1}}, NICs: []vp.NICSpec{{NetworkID: fkNet1}}})
	fails(t, task, err, vp.ErrInvalidSpec)
	unchanged("VIF fault")

	// VM.create itself refused
	f.failNext("VM.create", "LICENCE_RESTRICTION", "feature")
	task, err = p.CreateVM(ctx, vp.VMSpec{Name: "nope", VCPUs: 1, MemoryMB: 512})
	fails(t, task, err, vp.ErrUnsupported)
	unchanged("VM.create fault")

	// invalid specs are rejected BEFORE VM.create is sent
	f.resetCalls()
	for name, spec := range map[string]vp.VMSpec{
		"no name":      {Name: " ", VCPUs: 1, MemoryMB: 512},
		"no cpu":       {Name: "x", VCPUs: 0, MemoryMB: 512},
		"unknown SR":   {Name: "x", VCPUs: 1, MemoryMB: 512, Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: "OpaqueRef:no-sr"}}},
		"zero disk":    {Name: "x", VCPUs: 1, MemoryMB: 512, Disks: []vp.DiskSpec{{CapacityGB: 0}}},
		"unknown VDI":  {Name: "x", VCPUs: 1, MemoryMB: 512, Disks: []vp.DiskSpec{{SourcePath: "no-such-vdi"}}},
		"unknown net":  {Name: "x", VCPUs: 1, MemoryMB: 512, NICs: []vp.NICSpec{{NetworkID: "OpaqueRef:no-net"}}},
		"unknown host": {Name: "x", VCPUs: 1, MemoryMB: 512, HostID: "OpaqueRef:no-host"},
		"unknown ISO":  {Name: "x", VCPUs: 1, MemoryMB: 512, BootISO: "missing.iso"},
	} {
		task, err := p.CreateVM(ctx, spec)
		if err == nil || task != nil {
			t.Errorf("%s: expected ErrInvalidSpec, got task=%+v err=%v", name, task, err)
			continue
		}
		fails(t, task, err, vp.ErrInvalidSpec)
	}
	for name, spec := range map[string]vp.VMSpec{
		"tpm":        {Name: "x", VCPUs: 1, MemoryMB: 512, TPM: true},
		"cloud-init": {Name: "x", VCPUs: 1, MemoryMB: 512, CloudInit: &vp.CloudInitSpec{Hostname: "h"}},
		"disk qos":   {Name: "x", VCPUs: 1, MemoryMB: 512, Disks: []vp.DiskSpec{{CapacityGB: 1, QoS: &vp.DiskQoS{TotalIOPS: 10}}}},
	} {
		task, err := p.CreateVM(ctx, spec)
		if err == nil {
			t.Errorf("%s: expected ErrUnsupported, got success", name)
			continue
		}
		fails(t, task, err, vp.ErrUnsupported)
	}
	if calls := f.callsOf("VM.create"); len(calls) != 0 {
		t.Errorf("invalid specs must not reach VM.create, got %d calls", len(calls))
	}
	unchanged("invalid specs")
}

func TestLive_PowerOps(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	state := func(vm string) string { return f.str("VM", vm, "power_state") }
	op := func(vm string, o vp.PowerOp) (*vp.Task, error) { return p.PowerOp(ctx, vm, o) }

	// start: Halted -> Running via VM.start(vm, false, false)
	f.resetCalls()
	task, err := op(fkVMHalt, vp.PowerStart)
	ok(t, nil2(task, err))
	if state(fkVMHalt) != "Running" || f.str("VM", fkVMHalt, "resident_on") == nullRef {
		t.Fatalf("after start: %s", state(fkVMHalt))
	}
	if c := f.callsOf("VM.start"); len(c) != 1 || !reflect.DeepEqual(c[0].args, []any{fkVMHalt, false, false}) {
		t.Errorf("VM.start args = %+v, want (vm, start_paused=false, force=false)", c)
	}
	// starting a running VM is a conflict (XAPI VM_BAD_POWER_STATE), not a success
	task, err = op(fkVMHalt, vp.PowerStart)
	fails(t, task, err, vp.ErrConflict)
	if !strings.Contains(err.Error(), "VM_BAD_POWER_STATE") {
		t.Errorf("error must carry the XAPI code: %v", err)
	}

	// reset: VM.hard_reboot on the running VM (NOT VM.start, which would fault)
	f.resetCalls()
	task, err = op(fkVMHalt, vp.PowerReset)
	ok(t, nil2(task, err))
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VM.hard_reboot"}) {
		t.Errorf("reset sent %v, want [VM.hard_reboot]", got)
	}
	if f.counter(fkVMHalt, "_hard_reboots") != 1 || state(fkVMHalt) != "Running" {
		t.Errorf("reset effect missing")
	}

	// suspend -> Suspended ; resume -> Running via VM.resume
	task, err = op(fkVMHalt, vp.PowerSuspend)
	ok(t, nil2(task, err))
	if state(fkVMHalt) != "Suspended" {
		t.Fatalf("after suspend: %s", state(fkVMHalt))
	}
	task, err = op(fkVMHalt, vp.PowerSuspend)
	fails(t, task, err, vp.ErrConflict)
	f.resetCalls()
	task, err = op(fkVMHalt, vp.PowerResume)
	ok(t, nil2(task, err))
	if state(fkVMHalt) != "Running" || !reflect.DeepEqual(f.methods(), []string{"VM.resume"}) {
		t.Errorf("resume: state=%s calls=%v", state(fkVMHalt), f.methods())
	}
	// "start" on a suspended VM resumes it
	ok(t, nil2(op(fkVMHalt, vp.PowerSuspend)))
	f.resetCalls()
	ok(t, nil2(op(fkVMHalt, vp.PowerStart)))
	if state(fkVMHalt) != "Running" || !reflect.DeepEqual(f.methods(), []string{"VM.resume"}) {
		t.Errorf("start of a suspended VM: state=%s calls=%v", state(fkVMHalt), f.methods())
	}

	// paused VM: resume / start map to VM.unpause
	f.set("VM", fkVMHalt, "power_state", "Paused")
	f.resetCalls()
	ok(t, nil2(op(fkVMHalt, vp.PowerResume)))
	if state(fkVMHalt) != "Running" || !reflect.DeepEqual(f.methods(), []string{"VM.unpause"}) {
		t.Errorf("resume of a paused VM: state=%s calls=%v", state(fkVMHalt), f.methods())
	}

	// stop: clean shutdown
	f.resetCalls()
	ok(t, nil2(op(fkVMHalt, vp.PowerStop)))
	if state(fkVMHalt) != "Halted" || !reflect.DeepEqual(f.methods(), []string{"VM.clean_shutdown"}) {
		t.Errorf("stop: state=%s calls=%v", state(fkVMHalt), f.methods())
	}
	// stop / reset / suspend / resume of a halted VM: conflict, state untouched
	for _, o := range []vp.PowerOp{vp.PowerStop, vp.PowerReset, vp.PowerSuspend, vp.PowerResume} {
		task, err = op(fkVMHalt, o)
		fails(t, task, err, vp.ErrConflict)
		if state(fkVMHalt) != "Halted" {
			t.Fatalf("%s on a halted VM changed its state to %s", o, state(fkVMHalt))
		}
	}

	// stop falls back to hard_shutdown ONLY when the guest cannot shut down cleanly
	f.set("VM", fkVMRun, "_no_tools", true)
	f.resetCalls()
	ok(t, nil2(op(fkVMRun, vp.PowerStop)))
	if state(fkVMRun) != "Halted" || !reflect.DeepEqual(f.methods(), []string{"VM.clean_shutdown", "VM.hard_shutdown"}) {
		t.Errorf("stop without guest tools: state=%s calls=%v", state(fkVMRun), f.methods())
	}
	// ...any other clean_shutdown failure is reported, not papered over
	ok(t, nil2(op(fkVMRun, vp.PowerStart)))
	f.set("VM", fkVMRun, "_no_tools", false)
	f.failNext("VM.clean_shutdown", "OTHER_OPERATION_IN_PROGRESS", "VM", fkVMRun)
	f.resetCalls()
	task, err = op(fkVMRun, vp.PowerStop)
	fails(t, task, err, vp.ErrConflict)
	if state(fkVMRun) != "Running" || len(f.callsOf("VM.hard_shutdown")) != 0 {
		t.Errorf("a busy VM must not be hard-stopped: state=%s calls=%v", state(fkVMRun), f.methods())
	}

	// an injected XAPI fault on start surfaces, VM stays halted
	f.failNext("VM.start", "HOST_NOT_ENOUGH_FREE_MEMORY", "4294967296", "1024")
	task, err = op(fkVMHalt, vp.PowerStart)
	fails(t, task, err, vp.ErrConflict)
	if state(fkVMHalt) != "Halted" {
		t.Errorf("failed start left the VM %s", state(fkVMHalt))
	}
	// an unmapped XAPI fault is still an error
	f.failNext("VM.start", "INTERNAL_ERROR", "xenopsd died")
	if task, err = op(fkVMHalt, vp.PowerStart); err == nil || task != nil {
		t.Errorf("INTERNAL_ERROR must fail the operation, got task=%+v", task)
	}

	task, err = op("OpaqueRef:nope", vp.PowerStart)
	fails(t, task, err, vp.ErrNotFound)
	task, err = op(fkVMHalt, vp.PowerOp("explode"))
	fails(t, task, err, vp.ErrInvalidSpec)
}

func TestLive_DeleteVM(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	runDisk := f.vmDisks(fkVMRun)[0][1]
	haltDisk := f.vmDisks(fkVMHalt)[0][1]

	// running VM without force: refused, nothing sent to destroy
	task, err := p.DeleteVM(ctx, fkVMRun, vp.DeleteOptions{})
	fails(t, task, err, vp.ErrConflict)
	if !f.exists("VM", fkVMRun) || len(f.callsOf("VM.destroy")) != 0 {
		t.Fatal("refused delete must not touch the VM")
	}

	// XAPI refuses the destroy: error, VM still there
	f.failNext("VM.destroy", "OTHER_OPERATION_IN_PROGRESS", "VM", fkVMHalt)
	task, err = p.DeleteVM(ctx, fkVMHalt, vp.DeleteOptions{})
	fails(t, task, err, vp.ErrConflict)
	if !f.exists("VM", fkVMHalt) {
		t.Fatal("VM vanished although XAPI refused VM.destroy")
	}

	// halted VM, keep disks
	ok(t, nil2(p.DeleteVM(ctx, fkVMHalt, vp.DeleteOptions{})))
	if f.exists("VM", fkVMHalt) {
		t.Error("VM still exists after DeleteVM")
	}
	if !f.exists("VDI", haltDisk) {
		t.Error("disk deleted although DeleteDisks was false")
	}
	if _, err := p.GetVM(ctx, fkVMHalt); !isNotFound(err) {
		t.Errorf("GetVM after delete = %v", err)
	}

	// running VM, force + delete disks: hard_shutdown, destroy, VDI.destroy
	f.resetCalls()
	ok(t, nil2(p.DeleteVM(ctx, fkVMRun, vp.DeleteOptions{Force: true, DeleteDisks: true})))
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VM.hard_shutdown", "VM.destroy", "VDI.destroy"}) {
		t.Errorf("forced delete sent %v", got)
	}
	if f.exists("VM", fkVMRun) || f.exists("VDI", runDisk) {
		t.Error("forced delete with DeleteDisks left the VM or its disk behind")
	}

	// a disk that cannot be deleted is reported (the VM is gone, the error says so)
	ref := ok(t, nil2(p.CreateVM(ctx, vp.VMSpec{Name: "d", VCPUs: 1, MemoryMB: 256, Disks: []vp.DiskSpec{{CapacityGB: 1}}}))).EntityID
	f.failNext("VDI.destroy", "VDI_IN_USE", "x", "destroy")
	task, err = p.DeleteVM(ctx, ref, vp.DeleteOptions{DeleteDisks: true})
	fails(t, task, err, vp.ErrConflict)
	if !strings.Contains(err.Error(), "NOT deleted") {
		t.Errorf("error must say the disk was not deleted: %v", err)
	}

	task, err = p.DeleteVM(ctx, fkDom0, vp.DeleteOptions{Force: true})
	fails(t, task, err, vp.ErrConflict)
	if !f.exists("VM", fkDom0) {
		t.Fatal("control domain deleted")
	}
	task, err = p.DeleteVM(ctx, "OpaqueRef:nope", vp.DeleteOptions{})
	fails(t, task, err, vp.ErrNotFound)
}

func TestLive_ReconfigureVM(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	get := func(k string) string { return f.str("VM", fkVMHalt, k) }

	// grow vCPUs 2 -> 8: max first, then startup (XAPI enforces startup <= max)
	f.resetCalls()
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{VCPUs: ptr(8)})))
	if get("VCPUs_max") != "8" || get("VCPUs_at_startup") != "8" {
		t.Errorf("vCPUs not applied: max=%s startup=%s", get("VCPUs_max"), get("VCPUs_at_startup"))
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VM.set_VCPUs_max", "VM.set_VCPUs_at_startup"}) {
		t.Errorf("grow order = %v", got)
	}
	// shrink 8 -> 1: startup first, then max
	f.resetCalls()
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{VCPUs: ptr(1)})))
	if get("VCPUs_max") != "1" || get("VCPUs_at_startup") != "1" {
		t.Errorf("vCPUs not shrunk: max=%s startup=%s", get("VCPUs_max"), get("VCPUs_at_startup"))
	}
	if got := f.methods(); !reflect.DeepEqual(got, []string{"VM.set_VCPUs_at_startup", "VM.set_VCPUs_max"}) {
		t.Errorf("shrink order = %v", got)
	}

	// memory: all four limits via set_memory_limits(vm, smin, smax, dmin, dmax)
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{MemoryMB: ptr(int64(8192))})))
	for _, k := range []string{"memory_static_min", "memory_static_max", "memory_dynamic_min", "memory_dynamic_max"} {
		if get(k) != gib(8) {
			t.Errorf("%s = %s, want 8 GiB", k, get(k))
		}
	}

	// add a disk + a NIC to the halted VM: created, NOT plugged
	f.resetCalls()
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{
		AddDisks: []vp.DiskSpec{{CapacityGB: 7, StorageID: fkSR}},
		AddNICs:  []vp.NICSpec{{NetworkID: fkNetVLAN}},
		Labels:   map[string]string{"owner": "ops"},
	})))
	disks := f.vmDisks(fkVMHalt)
	if len(disks) != 2 || f.str("VDI", disks[1][1], "virtual_size") != gib(7) || f.rec("VBD", disks[1][0])["currently_attached"] != false {
		t.Errorf("added disk wrong: %+v", disks)
	}
	vifs := strList(f.rec("VM", fkVMHalt)["VIFs"])
	if len(vifs) != 1 || f.str("VIF", vifs[0], "network") != fkNetVLAN {
		t.Errorf("added NIC wrong: %v", vifs)
	}
	if len(f.callsOf("VBD.plug"))+len(f.callsOf("VIF.plug")) != 0 {
		t.Error("devices of a halted VM must not be hot-plugged")
	}
	if s(f.rec("VM", fkVMHalt)["other_config"].(frec)["owner"]) != "ops" {
		t.Error("label not written to other_config")
	}
	// overwriting an existing label works (remove + add; add alone faults MAP_DUPLICATE_KEY)
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{Labels: map[string]string{"owner": "dev"}})))
	if s(f.rec("VM", fkVMHalt)["other_config"].(frec)["owner"]) != "dev" {
		t.Error("label not overwritten")
	}

	// RUNNING VM: XAPI refuses a vCPU/memory change -> conflict, record untouched
	task, err := p.ReconfigureVM(ctx, fkVMRun, vp.VMReconfigureSpec{VCPUs: ptr(16)})
	fails(t, task, err, vp.ErrConflict)
	task, err = p.ReconfigureVM(ctx, fkVMRun, vp.VMReconfigureSpec{MemoryMB: ptr(int64(1024))})
	fails(t, task, err, vp.ErrConflict)
	if f.str("VM", fkVMRun, "VCPUs_max") != "4" || f.str("VM", fkVMRun, "memory_static_max") != gib(4) {
		t.Error("a refused reconfigure changed the VM")
	}
	// ...but devices are hot-added AND plugged
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMRun, vp.VMReconfigureSpec{
		AddDisks: []vp.DiskSpec{{CapacityGB: 3}}, AddNICs: []vp.NICSpec{{NetworkID: fkNet1}}})))
	rd := f.vmDisks(fkVMRun)
	if len(rd) != 2 || f.rec("VBD", rd[1][0])["currently_attached"] != true {
		t.Errorf("disk added to a running VM must be plugged: %+v", rd)
	}
	rv := strList(f.rec("VM", fkVMRun)["VIFs"])
	if len(rv) != 2 || f.rec("VIF", rv[1])["currently_attached"] != true {
		t.Errorf("NIC added to a running VM must be plugged: %v", rv)
	}

	// invalid / unsupported specs: nothing sent
	f.resetCalls()
	task, err = p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{VCPUs: ptr(0)})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{MemoryMB: ptr(int64(-1))})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{VCPUs: ptr(2), AddNICs: []vp.NICSpec{{NetworkID: "OpaqueRef:no"}}})
	fails(t, task, err, vp.ErrInvalidSpec)
	task, err = p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{Resources: &vp.ResourceSpec{CPUReservationMHz: 10}})
	fails(t, task, err, vp.ErrUnsupported)
	task, err = p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{VCPUs: ptr(2), Resources: &vp.ResourceSpec{CPUShares: 99999}})
	fails(t, task, err, vp.ErrInvalidSpec)
	if got := f.methods(); len(got) != 0 {
		t.Errorf("rejected reconfigure specs sent %v", got)
	}
	// SR_FULL while adding a disk: error, no leaked VDI
	vdis := f.refs("VDI")
	task, err = p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{AddDisks: []vp.DiskSpec{{CapacityGB: 50, StorageID: fkSRSmall}}})
	fails(t, task, err, vp.ErrConflict)
	if !reflect.DeepEqual(f.refs("VDI"), vdis) {
		t.Error("failed AddDisks leaked a VDI")
	}
	task, err = p.ReconfigureVM(ctx, "OpaqueRef:nope", vp.VMReconfigureSpec{VCPUs: ptr(2)})
	fails(t, task, err, vp.ErrNotFound)
}
