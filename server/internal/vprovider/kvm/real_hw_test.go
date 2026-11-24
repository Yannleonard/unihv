package kvm

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// TestReal_VirtTypeDetection: the <domain type> is detected from the host
// capabilities (kvm when offered, else qemu with a note surfaced in the health /
// host info), and a VM defined with it really STARTS.
func TestReal_VirtTypeDetection(t *testing.T) {
	pr := realProof(t, "virt")
	caps, err := pr.live.l.ConnectGetCapabilities()
	if err != nil {
		t.Fatal(err)
	}
	offered := virtTypesFromCaps(caps)
	hasKVM := false
	for _, o := range offered {
		hasKVM = hasKVM || o == "kvm"
	}
	want := "qemu"
	if hasKVM {
		want = "kvm"
	}
	if pr.live.virtType != want {
		t.Fatalf("host offers %v: detected virt type %q, want %q", offered, pr.live.virtType, want)
	}
	hs, err := pr.p.HealthCheck(pr.ctx)
	if err != nil || !hs.Healthy {
		t.Fatalf("HealthCheck: %+v, %v", hs, err)
	}
	hosts, err := pr.p.ListHosts(pr.ctx)
	if err != nil || len(hosts) != 1 {
		t.Fatalf("ListHosts: %v, %v", hosts, err)
	}
	if !hasKVM {
		if !strings.Contains(hs.Message, "software emulation") {
			t.Errorf("no KVM on this host, but HealthCheck does not say so: %q", hs.Message)
		}
		if !strings.Contains(hosts[0].Version, "TCG") {
			t.Errorf("no KVM on this host, but the host version does not say so: %q", hosts[0].Version)
		}
	} else if hs.Message != "" {
		t.Errorf("KVM host must carry no caveat, got %q", hs.Message)
	}
	t.Logf("host offers %v -> virt type %q; health note: %q", offered, pr.live.virtType, hs.Message)

	id := pr.emptyVM("vm", true, nil)
	defer pr.deleteVM(id)
	xmlHas(t, "domain XML", rawXML(t, pr.live, id, 0), "<domain type='"+want+"'")
	if st := getVM(t, pr.p, id).State; st != vp.StateRunning {
		t.Fatalf("VM did not start: %s", st)
	}

	// An explicit override is honoured (and reported when the host cannot do it).
	forced, err := NewLiveWithConfig("kvm-forced", LiveConfig{Endpoint: pr.live.endpoint, VirtType: "qemu"})
	if err != nil {
		t.Fatal(err)
	}
	defer forced.Close()
	if vt := forced.backend.(*liveBackend).virtType; vt != "qemu" {
		t.Fatalf("forced virt type: got %q", vt)
	}
	if _, err := NewLiveWithConfig("x", LiveConfig{Endpoint: pr.live.endpoint, VirtType: "vmware"}); err == nil {
		t.Fatal("an unknown virt type must be refused")
	}
}

