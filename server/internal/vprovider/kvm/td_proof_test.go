package kvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func tdName(tag string) string { return fmt.Sprintf("unihv-td-%s-%d", tag, time.Now().UnixNano()) }

// TestTD_HardwareReadback defines a VM carrying EVERY hardware option through
// libvirt's own XML parser (test driver) and reads each option back from the
// definition libvirt stored — including the ones a host without the matching
// hardware cannot start (huge pages, NUMA placement, macvtap, VLAN trunks, PCI /
// USB / mediated / SR-IOV passthrough).
func TestTD_HardwareReadback(t *testing.T) {
	p, live := tdLive(t)
	ctx := context.Background()
	spec := vp.VMSpec{
		Name: tdName("hw"), VCPUs: 2, MemoryMB: 1024, Firmware: vp.FirmwareBIOS,
		CPU: &vp.CPUSpec{Model: "host-model"},
		Disks: []vp.DiskSpec{
			{CapacityGB: 1, Bus: "virtio", Cache: "none", IOMode: "native", BootOrder: 2},
			{CapacityGB: 1, Bus: "scsi", Cache: "unsafe", IOMode: "io_uring", Discard: true},
			{CapacityGB: 1, Bus: "sata"},
			{CapacityGB: 1, Bus: "usb"},
			{SourcePath: "/dev/mapper/vg0-lv_data", Bus: "virtio"},
			{SourcePath: "rbd://mon1:6789,mon2/rbdpool/vm-disk-1", Bus: "virtio"},
			{SourcePath: "iscsi://10.0.0.5:3260/iqn.2024-01.example:storage.t1/1", Bus: "scsi"},
		},
		NICs: []vp.NICSpec{
			{NetworkID: "default", Model: "e1000e", BootOrder: 1},
			{NetworkID: "br-trunk", SourceType: "bridge", Model: "virtio", VLAN: 10, TrunkVLANs: []int{20, 30}},
			{NetworkID: "br-access", SourceType: "bridge", Model: "rtl8139", VLAN: 42},
			{NetworkID: "eth0", SourceType: "direct", DirectMode: "vepa"},
			{SourceType: "hostdev", HostDevice: "0000:03:10.2", VLAN: 7},
			{NetworkID: "default", Bandwidth: &vp.NICBandwidth{InboundAverageKBps: 100, OutboundAverageKBps: 200, OutboundPeakKBps: 400, OutboundBurstKB: 64}, FilterRef: "clean-traffic"},
		},
		Hardware: &vp.HardwareSpec{
			MemoryBalloonMB: 512, MemoryMaxMB: 4096, MemorySlots: 8,
			HugePages: true, HugePageSizeKB: 2048,
			MaxVCPUs:    4,
			CPUPinning:  []vp.VCPUPin{{VCPU: 0, CPUSet: "0-1"}, {VCPU: 1, CPUSet: "2,3"}},
			NUMA:        []vp.NUMACell{{CPUs: "0-1", MemoryMB: 512}, {CPUs: "2-3", MemoryMB: 512}},
			NUMANodeset: "0", NUMAMode: "preferred",
			VideoModel: "qxl", Graphics: "spice", SoundModel: "ac97", RNG: true,
			WatchdogModel: "ib700", WatchdogAction: "pause", USBRedirChannels: 2,
			BootMenu: true, Autostart: true,
			HostDevices: []vp.HostDeviceSpec{
				{Type: "pci", Address: "0000:01:00.0"},
				{Type: "usb", VendorID: "0x1D6B", ProductID: "2"},
				{Type: "mdev", MdevUUID: "4b20d080-1b54-4048-85b3-a6a62d165c01"},
			},
		},
		Labels: map[string]string{"app": "erp", "weird": `x'"<>&y`},
	}
	task, err := p.CreateVM(ctx, spec)
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	id := task.EntityID
	defer p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true})
	d := getVM(t, p, id)

	type dk struct{ bus, cache, io, src, prefix string }
	wantDisks := []dk{
		{"virtio", "none", "native", "file", "vd"}, {"scsi", "unsafe", "io_uring", "file", "sd"}, {"sata", "", "", "file", "sd"},
		{"usb", "", "", "file", "sd"}, {"virtio", "", "", "block", "vd"}, {"virtio", "", "", "network", "vd"}, {"scsi", "", "", "network", "sd"},
	}
	if len(d.Disks) != len(wantDisks) {
		t.Fatalf("got %d disks, want %d: %+v", len(d.Disks), len(wantDisks), d.Disks)
	}
	// libvirt orders disks by bus, so match them as a set.
	seen := map[string]bool{"sda": true, "sdb": true, "sdc": true}
	left := append([]vp.Disk(nil), d.Disks...)
	for _, w := range wantDisks {
		found := -1
		for i, g := range left {
			if g.Bus == w.bus && g.Cache == w.cache && g.IOMode == w.io && g.SourceType == w.src && strings.HasPrefix(g.Label, w.prefix) {
				found = i
				break
			}
		}
		if found < 0 {
			t.Errorf("no disk read back as %+v among %+v", w, left)
			continue
		}
		left = append(left[:found], left[found+1:]...)
	}
	byPath := map[string]vp.Disk{}
	for _, g := range d.Disks {
		if seen[g.Label] {
			t.Errorf("disk target %s is used twice (or collides with a CD-ROM slot)", g.Label)
		}
		seen[g.Label] = true
		byPath[g.Path] = g
	}
	if byPath["/dev/mapper/vg0-lv_data"].SourceType != "block" || byPath["rbd://mon1:6789,mon2/rbdpool/vm-disk-1"].SourceType != "network" ||
		byPath["iscsi://10.0.0.5:3260/iqn.2024-01.example:storage.t1/1"].Bus != "scsi" {
		t.Errorf("block / network disk sources: %+v", d.Disks)
	}
	bootDisk := 0
	for _, g := range d.Disks {
		if g.BootOrder == 2 && g.Cache == "none" {
			bootDisk++
		}
	}
	if bootDisk != 1 {
		t.Errorf("per-disk boot order not read back: %+v", d.Disks)
	}
	if len(d.NICs) != 6 {
		t.Fatalf("got %d NICs: %+v", len(d.NICs), d.NICs)
	}
	n := d.NICs
	if n[0].Model != "e1000e" || n[0].BootOrder != 1 || n[0].SourceType != "network" {
		t.Errorf("NIC0: %+v", n[0])
	}
	if n[1].SourceType != "bridge" || n[1].NetworkID != "br-trunk" || n[1].VLAN != 10 || len(n[1].TrunkVLANs) != 2 || n[1].TrunkVLANs[0] != 20 || n[1].TrunkVLANs[1] != 30 {
		t.Errorf("trunk NIC: %+v", n[1])
	}
	if n[2].VLAN != 42 || len(n[2].TrunkVLANs) != 0 || n[2].Model != "rtl8139" {
		t.Errorf("access VLAN NIC: %+v", n[2])
	}
	if n[3].SourceType != "direct" || n[3].NetworkID != "eth0" {
		t.Errorf("macvtap NIC: %+v", n[3])
	}
	if n[4].SourceType != "hostdev" || n[4].VLAN != 7 {
		t.Errorf("SR-IOV NIC: %+v", n[4])
	}
	if b := n[5].Bandwidth; b == nil || b.InboundAverageKBps != 100 || b.OutboundAverageKBps != 200 || b.OutboundPeakKBps != 400 || b.OutboundBurstKB != 64 || n[5].FilterRef != "clean-traffic" {
		t.Errorf("shaped/filtered NIC: %+v %+v", n[5], n[5].Bandwidth)
	}
	hw := d.Hardware
	if hw == nil {
		t.Fatal("no hardware read back")
	}
	if hw.MachineType != "q35" || hw.MemoryBalloonMB != 512 || hw.MemoryMaxMB != 4096 || hw.MemorySlots != 8 || !hw.HugePages || hw.HugePageSizeKB != 2048 ||
		hw.MaxVCPUs != 4 || hw.NUMANodeset != "0" || hw.NUMAMode != "preferred" || hw.VideoModel != "qxl" || hw.Graphics != "spice" ||
		hw.SoundModel != "ac97" || !hw.RNG || hw.WatchdogModel != "ib700" || hw.WatchdogAction != "pause" || hw.USBRedirChannels != 2 || !hw.BootMenu || !hw.Autostart {
		t.Errorf("hardware read back: %+v", hw)
	}
	if len(hw.CPUPinning) != 2 || hw.CPUPinning[1].CPUSet != "2-3" && hw.CPUPinning[1].CPUSet != "2,3" {
		t.Errorf("CPU pinning: %+v", hw.CPUPinning)
	}
	if len(hw.NUMA) != 2 || hw.NUMA[0].CPUs != "0-1" || hw.NUMA[1].MemoryMB != 512 {
		t.Errorf("NUMA cells: %+v", hw.NUMA)
	}
	if len(hw.HostDevices) != 3 || hw.HostDevices[0].Address != "0000:01:00.0" || hw.HostDevices[1].VendorID != "0x1d6b" ||
		hw.HostDevices[1].ProductID != "0x0002" || hw.HostDevices[2].MdevUUID != "4b20d080-1b54-4048-85b3-a6a62d165c01" {
		t.Errorf("host devices: %+v", hw.HostDevices)
	}
	if d.VCPUs != 2 || d.MemoryMB != 1024 || d.Labels["app"] != "erp" || d.Labels["weird"] != `x'"<>&y` || d.Labels["unihv.cpu.model"] != "host-model" {
		t.Errorf("basics: %d vCPU %d MB labels %v", d.VCPUs, d.MemoryMB, d.Labels)
	}
	raw := rawXML(t, live, id, libvirt.DomainXMLInactive)
	xmlHas(t, "definition", raw,
		"<hugepages>", "<page size='2048' unit='KiB'", "<memory mode='preferred' nodeset='0'/>", "<vcpupin vcpu='1' cpuset='2-3'/>",
		"<source dev='eth0' mode='vepa'/>", "<virtualport type='openvswitch'", "<vlan trunk='yes'>", "nativeMode='untagged'",
		"<filterref filter='clean-traffic'/>", "<source protocol='rbd' name='rbdpool/vm-disk-1'", "<host name='mon1' port='6789'/>",
		"<source dev='/dev/mapper/vg0-lv_data'", "<redirdev bus='usb' type='spicevmc'", "<rng model='virtio'>")

	// Mandatory security / usability defaults.
	secure := rawXML(t, live, id, libvirt.DomainXMLInactive|libvirt.DomainXMLSecure)
	var gx graphicsXML
	if err := xmlUnmarshal(secure, &gx); err != nil || len(gx.Devices.Graphics) != 1 || len(gx.Devices.Graphics[0].Passwd) != 8 {
		t.Errorf("the graphical console must carry a random password: %+v (%v)", gx.Devices.Graphics, err)
	}

	// Two VMs never get the same console password.
	task2, err := p.CreateVM(ctx, vp.VMSpec{Name: tdName("hw2"), VCPUs: 1, MemoryMB: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer p.DeleteVM(ctx, task2.EntityID, vp.DeleteOptions{Force: true})
	var gx2 graphicsXML
	_ = xmlUnmarshal(rawXML(t, live, task2.EntityID, libvirt.DomainXMLInactive|libvirt.DomainXMLSecure), &gx2)
	if len(gx2.Devices.Graphics) != 1 || gx2.Devices.Graphics[0].Passwd == gx.Devices.Graphics[0].Passwd || gx2.Devices.Graphics[0].Type != "vnc" {
		t.Errorf("default graphics of a second VM: %+v", gx2.Devices.Graphics)
	}
	if hw2 := getVM(t, p, task2.EntityID).Hardware; hw2.VideoModel != "vga" || hw2.Graphics != "vnc" || hw2.MachineType != "q35" || hw2.Autostart {
		t.Errorf("defaults: %+v", hw2)
	}
}

// TestTD_ReconfigureDefinition proves the definition edits (firmware, CPU, boot
// order, labels) against libvirt's XML parser, and their refusal on a running VM.
func TestTD_ReconfigureDefinition(t *testing.T) {
	p, live := tdLive(t)
	ctx := context.Background()
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: tdName("reconf"), VCPUs: 2, MemoryMB: 256, Firmware: vp.FirmwareBIOS,
		Disks:    []vp.DiskSpec{{CapacityGB: 1, BootOrder: 1}},
		NICs:     []vp.NICSpec{{NetworkID: "default", BootOrder: 2}},
		Hardware: &vp.HardwareSpec{RNG: true, SoundModel: "ich9"}})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	id := task.EntityID
	defer p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true})
	uefi := vp.FirmwareUEFI
	yes := true
	if _, err := p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{
		Firmware: &uefi, CPU: &vp.CPUSpec{Sockets: 2, CoresPerSocket: 2, ThreadsPerCore: 1, Model: "host-model"},
		BootOrder: []string{"cdrom", "hd", "network"}, BootMenu: &yes, Autostart: &yes,
		Labels: map[string]string{"k": "v"},
	}); err != nil {
		t.Fatalf("ReconfigureVM: %v", err)
	}
	d := getVM(t, p, id)
	if d.Firmware != vp.FirmwareUEFI || d.VCPUs != 4 || d.Labels["unihv.cpu.sockets"] != "2" || d.Labels["k"] != "v" {
		t.Errorf("after reconfigure: firmware %q, %d vCPUs, labels %v", d.Firmware, d.VCPUs, d.Labels)
	}
	hw := d.Hardware
	if strings.Join(hw.BootOrder, ",") != "cdrom,hd,network" || !hw.BootMenu || !hw.Autostart || !hw.RNG || hw.SoundModel != "ich9" {
		t.Errorf("hardware after reconfigure: %+v", hw)
	}
	// The per-device orders were replaced by the class order (they are exclusive).
	if d.Disks[0].BootOrder != 0 || d.NICs[0].BootOrder != 0 {
		t.Errorf("per-device boot orders must be dropped when a class order is set: %+v %+v", d.Disks[0], d.NICs[0])
	}
	if len(d.Disks) != 1 || len(d.NICs) != 1 {
		t.Errorf("the re-definition lost devices: %+v %+v", d.Disks, d.NICs)
	}
	xmlHas(t, "definition", rawXML(t, live, id, libvirt.DomainXMLInactive), "firmware='efi'", "<topology sockets='2'", "<boot dev='cdrom'/>", "<bootmenu enable='yes'/>")

	if _, err := p.PowerOp(ctx, id, vp.PowerStart); err != nil {
		t.Fatal(err)
	}
	bios := vp.FirmwareBIOS
	if _, err := p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{Firmware: &bios}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("firmware change on a running VM must be ErrConflict, got %v", err)
	}
	// The test driver implements no live attach (disk / NIC hot-plug is proven on the
	// real qemu driver, TestReal_Reconfigure).
	// A hot-add the driver cannot do is an ERROR that leaves no orphan volume.
	vols, _ := p.ListVolumes(ctx, "default")
	_, err = p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{AddDisks: []vp.DiskSpec{{CapacityGB: 1}}})
	if err == nil {
		if d := getVM(t, p, id); len(d.Disks) != 2 {
			t.Fatalf("AddDisks reported success but the VM has %d disk(s)", len(d.Disks))
		}
	} else {
		if !errors.Is(err, vp.ErrUnsupported) {
			t.Errorf("a hot-add the driver does not implement must be ErrUnsupported, got %v", err)
		}
		if after, _ := p.ListVolumes(ctx, "default"); len(after) != len(vols) {
			t.Errorf("the refused hot-add leaked a volume (%d -> %d)", len(vols), len(after))
		}
	}
}

