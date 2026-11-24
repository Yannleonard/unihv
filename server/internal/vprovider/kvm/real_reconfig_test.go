package kvm

import (
	"errors"
	"strings"
	"testing"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// TestReal_Reconfigure proves that every part of a reconfigure takes effect on
// libvirt (read back from the persistent AND, when running, the live definition)
// or is refused: labels in <metadata>, disks and NICs, firmware, CPU topology /
// model, boot order, boot menu, autostart — then the hot operations on the running
// VM (attach / detach, online resize, I/O throttle, CPU shares, storage migration).
func TestReal_Reconfigure(t *testing.T) {
	pr := realProof(t, "reconf")
	id := pr.emptyVM("vm", false, nil)
	defer pr.deleteVM(id)
	reconf := func(what string, spec vp.VMReconfigureSpec) {
		t.Helper()
		if _, err := pr.p.ReconfigureVM(pr.ctx, id, spec); err != nil {
			t.Fatalf("ReconfigureVM %s: %v", what, err)
		}
	}
	inactive := func() string { return rawXML(t, pr.live, id, libvirt.DomainXMLInactive) }

	// --- labels live in the domain <metadata>: another connection sees them ---
	reconf("labels", vp.VMReconfigureSpec{Labels: map[string]string{"env": "prod", "note": "a<b & 'c'"}})
	other, err := NewLiveWithID("kvm-proof-other", pr.live.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if l := getVM(t, other, id).Labels; l["env"] != "prod" || l["note"] != "a<b & 'c'" {
		t.Fatalf("labels are not persisted in libvirt (seen from a second connection): %v", l)
	}
	xmlHas(t, "inactive XML", inactive(), unihvLabelsNS, `key="env"`)
	reconf("label update", vp.VMReconfigureSpec{Labels: map[string]string{"env": "dev"}, RemoveLabels: []string{"note"}})
	if l := getVM(t, other, id).Labels; l["env"] != "dev" || l["note"] != "" {
		t.Fatalf("label update/removal not applied: %v", l)
	}
	// Labels and the template marker do not clobber each other.
	if _, err := pr.p.MarkTemplate(pr.ctx, id, true); err != nil {
		t.Fatalf("MarkTemplate: %v", err)
	}
	if l := getVM(t, pr.p, id).Labels; l["env"] != "dev" || l["unihv.template"] != "true" {
		t.Fatalf("template marker and labels must coexist: %v", l)
	}
	if _, err := pr.p.MarkTemplate(pr.ctx, id, false); err != nil {
		t.Fatal(err)
	}

	// --- stopped VM: devices are added to the persistent definition ---
	reconf("add devices (stopped)", vp.VMReconfigureSpec{
		AddDisks: []vp.DiskSpec{{CapacityGB: 0.0625, Bus: "sata", Cache: "writeback"}},
		AddNICs:  []vp.NICSpec{{NetworkID: "default", Model: "e1000e", MAC: "52:54:00:aa:cc:01"}},
	})
	d := getVM(t, pr.p, id)
	if len(d.Disks) != 2 || d.Disks[1].Bus != "sata" || d.Disks[1].Cache != "writeback" || d.Disks[1].Path == "" {
		t.Fatalf("AddDisks on a stopped VM: %+v", d.Disks)
	}
	if len(d.NICs) != 1 || d.NICs[0].MAC != "52:54:00:aa:cc:01" || d.NICs[0].Model != "e1000e" {
		t.Fatalf("AddNICs on a stopped VM: %+v", d.NICs)
	}
	addedDisk := d.Disks[1].Path
	if !volExists(pr.live, addedDisk) {
		t.Fatalf("the added disk %s is not a real volume", addedDisk)
	}

	// --- firmware ---
	uefi, bios := vp.FirmwareUEFI, vp.FirmwareBIOS
	reconf("firmware uefi", vp.VMReconfigureSpec{Firmware: &uefi})
	if fw := getVM(t, pr.p, id).Firmware; fw != vp.FirmwareUEFI {
		t.Fatalf("firmware after change: %q", fw)
	}
	xmlHas(t, "UEFI definition", inactive(), "firmware='efi'")
	reconf("firmware bios", vp.VMReconfigureSpec{Firmware: &bios})
	if x := inactive(); strings.Contains(x, "firmware='efi'") || strings.Contains(x, "<loader") || strings.Contains(x, "<nvram") {
		t.Fatalf("back to BIOS must drop the EFI firmware, loader and nvram:\n%s", x)
	}
	bogus := vp.Firmware("coreboot")
	if _, err := pr.p.ReconfigureVM(pr.ctx, id, vp.VMReconfigureSpec{Firmware: &bogus}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("unknown firmware must be ErrInvalidSpec, got %v", err)
	}

	// --- CPU topology + model ---
	hc, err := pr.p.HardwareCapabilities(pr.ctx, "", "")
	if err != nil || len(hc.CPUModels) == 0 {
		t.Fatalf("HardwareCapabilities: %v (models %v)", err, hc)
	}
	model := hc.CPUModels[0]
	reconf("cpu", vp.VMReconfigureSpec{CPU: &vp.CPUSpec{Sockets: 1, CoresPerSocket: 2, ThreadsPerCore: 1, Model: model}})
	d = getVM(t, pr.p, id)
	if d.VCPUs != 2 || d.Labels["unihv.cpu.cores"] != "2" || d.Labels["unihv.cpu.model"] != model {
		t.Fatalf("CPU change: %d vCPUs, labels %v (model wanted %q)", d.VCPUs, d.Labels, model)
	}
	xmlHas(t, "CPU definition", inactive(), "<topology sockets='1'", ">"+model+"</model>")
	if _, err := pr.p.ReconfigureVM(pr.ctx, id, vp.VMReconfigureSpec{CPU: &vp.CPUSpec{Model: "no-such-cpu-9000"}}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("a CPU model the host cannot run must be ErrInvalidSpec, got %v", err)
	}

	// --- boot order / boot menu / autostart ---
	yes, no := true, false
	reconf("boot", vp.VMReconfigureSpec{BootOrder: []string{"network", "hd"}, BootMenu: &yes, Autostart: &yes})
	hw := getVM(t, pr.p, id).Hardware
	if len(hw.BootOrder) != 2 || hw.BootOrder[0] != "network" || hw.BootOrder[1] != "hd" || !hw.BootMenu || !hw.Autostart {
		t.Fatalf("boot settings read back: %+v", hw)
	}
	reconf("boot off", vp.VMReconfigureSpec{BootOrder: []string{"hd"}, BootMenu: &no, Autostart: &no})
	hw = getVM(t, pr.p, id).Hardware
	if len(hw.BootOrder) != 1 || hw.BootMenu || hw.Autostart {
		t.Fatalf("boot settings after reset: %+v", hw)
	}
	if _, err := pr.p.ReconfigureVM(pr.ctx, id, vp.VMReconfigureSpec{BootOrder: []string{"usb-stick"}}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("unknown boot device must be ErrInvalidSpec, got %v", err)
	}
	// Nothing was lost along the re-definitions: devices, labels, console password.
	if d := getVM(t, pr.p, id); len(d.Disks) != 2 || len(d.NICs) != 1 || d.Labels["env"] != "dev" {
		t.Fatalf("re-defining the VM lost devices or labels: %d disks %d NICs %v", len(d.Disks), len(d.NICs), d.Labels)
	}
	if !strings.Contains(rawXML(t, pr.live, id, libvirt.DomainXMLInactive|libvirt.DomainXMLSecure), "passwd='") {
		t.Fatal("re-defining the VM dropped the console password")
	}

	// --- running VM ---
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatalf("PowerStart: %v", err)
	}
	for name, spec := range map[string]vp.VMReconfigureSpec{
		"firmware":   {Firmware: &uefi},
		"cpu":        {CPU: &vp.CPUSpec{Sockets: 1, CoresPerSocket: 1, ThreadsPerCore: 1}},
		"boot order": {BootOrder: []string{"hd"}},
	} {
		if _, err := pr.p.ReconfigureVM(pr.ctx, id, spec); !errors.Is(err, vp.ErrConflict) {
			t.Errorf("changing the %s of a running VM must be ErrConflict, got %v", name, err)
		}
	}
	existing := map[string]bool{}
	for _, dk := range getVM(t, pr.p, id).Disks {
		existing[dk.ID] = true
	}
	reconf("hot add", vp.VMReconfigureSpec{
		AddDisks: []vp.DiskSpec{{CapacityGB: 0.0625, Bus: "scsi"}, {CapacityGB: 0.0625}},
		AddNICs:  []vp.NICSpec{{NetworkID: "default", MAC: "52:54:00:aa:cc:02"}},
		Labels:   map[string]string{"hot": "yes"},
	})
	for _, where := range []struct {
		name  string
		flags libvirt.DomainXMLFlags
	}{{"live", 0}, {"persistent", libvirt.DomainXMLInactive}} {
		x := rawXML(t, pr.live, id, where.flags)
		if strings.Count(x, "device='disk'") != 4 || strings.Count(x, "<interface ") != 2 || !strings.Contains(x, `key="hot"`) {
			t.Fatalf("hot-added devices/labels missing from the %s definition:\n%s", where.name, x)
		}
	}
	d = getVM(t, pr.p, id)
	var scsi, hotVirtio vp.Disk
	for _, dk := range d.Disks {
		if existing[dk.ID] {
			continue
		}
		if dk.Bus == "scsi" {
			scsi = dk
		} else {
			hotVirtio = dk
		}
	}
	if scsi.ID == "" || hotVirtio.ID == "" || hotVirtio.Bus != "virtio" {
		t.Fatalf("hot-added disks: %+v", d.Disks)
	}
	if _, err := pr.p.ReconfigureVM(pr.ctx, id, vp.VMReconfigureSpec{AddDisks: []vp.DiskSpec{{CapacityGB: 0.0625, Bus: "floppy"}}}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("AddDisks with an unknown bus must be ErrInvalidSpec, got %v", err)
	}

	// online resize
	if _, err := pr.p.ResizeDisk(pr.ctx, id, hotVirtio.ID, 0.125); err != nil {
		t.Fatalf("online ResizeDisk: %v", err)
	}
	l, dom, _ := pr.live.domainHandle(id)
	if _, capBytes, _, err := l.DomainGetBlockInfo(dom, hotVirtio.Label, 0); err != nil || capBytes != 128<<20 {
		t.Fatalf("block device size after online resize = %d (err %v), want %d", capBytes, err, 128<<20)
	}
	if _, err := pr.p.ResizeDisk(pr.ctx, id, hotVirtio.ID, 0.03); err == nil {
		t.Error("shrinking a disk must fail")
	}
	// I/O throttle on the running disk
	if _, err := pr.p.SetDiskQoS(pr.ctx, id, hotVirtio.ID, vp.DiskQoS{TotalIOPS: 500, ReadBytesSec: 1 << 20}); err != nil {
		t.Fatalf("SetDiskQoS: %v", err)
	}
	xmlHas(t, "live XML after SetDiskQoS", rawXML(t, pr.live, id, 0), "<total_iops_sec>500</total_iops_sec>", "<read_bytes_sec>1048576</read_bytes_sec>")
	xmlHas(t, "persistent XML after SetDiskQoS", inactive(), "<total_iops_sec>500</total_iops_sec>")
	if q := getVM(t, pr.p, id).Labels["unihv.qos."+hotVirtio.Label+".totalIops"]; q != "500" {
		t.Errorf("QoS not surfaced by GetVM: %q", q)
	}
	// CPU shares (cgroup). Needs a cgroup CPU controller on the host.
	if _, err := pr.p.SetResources(pr.ctx, id, vp.ResourceSpec{CPUShares: 512}); err != nil {
		t.Logf("SetResources not exercisable on this host (no usable cgroup CPU controller?): %v", err)
	} else {
		xmlHas(t, "live XML after SetResources", rawXML(t, pr.live, id, 0), "<shares>512</shares>")
	}
	// live storage migration (block copy + pivot)
	before := hotVirtio.Path
	if _, err := pr.p.MigrateStorage(pr.ctx, id, hotVirtio.ID, "default"); err != nil {
		t.Fatalf("MigrateStorage: %v", err)
	}
	var after string
	for _, dk := range getVM(t, pr.p, id).Disks {
		if dk.Label == hotVirtio.Label {
			after = dk.Path
		}
	}
	if after == "" || after == before || !volExists(pr.live, after) {
		t.Fatalf("after MigrateStorage the disk is at %q (was %q)", after, before)
	}
	pr.own(strings.TrimPrefix(before, "/var/lib/libvirt/images/"))
	_ = pr.live.deleteVolumeByPath(before) // the old copy is no longer used

	// hot detach
	if _, err := pr.p.DetachDisk(pr.ctx, id, scsi.ID); err != nil {
		t.Fatalf("DetachDisk: %v", err)
	}
	if d := getVM(t, pr.p, id); len(d.Disks) != 3 {
		t.Fatalf("DetachDisk reported success but the running VM still has %d disks", len(d.Disks))
	}
	_ = pr.live.deleteVolumeByPath(scsi.Path)
	// A PCIe NIC unplug needs the guest OS to release the device. This guest has no
	// OS: the provider must say the unplug is PENDING, not that it is done.
	_, err = pr.p.DetachNIC(pr.ctx, id, "52:54:00:aa:cc:02")
	liveNICs := len(getVM(t, pr.p, id).NICs)
	switch {
	case err == nil && liveNICs != 1:
		t.Fatalf("DetachNIC reported success but the running VM still has %d NICs", liveNICs)
	case err != nil && (!errors.Is(err, vp.ErrConflict) || !strings.Contains(err.Error(), "pending")):
		t.Fatalf("DetachNIC: %v", err)
	case err != nil:
		t.Logf("NIC hot-unplug on an OS-less guest is reported as pending, not as done: %v", err)
	}
	if x := inactive(); strings.Count(x, "device='disk'") != 3 || strings.Count(x, "<interface ") != 1 {
		t.Fatalf("hot-removed devices are still in the persistent definition:\n%s", x)
	}
}