// TestReal_HardwareOptions defines AND STARTS a VM using the hardware options an
// admin expects (disk buses + cache/io, NIC models + bandwidth + bridge source,
// memory hot-add + balloon + NUMA, vCPU hot-add + pinning, video / sound / RNG /
// watchdog, boot menu, autostart) and reads each one back from libvirt.
func TestReal_HardwareOptions(t *testing.T) {
	pr := realProof(t, "hw")
	id := pr.emptyVM("vm", false, func(s *vp.VMSpec) {
		s.VCPUs, s.MemoryMB = 1, 256
		s.Disks = []vp.DiskSpec{
			{CapacityGB: 0.0625, Format: vp.DiskQcow2, Bus: "virtio", Cache: "none", IOMode: "native", BootOrder: 1},
			{CapacityGB: 0.0625, Format: vp.DiskQcow2, Bus: "scsi", Cache: "writeback", Discard: true},
			{CapacityGB: 0.0625, Format: vp.DiskRaw, Bus: "sata", Cache: "writethrough", IOMode: "threads"},
		}
		s.NICs = []vp.NICSpec{
			{NetworkID: "default", Model: "e1000e", Bandwidth: &vp.NICBandwidth{InboundAverageKBps: 1000, InboundPeakKBps: 2000, InboundBurstKB: 512, OutboundAverageKBps: 500}},
			{NetworkID: "default", Model: "rtl8139", MAC: "52:54:00:aa:bb:01"},
			{NetworkID: "virbr0", SourceType: "bridge", Model: "virtio", BootOrder: 2},
		}
		s.Hardware = &vp.HardwareSpec{
			MemoryBalloonMB: 192, MemoryMaxMB: 1024, MemorySlots: 4,
			MaxVCPUs:   4,
			CPUPinning: []vp.VCPUPin{{VCPU: 0, CPUSet: "0"}},
			VideoModel: "virtio", SoundModel: "ich9", RNG: true,
			WatchdogModel: "i6300esb", WatchdogAction: "poweroff",
			BootMenu: true, Autostart: true,
		}
		s.Labels = map[string]string{"owner": "proof", "tier": "gold & <silver>"}
	})
	defer pr.deleteVM(id)

	check := func(when string) {
		t.Helper()
		d := getVM(t, pr.p, id)
		if len(d.Disks) != 3 || len(d.NICs) != 3 {
			t.Fatalf("%s: %d disks, %d NICs", when, len(d.Disks), len(d.NICs))
		}
		type dk struct{ bus, cache, io string }
		wantDisks := []dk{{"virtio", "none", "native"}, {"scsi", "writeback", ""}, {"sata", "writethrough", "threads"}}
		for i, w := range wantDisks {
			g := d.Disks[i]
			if g.Bus != w.bus || g.Cache != w.cache || g.IOMode != w.io {
				t.Errorf("%s: disk %d = bus %q cache %q io %q, want %+v", when, i, g.Bus, g.Cache, g.IOMode, w)
			}
			if g.CapacityGB < 0.06 || g.CapacityGB > 0.07 {
				t.Errorf("%s: disk %d capacity %.4f GB, want 0.0625", when, i, g.CapacityGB)
			}
		}
		if d.Disks[0].BootOrder != 1 || !strings.HasPrefix(d.Disks[0].Label, "vd") || !strings.HasPrefix(d.Disks[1].Label, "sd") {
			t.Errorf("%s: disk targets/boot order: %+v", when, d.Disks)
		}
		if d.Disks[2].Format != vp.DiskRaw {
			t.Errorf("%s: third disk format %q, want raw", when, d.Disks[2].Format)
		}
		n0, n1, n2 := d.NICs[0], d.NICs[1], d.NICs[2]
		if n0.Model != "e1000e" || n0.Bandwidth == nil || n0.Bandwidth.InboundAverageKBps != 1000 || n0.Bandwidth.InboundPeakKBps != 2000 ||
			n0.Bandwidth.InboundBurstKB != 512 || n0.Bandwidth.OutboundAverageKBps != 500 {
			t.Errorf("%s: NIC0 = %+v bandwidth %+v", when, n0, n0.Bandwidth)
		}
		if n1.Model != "rtl8139" || n1.MAC != "52:54:00:aa:bb:01" || n1.SourceType != "network" || n1.NetworkID != "default" {
			t.Errorf("%s: NIC1 = %+v", when, n1)
		}
		if n2.SourceType != "bridge" || n2.NetworkID != "virbr0" || n2.Model != "virtio" || n2.BootOrder != 2 {
			t.Errorf("%s: NIC2 = %+v", when, n2)
		}
		hw := d.Hardware
		if hw == nil {
			t.Fatalf("%s: GetVM reports no hardware", when)
		}
		if hw.MachineType != "q35" || hw.MemoryMaxMB != 1024 || hw.MemorySlots != 4 || hw.MaxVCPUs != 4 ||
			hw.VideoModel != "virtio" || hw.SoundModel != "ich9" || !hw.RNG || hw.WatchdogModel != "i6300esb" || hw.WatchdogAction != "poweroff" ||
			!hw.BootMenu || !hw.Autostart || hw.Graphics != "vnc" {
			t.Errorf("%s: hardware read back = %+v", when, hw)
		}
		if len(hw.CPUPinning) != 1 || hw.CPUPinning[0].VCPU != 0 || hw.CPUPinning[0].CPUSet != "0" {
			t.Errorf("%s: CPU pinning = %+v", when, hw.CPUPinning)
		}
		if len(hw.NUMA) != 1 || hw.NUMA[0].MemoryMB != 256 {
			t.Errorf("%s: memory hot-add needs a guest NUMA cell, got %+v", when, hw.NUMA)
		}
		if d.VCPUs != 1 || d.MemoryMB != 256 {
			t.Errorf("%s: %d vCPU / %d MB, want 1 / 256", when, d.VCPUs, d.MemoryMB)
		}
		if d.Labels["owner"] != "proof" || d.Labels["tier"] != "gold & <silver>" {
			t.Errorf("%s: labels = %v", when, d.Labels)
		}
	}
	check("defined")
	if hw := getVM(t, pr.p, id).Hardware; hw.MemoryBalloonMB != 192 {
		t.Errorf("balloon target read back %d MB, want 192", hw.MemoryBalloonMB)
	}
	inactive := rawXML(t, pr.live, id, libvirt.DomainXMLInactive)
	xmlHas(t, "inactive XML", inactive,
		"<maxMemory slots='4'", "<vcpu placement='static' current='1'>4</vcpu>", "<vcpupin vcpu='0' cpuset='0'/>",
		"model='virtio-scsi'", "<bootmenu enable='yes'/>", "<watchdog model='i6300esb' action='poweroff'>",
		"org.qemu.guest_agent.0", "<serial type='pty'>")

	// The same VM must START: the options are accepted by a real qemu process.
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatalf("PowerStart: %v", err)
	}
	check("running")
	// vCPU hot-add up to the maximum, on the running VM.
	three := 3
	if _, err := pr.p.ReconfigureVM(pr.ctx, id, vp.VMReconfigureSpec{VCPUs: &three}); err != nil {
		t.Fatalf("hot-add vCPUs: %v", err)
	}
	l, dom, _ := pr.live.domainHandle(id)
	if n, err := l.DomainGetVcpusFlags(dom, uint32(libvirt.DomainVCPULive)); err != nil || n != 3 {
		t.Fatalf("live vCPU count after hot-add = %d (err %v), want 3", n, err)
	}
	five := 5
	if _, err := pr.p.ReconfigureVM(pr.ctx, id, vp.VMReconfigureSpec{VCPUs: &five}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("raising vCPUs above the maximum on a running VM must be ErrConflict, got %v", err)
	}

	// Negative: options the host does not offer are refused before anything is created.
	bad := []struct {
		name string
		mut  func(*vp.VMSpec)
	}{
		{"unknown bus", func(s *vp.VMSpec) { s.Disks[0].Bus = "floppy" }},
		{"unknown cache", func(s *vp.VMSpec) { s.Disks[0].Cache = "fastest" }},
		{"io native without cache none", func(s *vp.VMSpec) { s.Disks[0].IOMode = "native"; s.Disks[0].Cache = "writeback" }},
		{"unknown NIC model", func(s *vp.VMSpec) { s.NICs = []vp.NICSpec{{NetworkID: "default", Model: "tulip9000"}} }},
		{"VLAN out of range", func(s *vp.VMSpec) { s.NICs = []vp.NICSpec{{NetworkID: "default", VLAN: 5000}} }},
		{"balloon above memory", func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{MemoryBalloonMB: 4096} }},
		{"hot-add max below memory", func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{MemoryMaxMB: 64, MemorySlots: 2} }},
		{"max vCPUs below vCPUs", func(s *vp.VMSpec) { s.VCPUs = 4; s.Hardware = &vp.HardwareSpec{MaxVCPUs: 2} }},
		{"pin missing vCPU", func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{CPUPinning: []vp.VCPUPin{{VCPU: 7, CPUSet: "0"}}} }},
		{"bad cpuset", func(s *vp.VMSpec) {
			s.Hardware = &vp.HardwareSpec{CPUPinning: []vp.VCPUPin{{VCPU: 0, CPUSet: "0;rm -rf"}}}
		}},
		{"unknown video", func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{VideoModel: "voodoo"} }},
		{"duplicate boot order", func(s *vp.VMSpec) {
			s.Disks = append(s.Disks, vp.DiskSpec{CapacityGB: 0.0625, BootOrder: 1})
			s.Disks[0].BootOrder = 1
		}},
		{"class and device boot order", func(s *vp.VMSpec) {
			s.Disks[0].BootOrder = 1
			s.Hardware = &vp.HardwareSpec{BootOrder: []string{"hd"}}
		}},
		{"host-passthrough without KVM", func(s *vp.VMSpec) { s.CPU = &vp.CPUSpec{Model: "host-passthrough"} }},
	}
	vols := func() int {
		v, err := pr.p.ListVolumes(pr.ctx, "default")
		if err != nil {
			t.Fatal(err)
		}
		return len(v)
	}
	before := vols()
	for _, c := range bad {
		if c.name == "host-passthrough without KVM" && pr.live.virtType == "kvm" {
			continue
		}
		spec := vp.VMSpec{Name: pr.name("bad"), VCPUs: 1, MemoryMB: 128, Disks: []vp.DiskSpec{{CapacityGB: 0.0625}}}
		c.mut(&spec)
		if _, err := pr.p.CreateVM(pr.ctx, spec); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("%s: expected ErrInvalidSpec, got %v", c.name, err)
			pr.sweep()
		}
	}
	if after := vols(); after != before {
		t.Errorf("refused creations leaked volumes (%d -> %d)", before, after)
	}
}