// TestTD_StoragePoolTypes defines, starts, lists and removes a pool of every
// supported type through StoragePoolDefineXML, then uses a non-file pool for a
// volume and a VM disk (addressed as pool + volume, with no host path).
func TestTD_StoragePoolTypes(t *testing.T) {
	p, live := tdLive(t)
	ctx := context.Background()
	specs := []vp.StoragePoolSpec{
		{Name: tdName("dir"), Type: "dir", TargetPath: "/srv/unihv-td-dir", Autostart: true},
		{Name: tdName("nfs"), Type: "netfs", SourceHosts: []string{"nas.example.com"}, SourcePath: "/export/vms", TargetPath: "/mnt/unihv-td-nfs"},
		{Name: tdName("iscsi"), Type: "iscsi", SourceHosts: []string{"10.0.0.9:3260"}, SourceName: "iqn.2024-01.com.example:storage.target1", AuthUsername: "chapuser", AuthSecretUUID: "2d7891af-20be-4e5e-af83-190e8a922360"},
		{Name: tdName("lvm"), Type: "logical", SourceName: "vg_unihv_td", SourceDevices: []string{"/dev/sdx1"}},
		{Name: tdName("rbd"), Type: "rbd", SourceHosts: []string{"mon1:6789", "mon2"}, SourceName: "rbdpool", AuthUsername: "admin", AuthSecretUUID: "2d7891af-20be-4e5e-af83-190e8a922361"},
		{Name: tdName("zfs"), Type: "zfs", SourceName: "tank/vms"},
	}
	wantType := []string{"dir", "netfs", "iscsi", "logical", "rbd", "zfs"}
	for i, s := range specs {
		if _, err := p.CreateStoragePool(ctx, s); err != nil {
			t.Fatalf("CreateStoragePool %s: %v", s.Type, err)
		}
		pool, ok := findPool(t, p, s.Name)
		if !ok || pool.Type != wantType[i] || !pool.Accessible || pool.Autostart != s.Autostart {
			t.Fatalf("%s pool read back: %+v (found %v)", s.Type, pool, ok)
		}
		h, err := live.poolHandleStrict(s.Name)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := live.l.StoragePoolGetXMLDesc(h, 0)
		for _, want := range append(append([]string{}, s.SourceHosts...), s.SourceName, s.SourcePath, s.AuthUsername) {
			host := want
			if j := strings.LastIndex(want, ":"); j > 0 && !strings.Contains(want, "iqn.") {
				host = want[:j]
			}
			if host != "" && !strings.Contains(raw, host) {
				t.Errorf("%s pool XML lacks %q:\n%s", s.Type, host, raw)
			}
		}
	}
	// A volume + a VM disk in the LVM pool: raw volume, <disk type='volume'>.
	lvm := specs[3].Name
	if _, err := p.CreateVolume(ctx, vp.VolumeSpec{Name: "lv_data", StorageID: lvm, CapacityGB: 1}); err != nil {
		t.Fatalf("CreateVolume in an LVM pool: %v", err)
	}
	if _, err := p.CreateVolume(ctx, vp.VolumeSpec{Name: "lv_q", StorageID: lvm, CapacityGB: 1, Format: vp.DiskQcow2}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("a qcow2 volume in a block pool must be ErrInvalidSpec, got %v", err)
	}
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: tdName("lvmvm"), VCPUs: 1, MemoryMB: 64, Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: lvm}}})
	if err != nil {
		t.Fatalf("CreateVM with a disk in an LVM pool: %v", err)
	}
	d := getVM(t, p, task.EntityID)
	if len(d.Disks) != 1 || d.Disks[0].SourceType != "volume" || d.Disks[0].StorageID != lvm || d.Disks[0].Format != vp.DiskRaw || d.Disks[0].CapacityGB < 0.99 {
		t.Fatalf("disk in a block pool: %+v", d.Disks)
	}
	xmlHas(t, "volume disk", rawXML(t, live, task.EntityID, libvirt.DomainXMLInactive), "<disk type='volume'", "pool='"+lvm+"'")
	vols, err := p.ListVolumes(ctx, lvm)
	if err != nil || len(vols) != 2 {
		t.Fatalf("ListVolumes(LVM): %d, %v", len(vols), err)
	}
	if _, err := p.DeleteStoragePool(ctx, lvm, false); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("deleting a pool holding a VM disk must be ErrConflict, got %v", err)
	}
	if _, err := p.DeleteVM(ctx, task.EntityID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	if vols, _ := p.ListVolumes(ctx, lvm); len(vols) != 1 {
		t.Fatalf("DeleteVM(DeleteDisks) must remove the VM's volume from the block pool, %d left", len(vols))
	}
	for _, s := range specs {
		if _, err := p.SetStoragePoolActive(ctx, s.Name, false); err != nil {
			t.Fatalf("stop %s pool: %v", s.Type, err)
		}
		if pool, _ := findPool(t, p, s.Name); pool.Accessible {
			t.Errorf("%s pool still active after stop", s.Type)
		}
		if _, err := p.DeleteStoragePool(ctx, s.Name, false); err != nil {
			t.Fatalf("DeleteStoragePool %s: %v", s.Type, err)
		}
		if _, ok := findPool(t, p, s.Name); ok {
			t.Errorf("%s pool still listed after delete", s.Type)
		}
	}
}

// TestTD_NetworkOptions: DHCP range / reservations / DNS domain / Open vSwitch
// VLANs are rendered as libvirt accepts them and read back.
func TestTD_NetworkOptions(t *testing.T) {
	p, live := tdLive(t)
	ctx := context.Background()
	name := tdName("nat")
	if _, err := p.CreateNetworkWithOptions(ctx, vp.NetworkSpec{Name: name, Type: "nat", CIDR: "172.31.250.0/24"},
		vp.NetworkOptions{DHCPStart: "172.31.250.50", DHCPEnd: "172.31.250.60", Domain: "td.lan",
			Hosts: []vp.DHCPHost{{MAC: "52:54:00:00:00:01", IP: "172.31.250.5", Name: "a"}}}); err != nil {
		t.Fatalf("CreateNetworkWithOptions: %v", err)
	}
	n, ok := findNet(t, p, name)
	if !ok || n.Type != "nat" || n.CIDR != "172.31.250.0/24" || n.DHCPStart != "172.31.250.50" || n.DHCPEnd != "172.31.250.60" || !n.Active {
		t.Fatalf("network read back: %+v", n)
	}
	res, err := p.ListDHCPReservations(ctx, n.ID)
	if err != nil || len(res) != 1 || res[0].IP != "172.31.250.5" {
		t.Fatalf("reservations: %+v, %v", res, err)
	}
	// The default DHCP range covers the usable subnet, whatever its size.
	small := tdName("small")
	if _, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: small, Type: "isolated", CIDR: "172.31.251.16/28"}); err != nil {
		t.Fatalf("/28 network: %v", err)
	}
	if s, _ := findNet(t, p, small); s.DHCPStart != "172.31.251.18" || s.DHCPEnd != "172.31.251.30" || s.CIDR != "172.31.251.16/28" {
		t.Errorf("/28 network DHCP range: %+v", s)
	}
	// No DHCP at all.
	nodhcp := tdName("nodhcp")
	if _, err := p.CreateNetworkWithOptions(ctx, vp.NetworkSpec{Name: nodhcp, Type: "isolated", CIDR: "172.31.252.0/24"}, vp.NetworkOptions{DisableDHCP: true}); err != nil {
		t.Fatal(err)
	}
	if s, _ := findNet(t, p, nodhcp); s.DHCPStart != "" || s.CIDR != "172.31.252.0/24" {
		t.Errorf("network without DHCP: %+v", s)
	}
	// Open vSwitch bridge with an access VLAN, and one with a trunk.
	ovs := tdName("ovs")
	if _, err := p.CreateNetworkWithOptions(ctx, vp.NetworkSpec{Name: ovs, Type: "bridge", Bridge: "ovsbr0", VLAN: 120}, vp.NetworkOptions{OpenVSwitch: true}); err != nil {
		t.Fatalf("OVS VLAN network: %v", err)
	}
	if s, _ := findNet(t, p, ovs); s.Type != "bridge" || s.Bridge != "ovsbr0" || s.VLAN != 120 || len(s.TrunkVLANs) != 0 {
		t.Errorf("OVS access network: %+v", s)
	}
	trunk := tdName("trunk")
	if _, err := p.CreateNetworkWithOptions(ctx, vp.NetworkSpec{Name: trunk, Type: "vlan", Bridge: "ovsbr0", VLAN: 1}, vp.NetworkOptions{TrunkVLANs: []int{100, 200}}); err != nil {
		t.Fatalf("OVS trunk network: %v", err)
	}
	if s, _ := findNet(t, p, trunk); s.VLAN != 1 || len(s.TrunkVLANs) != 2 || s.TrunkVLANs[1] != 200 {
		t.Errorf("OVS trunk network: %+v", s)
	}
	h, _ := live.networkHandle(trunk)
	raw, _ := live.l.NetworkGetXMLDesc(h, 0)
	xmlHas(t, "trunk network", raw, "<virtualport type='openvswitch'", "<vlan trunk='yes'>", "<tag id='100'/>")
	if _, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: name, Type: "nat"}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("duplicate network name must be ErrConflict, got %v", err)
	}
	for _, nm := range []string{name, small, nodhcp, ovs, trunk} {
		if _, err := p.DeleteNetwork(ctx, nm); err != nil {
			t.Errorf("DeleteNetwork %s: %v", nm, err)
		}
	}
}