// TestReal_HardwareVariants starts VMs on the other machine type / display stack.
func TestReal_HardwareVariants(t *testing.T) {
	pr := realProof(t, "hwv")
	hc, err := pr.p.HardwareCapabilities(pr.ctx, "", "")
	if err != nil {
		t.Fatalf("HardwareCapabilities: %v", err)
	}
	has := func(list []string, v string) bool {
		for _, s := range list {
			if s == v {
				return true
			}
		}
		return false
	}

	// i440fx: no SATA, so the CD-ROM sits on IDE, and an IDE disk is possible.
	id := pr.emptyVM("i440fx", true, func(s *vp.VMSpec) {
		s.Hardware = &vp.HardwareSpec{MachineType: "i440fx", VideoModel: "vga", BootOrder: []string{"cdrom", "hd"}}
		s.Disks = []vp.DiskSpec{{CapacityGB: 0.0625, Bus: "ide"}, {CapacityGB: 0.0625, Bus: "virtio"}}
	})
	d := getVM(t, pr.p, id)
	if d.Hardware.MachineType != "i440fx" || len(d.Hardware.BootOrder) != 2 || d.Hardware.BootOrder[0] != "cdrom" || d.Hardware.BootOrder[1] != "hd" {
		t.Errorf("i440fx VM hardware = %+v", d.Hardware)
	}
	if d.Disks[0].Bus != "ide" || !strings.HasPrefix(d.Disks[0].Label, "hd") {
		t.Errorf("IDE disk read back as %+v", d.Disks[0])
	}
	x := rawXML(t, pr.live, id, 0)
	xmlHas(t, "i440fx XML", x, "bus='ide'", "<boot dev='cdrom'/>")
	if strings.Contains(x, "pcie-root-port") || strings.Contains(x, "bus='sata'") {
		t.Errorf("an i440fx domain must have neither PCIe root ports nor SATA devices")
	}
	// ISO media on the IDE CD-ROM.
	iso, err := pr.p.UploadISO(pr.ctx, "default", pr.name("media.iso"), 1<<20, bytes.NewReader(make([]byte, 1<<20)))
	if err != nil {
		t.Fatalf("UploadISO: %v", err)
	}
	if _, err := pr.p.MountISO(pr.ctx, id, iso.Path); err != nil {
		t.Fatalf("MountISO on an IDE cdrom: %v", err)
	}
	xmlHas(t, "after MountISO", rawXML(t, pr.live, id, 0), iso.Path)
	if _, err := pr.p.UnmountISO(pr.ctx, id); err != nil {
		t.Fatalf("UnmountISO: %v", err)
	}
	if strings.Contains(rawXML(t, pr.live, id, 0), iso.Path) {
		t.Error("UnmountISO left the media in the drive")
	}
	pr.deleteVM(id)
	_ = pr.live.deleteVolumeByPath(iso.Path)

	// SPICE + QXL + USB redirection, when the host's qemu has them.
	if has(hc.GraphicsTypes, "spice") && has(hc.VideoModels, "qxl") {
		id := pr.emptyVM("spice", true, func(s *vp.VMSpec) {
			s.Hardware = &vp.HardwareSpec{Graphics: "spice", VideoModel: "qxl", USBRedirChannels: 2}
		})
		d := getVM(t, pr.p, id)
		if d.Hardware.Graphics != "spice" || d.Hardware.VideoModel != "qxl" || d.Hardware.USBRedirChannels != 2 {
			t.Errorf("SPICE VM hardware = %+v", d.Hardware)
		}
		ep, err := pr.p.Console(pr.ctx, id)
		if err != nil || ep.Kind != vp.ConsoleSPICE || ep.Port == 0 || ep.Password == "" {
			t.Errorf("SPICE console endpoint = %+v, %v", ep, err)
		}
		pr.deleteVM(id)
	} else {
		t.Logf("SPICE/QXL not offered by this host (graphics %v, video %v): not run", hc.GraphicsTypes, hc.VideoModels)
	}
	if _, err := pr.p.CreateVM(pr.ctx, vp.VMSpec{Name: pr.name("usbredir"), VCPUs: 1, MemoryMB: 128,
		Hardware: &vp.HardwareSpec{USBRedirChannels: 1}}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("USB redirection without SPICE must be ErrInvalidSpec, got %v", err)
	}

	// Headless VM: no graphics, no video.
	id = pr.emptyVM("headless", true, func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{Graphics: "none"} })
	if g := getVM(t, pr.p, id).Hardware.Graphics; g != "none" {
		t.Errorf("headless VM reports graphics %q", g)
	}
	if _, err := pr.p.Console(pr.ctx, id); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("Console on a headless VM must be ErrUnsupported, got %v", err)
	}
	pr.deleteVM(id)

	// A bus the host does not offer for the machine type is refused with the list.
	if !has(hc.DiskBuses, "nvme") {
		_, err := pr.p.CreateVM(pr.ctx, vp.VMSpec{Name: pr.name("nvme"), VCPUs: 1, MemoryMB: 128,
			Disks: []vp.DiskSpec{{CapacityGB: 0.0625, Bus: "nvme"}}})
		if !errors.Is(err, vp.ErrInvalidSpec) || !strings.Contains(err.Error(), "not offered") {
			t.Errorf("NVMe bus not offered by this host: expected a clear ErrInvalidSpec, got %v", err)
		}
		t.Logf("this libvirt does not offer the nvme disk bus (%v): refusal proven, a real NVMe disk is NOT", hc.DiskBuses)
	} else {
		id := pr.emptyVM("nvme", true, func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{CapacityGB: 0.0625, Bus: "nvme"}} })
		if b := getVM(t, pr.p, id).Disks[0].Bus; b != "nvme" {
			t.Errorf("NVMe disk read back as %q", b)
		}
		pr.deleteVM(id)
	}
}