// TestTD_NativeEvents: the event stream delivers libvirt's own lifecycle events
// (not a polling diff): created, each state change, deleted.
func TestTD_NativeEvents(t *testing.T) {
	p, _ := tdLive(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Make sure nothing below can come from the polling / resync paths.
	op, or := eventPollInterval, eventResync
	eventPollInterval, eventResync = time.Hour, time.Hour
	defer func() { eventPollInterval, eventResync = op, or }()

	ch, err := p.StreamEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	type rec struct {
		kind         vp.EventKind
		id, state    string
		source, name string
	}
	events := make(chan rec, 256)
	go func() {
		for ev := range ch {
			var data map[string]any
			_ = json.Unmarshal(ev.Data, &data)
			src, _ := data["source"].(string)
			st, _ := data["state"].(string)
			events <- rec{ev.Kind, ev.EntityID, st, src, ev.Message}
		}
		close(events)
	}()
	// Initial snapshot: one vm.state per existing domain.
	first := <-events
	if first.kind != vp.EventVMStateChanged || first.source != "snapshot" {
		t.Fatalf("the stream must open with the current state of each VM, got %+v", first)
	}
	expect := func(kind vp.EventKind, id, state string) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case ev, ok := <-events:
				if !ok {
					t.Fatalf("stream closed while waiting for %s %s", kind, state)
				}
				if ev.source == "snapshot" {
					continue
				}
				if ev.kind == kind && ev.id == id && (state == "" || ev.state == state) {
					if ev.source != "libvirt" {
						t.Errorf("%s came from %q, not from a native libvirt event", kind, ev.source)
					}
					return
				}
				if ev.id == id {
					t.Logf("(other event for the VM: %+v)", ev)
				}
			case <-deadline:
				t.Fatalf("no %s event (state %q) within 10 s", kind, state)
			}
		}
	}
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: tdName("events"), VCPUs: 1, MemoryMB: 64})
	if err != nil {
		t.Fatal(err)
	}
	id := task.EntityID
	expect(vp.EventVMCreated, id, "")
	for _, step := range []struct {
		op    vp.PowerOp
		state string
	}{{vp.PowerStart, "running"}, {vp.PowerSuspend, "paused"}, {vp.PowerResume, "running"}, {vp.PowerStop, "stopped"}} {
		if _, err := p.PowerOp(ctx, id, step.op); err != nil {
			t.Fatalf("PowerOp %s: %v", step.op, err)
		}
		expect(vp.EventVMStateChanged, id, step.state)
	}
	if _, err := p.DeleteVM(ctx, id, vp.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(vp.EventVMDeleted, id, "")
	cancel()
	select {
	case _, ok := <-events:
		for ok {
			_, ok = <-events
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the event stream did not close when its context ended")
	}
}

// TestTD_SnapshotTruth: quiesce and memory requests that cannot be honoured are
// refused; best effort reports what really happened.
func TestTD_SnapshotTruth(t *testing.T) {
	p, _ := tdLive(t)
	ctx := context.Background()
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: tdName("snap"), VCPUs: 1, MemoryMB: 64, Disks: []vp.DiskSpec{{CapacityGB: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	id := task.EntityID
	defer p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true})
	if _, err := p.Snapshot(ctx, id, vp.SnapshotOptions{Name: "q", Quiesce: true}); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("quiesce on a stopped VM must be ErrConflict, got %v", err)
	}
	if _, err := p.SnapshotEx(ctx, id, vp.SnapshotRequest{Name: "m", Memory: true}); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("memory snapshot of a stopped VM must be ErrConflict, got %v", err)
	}
	if s, _ := p.ListSnapshots(ctx, id); len(s) != 0 {
		t.Fatalf("refused snapshots left %d snapshot(s)", len(s))
	}
	res, err := p.SnapshotEx(ctx, id, vp.SnapshotRequest{Name: "best", Quiesce: true, QuiesceBestEffort: true})
	if err != nil {
		t.Fatalf("best-effort snapshot: %v", err)
	}
	if res.Quiesced || res.Note == "" || res.Snapshot.Name != "best" || res.Snapshot.HasMemory || !res.Snapshot.IsCurrent {
		t.Fatalf("best-effort result: %+v", res)
	}
	if _, err := p.SnapshotEx(ctx, id, vp.SnapshotRequest{Name: "x", Memory: true, DiskOnly: true}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("memory + disk-only must be ErrInvalidSpec, got %v", err)
	}
	if s, _ := p.ListSnapshots(ctx, id); len(s) != 1 || !s[0].IsCurrent {
		t.Fatalf("snapshots: %+v", s)
	}
}

// TestTD_HostAndRefusals: host details come from libvirt, a driver that publishes
// no hardware capabilities says so, and operations that cannot run are refused
// without leaving anything behind.
func TestTD_HostAndRefusals(t *testing.T) {
	p, live := tdLive(t)
	ctx := context.Background()
	hd, err := p.HostDetails(ctx, "")
	if err != nil {
		t.Fatalf("HostDetails: %v", err)
	}
	_, memKiB, cpus, _, _, _, _, _, err := live.l.NodeGetInfo()
	if err != nil {
		t.Fatal(err)
	}
	if hd.CPUs != int(cpus) || hd.MemoryMB != int64(memKiB)/1024 || hd.Virtualization != "test" || len(hd.Notes) != 0 || hd.StoragePools < 1 || hd.Networks < 1 {
		t.Errorf("host details %+v do not match libvirt (cpus %d, mem %d KiB)", hd, cpus, memKiB)
	}
	if hs, _ := p.HealthCheck(ctx); !hs.Healthy || hs.Message != "" {
		t.Errorf("HealthCheck on the test driver: %+v", hs)
	}
	if _, err := p.HardwareCapabilities(ctx, "", ""); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("a driver with no domain capabilities must be ErrUnsupported, got %v", err)
	}
	devs, err := p.ListHostDevices(ctx, "", "")
	if err != nil {
		t.Fatalf("ListHostDevices: %v", err)
	}
	want := 0
	for _, c := range []string{"pci", "usb_device", "mdev"} {
		if names, lerr := live.l.NodeListDevices(libvirt.OptString{c}, 4096, 0); lerr == nil {
			want += len(names)
		}
	}
	if len(devs) != want {
		t.Errorf("ListHostDevices returned %d devices, libvirt lists %d", len(devs), want)
	}

	task, err := p.CreateVM(ctx, vp.VMSpec{Name: tdName("refuse"), VCPUs: 1, MemoryMB: 64, Disks: []vp.DiskSpec{{CapacityGB: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	id := task.EntityID
	defer p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true})
	if _, err := p.SerialConsole(ctx, id); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("SerialConsole on a stopped VM must be ErrConflict, got %v", err)
	}
	if _, err := p.BackupVM(ctx, id, vp.BackupRequest{Checkpoint: "c1"}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("BackupVM on a stopped VM must be ErrConflict, got %v", err)
	}
	const missing = "00000000-0000-0000-0000-00000000dead"
	if _, _, err := p.ExportDisk(ctx, missing, "vda", vp.DiskRaw); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ExportDisk(missing VM) must be ErrNotFound, got %v", err)
	}
	if _, err := p.SnapshotEx(ctx, missing, vp.SnapshotRequest{Name: "s"}); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("SnapshotEx(missing VM) must be ErrNotFound, got %v", err)
	}
	if _, err := p.ConsolidateDisks(ctx, missing); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ConsolidateDisks(missing VM) must be ErrNotFound, got %v", err)
	}
	if _, err := p.ListHostDevices(ctx, "another-host", ""); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ListHostDevices(unknown host) must be ErrNotFound, got %v", err)
	}
	// Cloning what cannot be copied faithfully is refused.
	task2, err := p.CreateVM(ctx, vp.VMSpec{Name: tdName("blk"), VCPUs: 1, MemoryMB: 64, Disks: []vp.DiskSpec{{SourcePath: "/dev/mapper/vg0-lv"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.DeleteVM(ctx, task2.EntityID, vp.DeleteOptions{Force: true})
	if _, err := p.Clone(ctx, task2.EntityID, vp.CloneSpec{Name: tdName("blk-clone")}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("cloning a VM on a raw block device must be ErrUnsupported, got %v", err)
	}
	// Deleting a VM "with its disks" must not fail on (nor touch) a device that is
	// not a storage volume.
	if _, err := p.DeleteVM(ctx, task2.EntityID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Errorf("DeleteVM(DeleteDisks) of a VM on a raw block device: %v", err)
	}

	// A seed ISO needs the volume-upload stream, which the test driver lacks: the
	// create must fail and roll everything back.
	vols := func() int {
		n := 0
		pools, _ := p.ListStorage(ctx)
		for _, pl := range pools {
			v, _ := p.ListVolumes(ctx, pl.ID)
			n += len(v)
		}
		return n
	}
	before := vols()
	name := tdName("ci")
	if _, err := p.CreateVM(ctx, vp.VMSpec{Name: name, VCPUs: 1, MemoryMB: 64, Disks: []vp.DiskSpec{{CapacityGB: 1}},
		CloudInit: &vp.CloudInitSpec{Hostname: "h"}}); err == nil {
		t.Error("CreateVM with cloud-init must fail on a driver that cannot receive the seed ISO")
	}
	if after := vols(); after != before {
		t.Errorf("the failed create leaked volumes (%d -> %d)", before, after)
	}
	vms, _ := p.ListVMs(ctx, vp.ListOptions{})
	for _, v := range vms {
		if v.Name == name {
			t.Error("the failed create left the VM defined")
		}
	}
}