// TestReal_SerialConsole boots the serial boot sector and proves the console
// stream in BOTH directions: the guest's banner is read, and bytes written to the
// stream come back echoed by the guest.
func TestReal_SerialConsole(t *testing.T) {
	pr := realProof(t, "serial")
	id, _ := pr.bootVM("vm", false, nil)
	defer pr.deleteVM(id)

	if _, err := pr.p.SerialConsole(pr.ctx, id); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("SerialConsole on a stopped VM must be ErrConflict, got %v", err)
	}
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatalf("PowerStart: %v", err)
	}
	con, err := pr.p.SerialConsole(pr.ctx, id)
	if err != nil {
		t.Fatalf("SerialConsole: %v", err)
	}
	defer con.Close()

	got := make(chan []byte, 64)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := con.Read(buf)
			if n > 0 {
				got <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				close(got)
				return
			}
		}
	}()
	var seen bytes.Buffer
	waitSeen := func(want string, timeout time.Duration) bool {
		deadline := time.After(timeout)
		for !strings.Contains(seen.String(), want) {
			select {
			case b, ok := <-got:
				if !ok {
					return false
				}
				seen.Write(b)
			case <-deadline:
				return false
			}
		}
		return true
	}
	// The banner is printed once at boot; the console may attach after it. Either
	// way the echo loop answers, so probe it until the guest is there.
	deadline := time.Now().Add(90 * time.Second)
	probe := "unihv-ping-7f3a"
	for !strings.Contains(seen.String(), probe) {
		if time.Now().After(deadline) {
			t.Fatalf("the guest never echoed the probe; console output so far: %q", seen.String())
		}
		if _, err := con.Write([]byte(probe)); err != nil {
			t.Fatalf("console write: %v", err)
		}
		waitSeen(probe, 2*time.Second)
	}
	t.Logf("serial console output: %q", seen.String())
	if !strings.Contains(seen.String(), probe) {
		t.Fatal("bytes written to the console were not echoed back by the guest")
	}
	if strings.Contains(seen.String(), serialBanner) {
		t.Log("boot banner captured too")
	}
	if err := con.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := con.Write([]byte("x")); err == nil {
		t.Error("writing to a closed console must fail")
	}
	// A second session can attach after the first one is closed, and reads the
	// banner from a fresh boot.
	// The guest has no OS to honour a graceful shutdown: power it off hard.
	l, dom, _ := pr.live.domainHandle(id)
	pr.own(dom.Name)
	if err := l.DomainDestroy(dom); err != nil {
		t.Fatal(err)
	}
	// Start paused, attach, then resume: nothing of the boot output can be missed.
	if _, err := l.DomainCreateWithFlags(dom, uint32(libvirt.DomainStartPaused)); err != nil {
		t.Fatalf("start paused: %v", err)
	}
	con2, err := pr.p.SerialConsole(pr.ctx, id)
	if err != nil {
		t.Fatalf("second SerialConsole: %v", err)
	}
	defer con2.Close()
	if err := l.DomainResume(dom); err != nil {
		t.Fatal(err)
	}
	banner := make(chan string, 1)
	go func() {
		var acc bytes.Buffer
		buf := make([]byte, 4096)
		for !strings.Contains(acc.String(), serialBanner) {
			n, err := con2.Read(buf)
			acc.Write(buf[:n])
			if err != nil && err != io.EOF {
				break
			}
			if err == io.EOF {
				break
			}
		}
		banner <- acc.String()
	}()
	select {
	case out := <-banner:
		if !strings.Contains(out, serialBanner) {
			t.Fatalf("boot banner not read from the serial console; got %q", out)
		}
		t.Logf("boot banner read from the serial console: %q", strings.TrimSpace(out))
	case <-time.After(90 * time.Second):
		t.Fatal("timed out waiting for the boot banner")
	}
}

// TestReal_ConsolePassword: the graphical console is never open without a
// password, listens where configured, and Console() issues a fresh ticket.
func TestReal_ConsolePassword(t *testing.T) {
	pr := realProof(t, "vnc")
	id := pr.emptyVM("vm", true, nil)
	defer pr.deleteVM(id)

	secure := rawXML(t, pr.live, id, libvirt.DomainXMLSecure|libvirt.DomainXMLInactive)
	var gx graphicsXML
	if err := xmlUnmarshal(secure, &gx); err != nil || len(gx.Devices.Graphics) != 1 {
		t.Fatalf("graphics element: %v / %+v", err, gx)
	}
	g := gx.Devices.Graphics[0]
	if g.Type != "vnc" || len(g.Passwd) != 8 {
		t.Fatalf("VNC must be defined with a random 8-character password, got type %q passwd %q", g.Type, g.Passwd)
	}
	// libvirt on a loopback endpoint: the console listens on loopback, not 0.0.0.0.
	if isLoopbackHost(pr.live.es.host()) && g.Listen != "127.0.0.1" {
		t.Errorf("local libvirt: VNC listens on %q, want 127.0.0.1", g.Listen)
	}
	if strings.Contains(rawXML(t, pr.live, id, 0), g.Passwd) {
		t.Error("the console password leaks in the non-secure XML dump")
	}
	ep1, err := pr.p.Console(pr.ctx, id)
	if err != nil {
		t.Fatalf("Console: %v", err)
	}
	ep2, err := pr.p.Console(pr.ctx, id)
	if err != nil {
		t.Fatalf("Console: %v", err)
	}
	if ep1.Port == 0 || len(ep1.Password) != 8 || ep1.Password == g.Passwd || ep1.Password == ep2.Password {
		t.Fatalf("Console must return a fresh ticket each time: static %q, tickets %q / %q, port %d", g.Passwd, ep1.Password, ep2.Password, ep1.Port)
	}
	live := rawXML(t, pr.live, id, libvirt.DomainXMLSecure)
	xmlHas(t, "live XML after a ticket", live, "passwd='"+ep2.Password+"'", "passwdValidTo='")

	// The VNC server itself: it must offer VNC authentication and NOT "None".
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", itoa(ep2.Port)), 5*time.Second)
	if err != nil {
		t.Skipf("VNC port %d not reachable from the test process (%v): server-side auth check not run", ep2.Port, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	hello := make([]byte, 12)
	if _, err := io.ReadFull(conn, hello); err != nil || !strings.HasPrefix(string(hello), "RFB ") {
		t.Fatalf("not an RFB server: %q, %v", hello, err)
	}
	if _, err := conn.Write([]byte("RFB 003.008\n")); err != nil {
		t.Fatal(err)
	}
	n := make([]byte, 1)
	if _, err := io.ReadFull(conn, n); err != nil || n[0] == 0 {
		t.Fatalf("RFB security types: count %d, %v", n[0], err)
	}
	types := make([]byte, n[0])
	if _, err := io.ReadFull(conn, types); err != nil {
		t.Fatal(err)
	}
	hasAuth := false
	for _, ty := range types {
		if ty == 1 {
			t.Fatalf("the VNC server accepts connections WITHOUT authentication (security types %v)", types)
		}
		hasAuth = hasAuth || ty == 2
	}
	if !hasAuth {
		t.Fatalf("the VNC server does not offer VNC authentication (security types %v)", types)
	}
	t.Logf("VNC server on port %d offers security types %v (2 = VNC auth, 1 = none)", ep2.Port, types)

	// A configured listen address is honoured.
	p2, err := NewLiveWithConfig("kvm-proof-listen", LiveConfig{Endpoint: pr.live.endpoint, VNCListen: "0.0.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	task, err := p2.CreateVM(pr.ctx, vp.VMSpec{Name: pr.name("listen"), VCPUs: 1, MemoryMB: 128})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	defer pr.deleteVM(task.EntityID)
	xmlHas(t, "configured listen address", rawXML(t, pr.live, task.EntityID, libvirt.DomainXMLInactive), "listen='0.0.0.0'")
	if _, err := NewLiveWithConfig("x", LiveConfig{Endpoint: pr.live.endpoint, VNCListen: "everywhere"}); err == nil {
		t.Error("a listen address that is not an IP must be refused")
	}
}
