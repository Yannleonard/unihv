package kvm

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// wellFormed fails the test unless s parses as XML.
func wellFormed(t *testing.T, what, s string) {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(s))
	for {
		if _, err := dec.Token(); err == io.EOF {
			return
		} else if err != nil {
			t.Fatalf("%s is not well-formed XML: %v\n%s", what, err, s)
		}
	}
}

// TestUnit_XMLInjection: hostile strings in every user-controlled field end up as
// DATA in the rendered XML — never as markup.
func TestUnit_XMLInjection(t *testing.T) {
	const evil = `x'/><hostdev mode='subsystem' type='pci'/><y a='`
	d := &libvirtDomain{
		Name: evil, VCPUs: 1, MemoryKB: 1 << 20, VirtType: "kvm", BootISO: "/iso/" + evil, SeedISO: "/seed/" + evil,
		VNCListen: "127.0.0.1", GraphicsPassword: "a'b<c>d",
		Labels: map[string]string{evil: evil},
		CPU:    &vp.CPUSpec{Model: evil},
		Disks: []libvirtDisk{
			{Target: "vda", Driver: evil, Source: "/img/" + evil, Bus: "virtio", Cache: "none"},
			{Target: "vdb", Driver: "raw", Source: evil, Pool: evil, SrcType: "volume", Bus: "virtio"},
			{Target: "vdc", Driver: "raw", Source: "/dev/" + evil, SrcType: "block", Bus: "virtio", Encrypted: true, SecretUUID: evil},
		},
		NICs: []libvirtNIC{
			{Network: evil, Model: "virtio", MAC: evil, FilterRef: evil},
			{Network: evil, SrcType: "bridge"}, {Network: evil, SrcType: "direct", DirectMode: evil},
		},
		HW: &vp.HardwareSpec{MachineType: evil, NUMANodeset: evil, NUMAMode: evil, VideoModel: evil, SoundModel: evil,
			WatchdogModel: evil, WatchdogAction: evil, BootOrder: []string{evil},
			CPUPinning: []vp.VCPUPin{{VCPU: 0, CPUSet: evil}}, NUMA: []vp.NUMACell{{CPUs: evil, MemoryMB: 1024}},
			HostDevices: []vp.HostDeviceSpec{{Type: "usb", VendorID: evil, ProductID: evil}, {Type: "mdev", MdevUUID: evil}}},
	}
	out := renderDomainXML(d)
	wellFormed(t, "domain XML", out)
	if n := strings.Count(out, "<hostdev"); n != 2 {
		t.Fatalf("injected markup became elements: %d <hostdev> (2 legitimate)\n%s", n, out)
	}
	var back struct {
		Name string `xml:"name"`
	}
	if err := xml.Unmarshal([]byte(out), &back); err != nil || back.Name != evil {
		t.Fatalf("the name did not survive as data: %q, %v", back.Name, err)
	}
	for what, s := range map[string]string{
		"network":    renderNetworkXMLOpts(vp.NetworkSpec{Name: evil, Type: "nat", Bridge: evil, CIDR: "10.1.2.0/24"}, vp.NetworkOptions{Domain: evil, DHCPStart: evil, DHCPEnd: evil, Hosts: []vp.DHCPHost{{MAC: evil, IP: evil, Name: evil}}}),
		"bridge net": renderNetworkXMLOpts(vp.NetworkSpec{Name: evil, Type: "bridge", Bridge: evil, VLAN: 3}, vp.NetworkOptions{OpenVSwitch: true}),
		"pool":       renderPoolXML(vp.StoragePoolSpec{Name: evil, Type: "rbd", SourceName: evil, SourceHosts: []string{evil}, AuthUsername: evil, AuthSecretUUID: evil}),
		"nfs pool":   renderPoolXML(vp.StoragePoolSpec{Name: evil, Type: "netfs", SourcePath: evil, TargetPath: evil, SourceHosts: []string{evil}}),
		"lvm pool":   renderPoolXML(vp.StoragePoolSpec{Name: evil, Type: "logical", SourceName: evil, SourceDevices: []string{evil}}),
		"nwfilter":   renderNWFilterXML(vp.FirewallFilter{Name: evil, Rules: []vp.FirewallRule{{Action: "accept", Direction: "in", Protocol: "tcp", RemoteCIDR: "10.0.0.0/8", PortStart: 1}}}, evil),
		"volume":     renderVolumeXML(evil, evil, 1),
		"raw volume": renderRawVolumeXML(evil, 1),
		"backup":     renderBackupXML(evil, []string{evil, "vdb"}, map[string]string{evil: evil}),
		"checkpoint": renderCheckpointXML(evil, []string{evil}, map[string]string{evil: evil}),
		"cdrom":      renderCDROMDeviceXML(evil, evil, evil),
		"labels":     renderLabelsXML(map[string]string{evil: evil}, false),
		"seeds":      "<m>" + renderSeedsMetadata([]string{evil}) + "</m>",
	} {
		wellFormed(t, what, s)
		if strings.Contains(s, "<hostdev") || strings.Contains(s, "<y a=") {
			t.Errorf("%s: injected markup is live:\n%s", what, s)
		}
	}
	// And the validation layer refuses those values before any rendering.
	if err := validateNetworkSpec(vp.NetworkSpec{Name: evil, Type: "nat"}, vp.NetworkOptions{}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("hostile network name must be refused, got %v", err)
	}
	if err := validatePoolSpec(vp.StoragePoolSpec{Name: evil, Type: "dir", TargetPath: "/x"}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("hostile pool name must be refused, got %v", err)
	}
	if err := validateFirewallFilter(vp.FirewallFilter{Name: evil}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("hostile filter name must be refused, got %v", err)
	}
	if err := validateHardware(d.HW, 1, 1024, nil); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("hostile hardware options must be refused, got %v", err)
	}
	if err := validateNICSpec(vp.NICSpec{NetworkID: "default", FilterRef: evil}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("hostile filter reference must be refused, got %v", err)
	}
}

// TestUnit_RenderParseRoundTrip: what renderDomainXML writes, the parser reads.
func TestUnit_RenderParseRoundTrip(t *testing.T) {
	d := &libvirtDomain{
		Name: "rt", VCPUs: 2, MemoryKB: 2 << 20, VirtType: "kvm", Firmware: vp.FirmwareUEFI, IsTemplate: true,
		Labels: map[string]string{"a": "1", "b": "two words"},
		CPU:    &vp.CPUSpec{Sockets: 1, CoresPerSocket: 4, ThreadsPerCore: 1, Model: "Skylake-Server"},
		Disks: []libvirtDisk{
			{Target: "vda", Driver: "qcow2", Source: "/p/a.qcow2", Bus: "virtio", Cache: "none", IO: "native", BootOrder: 1, Discard: true, QoS: &vp.DiskQoS{TotalIOPS: 300}},
			{Target: "sdd", Driver: "raw", Source: "lv1", Pool: "vg", SrcType: "volume", Bus: "scsi"},
			{Target: "vdb", Driver: "raw", Source: "/p/enc.luks", Bus: "virtio", Encrypted: true, SecretUUID: "2d7891af-20be-4e5e-af83-190e8a922360"},
		},
		NICs: []libvirtNIC{{Network: "default", Model: "e1000e", MAC: "52:54:00:00:00:aa", Link: true, VLAN: 5, BootOrder: 2}},
		HW: &vp.HardwareSpec{MaxVCPUs: 4, MemoryBalloonMB: 1024, MemoryMaxMB: 8192, MemorySlots: 2, VideoModel: "virtio",
			Graphics: "vnc", SoundModel: "ich9", RNG: true, WatchdogModel: "i6300esb", WatchdogAction: "reset", BootMenu: true},
		VNCListen: "10.0.0.1", GraphicsPassword: "Abcd2345", SeedVolumes: []string{"/p/rt-seed.iso"}, SeedISO: "/p/rt-seed.iso",
	}
	out := injectMetadata(renderDomainXML(d), renderSeedsMetadata(d.SeedVolumes))
	wellFormed(t, "domain XML", out)
	back := &libvirtDomain{}
	applyDomainXML(back, out)
	applyDomainHardwareXML(back, out)
	if back.VCPUs != 2 || back.HW.MaxVCPUs != 4 || back.MemoryKB != 2<<20 || back.Firmware != vp.FirmwareUEFI || !back.IsTemplate {
		t.Errorf("basics: %+v", back)
	}
	// 2 vCPUs online out of the 4 of the topology (hot-add maximum).
	if back.CPU == nil || back.CPU.CoresPerSocket != 4 || back.CPU.Model != "Skylake-Server" {
		t.Errorf("cpu: %+v", back.CPU)
	}
	if back.Labels["a"] != "1" || back.Labels["b"] != "two words" {
		t.Errorf("labels: %v", back.Labels)
	}
	if len(back.Disks) != 3 || back.Disks[0].Cache != "none" || back.Disks[0].IO != "native" || back.Disks[0].BootOrder != 1 || !back.Disks[0].Discard ||
		back.Disks[0].QoS == nil || back.Disks[0].QoS.TotalIOPS != 300 || back.Disks[1].SrcType != "volume" || back.Disks[1].Pool != "vg" ||
		back.Disks[1].Source != "lv1" || back.Disks[1].Bus != "scsi" || !back.Disks[2].Encrypted || back.Disks[2].SecretUUID != d.Disks[2].SecretUUID {
		t.Errorf("disks: %+v", back.Disks)
	}
	if len(back.NICs) != 1 || back.NICs[0].VLAN != 5 || back.NICs[0].BootOrder != 2 || back.NICs[0].Model != "e1000e" {
		t.Errorf("nics: %+v", back.NICs)
	}
	hw := back.HW
	if hw.MemoryBalloonMB != 1024 || hw.MemoryMaxMB != 8192 || hw.MemorySlots != 2 || hw.VideoModel != "virtio" || hw.SoundModel != "ich9" ||
		!hw.RNG || hw.WatchdogModel != "i6300esb" || !hw.BootMenu || hw.MachineType != "q35" || len(hw.NUMA) != 1 {
		t.Errorf("hardware: %+v", hw)
	}
	if got := seedsFromXML(out); len(got) != 1 || got[0] != "/p/rt-seed.iso" {
		t.Errorf("seed metadata: %v", got)
	}
	if !strings.Contains(out, "listen='10.0.0.1' passwd='Abcd2345'") || strings.Contains(out, "0.0.0.0") {
		t.Errorf("graphics must listen on the configured address with the password:\n%s", out)
	}
	// Software emulation: no host-passthrough by default.
	tcg := &libvirtDomain{Name: "t", VCPUs: 2, MemoryKB: 1 << 20, VirtType: "qemu", CPU: &vp.CPUSpec{Sockets: 1, CoresPerSocket: 2, ThreadsPerCore: 1}}
	if x := renderDomainXML(tcg); strings.Contains(x, "host-passthrough") || !strings.Contains(x, "<topology sockets='1' cores='2' threads='1'/>") {
		t.Errorf("TCG domain CPU:\n%s", x)
	}
	if x := renderDomainXML(&libvirtDomain{Name: "k", VCPUs: 2, MemoryKB: 1 << 20, CPU: &vp.CPUSpec{Sockets: 1, CoresPerSocket: 2, ThreadsPerCore: 1}}); !strings.Contains(x, "mode='host-passthrough'") {
		t.Errorf("KVM domain CPU must default to host-passthrough:\n%s", x)
	}
	// i440fx: IDE cdroms, no PCIe ports.
	pc := renderDomainXML(&libvirtDomain{Name: "p", VCPUs: 1, MemoryKB: 1 << 20, HW: &vp.HardwareSpec{MachineType: "i440fx"}, BootISO: "/x.iso"})
	if !strings.Contains(pc, "machine='pc'") || !strings.Contains(pc, "<target dev='hda' bus='ide'/>") || strings.Contains(pc, "pcie-root-port") || !strings.Contains(pc, "<boot order='1'/>") {
		t.Errorf("i440fx domain:\n%s", pc)
	}
}

func TestUnit_AssignDiskTargets(t *testing.T) {
	d := &libvirtDomain{Disks: []libvirtDisk{{Bus: "virtio"}, {Bus: "scsi"}, {Bus: "sata"}, {Bus: ""}, {Bus: "nvme"}, {Bus: "nvme"}, {Bus: "usb"}, {Target: "vdc"}}}
	assignDiskTargets(d)
	want := []string{"vda", "sdd", "sde", "vdb", "nvme0n1", "nvme1n1", "sdf", "vdc"}
	for i, w := range want {
		if d.Disks[i].Target != w {
			t.Errorf("disk %d: target %q, want %q", i, d.Disks[i].Target, w)
		}
	}
	pc := &libvirtDomain{HW: &vp.HardwareSpec{MachineType: "i440fx"}, Disks: []libvirtDisk{{Bus: "ide"}, {Bus: "sata"}}}
	assignDiskTargets(pc)
	if pc.Disks[0].Target != "hdd" || pc.Disks[1].Target != "sda" {
		t.Errorf("i440fx targets: %+v", pc.Disks)
	}
}

func TestUnit_EndpointAndConfig(t *testing.T) {
	cases := []struct {
		in, transport, addr, driver string
	}{
		{"", "unix", "/var/run/libvirt/libvirt-sock", ""},
		{"/run/libvirt/libvirt-sock", "unix", "/run/libvirt/libvirt-sock", ""},
		{"unix:///tmp/s", "unix", "/tmp/s", ""},
		{"tcp://h:16509", "tcp", "h:16509", ""},
		{"tcp://h", "tcp", "h:16509", ""},
		{"h:1234", "tcp", "h:1234", ""},
		{"tls://h", "tls", "h:16514", ""},
		{"tls://[::1]:9", "tls", "[::1]:9", ""},
		{"tcp://127.0.0.1:16509?virt=qemu&vnclisten=10.0.0.1#test:///default", "tcp", "127.0.0.1:16509", "test:///default"},
	}
	for _, c := range cases {
		es, err := parseEndpointSpec(c.in)
		if err != nil || es.transport != c.transport || es.addr != c.addr || es.driverURI != c.driver {
			t.Errorf("parseEndpointSpec(%q) = %+v, %v", c.in, es, err)
		}
	}
	// The legacy helpers keep their contract.
	if n, a := parseEndpoint("tls://h:1"); n != "tcp" || a != "h:1" {
		t.Errorf("parseEndpoint(tls) = %s %s", n, a)
	}
	if endpointHost("tcp://host.docker.internal:16509?virt=qemu") != "host.docker.internal" || endpointHost("tcp://127.0.0.1:16509") != "" || endpointHost("/sock") != "" {
		t.Error("endpointHost")
	}
	cfg := LiveConfig{Endpoint: "tcp://h:1?virt=qemu&vnclisten=10.1.1.1"}
	if _, err := cfg.resolve(); err != nil || cfg.VirtType != "qemu" || cfg.VNCListen != "10.1.1.1" {
		t.Errorf("options from the endpoint: %+v, %v", cfg, err)
	}
	t.Setenv("UNIHV_KVM_VIRT_TYPE", "qemu")
	cfg = LiveConfig{Endpoint: "tcp://h:1"}
	if _, err := cfg.resolve(); err != nil || cfg.VirtType != "qemu" {
		t.Errorf("virt type from the environment: %+v, %v", cfg, err)
	}
	cfg = LiveConfig{Endpoint: "tcp://h:1", VirtType: "kvm"}
	if _, err := cfg.resolve(); err != nil || cfg.VirtType != "kvm" {
		t.Errorf("explicit virt type must win over the environment: %+v, %v", cfg, err)
	}
	for what, bad := range map[string]LiveConfig{
		"credentials on tcp":   {Endpoint: "tcp://u:p@h:1"},
		"credentials on tls":   {Endpoint: "tls://h", Username: "u", Password: "p"},
		"bad virt type":        {Endpoint: "tcp://h:1", VirtType: "xen"},
		"bad listen address":   {Endpoint: "tcp://h:1", VNCListen: "not-an-ip"},
		"cert without its key": {Endpoint: "tls://h", TLSCACert: "/ca", TLSClientCert: "/c"},
	} {
		if _, err := bad.resolve(); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	if _, err := (&LiveConfig{}).tlsConfig("h"); err == nil {
		t.Error("TLS without a CA and without noverify must be refused")
	}
	// virt type from capabilities
	const kvmCaps = `<capabilities><guest><os_type>hvm</os_type><arch name='x86_64'><domain type='qemu'/><domain type='kvm'/></arch></guest></capabilities>`
	const tcgCaps = `<capabilities><guest><os_type>hvm</os_type><arch name='x86_64'><domain type='qemu'/></arch></guest><guest><os_type>hvm</os_type><arch name='aarch64'><domain type='qemu'/></arch></guest></capabilities>`
	if got := virtTypesFromCaps(kvmCaps); len(got) != 2 || got[1] != "kvm" {
		t.Errorf("virtTypesFromCaps(kvm host) = %v", got)
	}
	if got := virtTypesFromCaps(tcgCaps); len(got) != 1 || got[0] != "qemu" {
		t.Errorf("virtTypesFromCaps(tcg host) = %v", got)
	}
}

func TestUnit_MigratePlan(t *testing.T) {
	has := func(p migratePlan, f libvirt.DomainMigrateFlags) bool { return p.flags&f != 0 }
	param := func(p migratePlan, field string) (any, bool) {
		for _, tp := range p.params {
			if tp.Field == field {
				return tp.Value.I, true
			}
		}
		return nil, false
	}
	// live, shared storage
	p, err := buildMigratePlan(vp.HostMigrateOptions{Live: true}, true)
	if err != nil || !has(p, libvirt.MigrateLive) || !has(p, libvirt.MigratePeer2peer) || !has(p, libvirt.MigratePersistDest) ||
		!has(p, libvirt.MigrateUndefineSource) || has(p, libvirt.MigrateNonSharedDisk) || has(p, libvirt.MigrateOffline) || len(p.params) != 0 {
		t.Errorf("live/shared plan: %+v, %v", p, err)
	}
	// live with full storage copy + tuning
	p, err = buildMigratePlan(vp.HostMigrateOptions{Live: true, CopyStorage: true, KeepSource: true, AutoConverge: true, Compressed: true,
		DestName: "vm2", MigrateURI: "tcp://10.0.0.2", BandwidthMiBps: 100}, true)
	if err != nil || !has(p, libvirt.MigrateNonSharedDisk) || has(p, libvirt.MigrateNonSharedInc) || has(p, libvirt.MigrateUndefineSource) ||
		!has(p, libvirt.MigrateAutoConverge) || !has(p, libvirt.MigrateCompressed) {
		t.Errorf("live/copy plan: %+v, %v", p, err)
	}
	if v, ok := param(p, libvirt.MigrateParamDestName); !ok || v != "vm2" {
		t.Errorf("destination name param: %v", v)
	}
	if v, ok := param(p, libvirt.MigrateParamURI); !ok || v != "tcp://10.0.0.2" {
		t.Errorf("migrate uri param: %v", v)
	}
	if v, ok := param(p, libvirt.MigrateParamBandwidth); !ok || v != uint64(100) {
		t.Errorf("bandwidth param: %v (%T)", v, v)
	}
	p, _ = buildMigratePlan(vp.HostMigrateOptions{Live: true, IncrementalStorage: true}, true)
	if !has(p, libvirt.MigrateNonSharedInc) || has(p, libvirt.MigrateNonSharedDisk) {
		t.Errorf("incremental storage plan: %+v", p)
	}
	// offline
	p, err = buildMigratePlan(vp.HostMigrateOptions{}, false)
	if err != nil || !has(p, libvirt.MigrateOffline) || has(p, libvirt.MigrateLive) || !has(p, libvirt.MigratePersistDest) {
		t.Errorf("offline plan: %+v, %v", p, err)
	}
	for what, c := range map[string]struct {
		o       vp.HostMigrateOptions
		running bool
		want    error
	}{
		"live on a stopped VM":      {vp.HostMigrateOptions{Live: true}, false, vp.ErrConflict},
		"offline on a running VM":   {vp.HostMigrateOptions{}, true, vp.ErrConflict},
		"offline with storage copy": {vp.HostMigrateOptions{CopyStorage: true}, false, vp.ErrUnsupported},
		"both copy modes":           {vp.HostMigrateOptions{Live: true, CopyStorage: true, IncrementalStorage: true}, true, vp.ErrInvalidSpec},
		"negative bandwidth":        {vp.HostMigrateOptions{Live: true, BandwidthMiBps: -1}, true, vp.ErrInvalidSpec},
		"bad destination name":      {vp.HostMigrateOptions{Live: true, DestName: "a b"}, true, vp.ErrInvalidSpec},
		"bad migrate uri":           {vp.HostMigrateOptions{Live: true, MigrateURI: "nowhere"}, true, vp.ErrInvalidSpec},
	} {
		if _, err := buildMigratePlan(c.o, c.running); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", what, err, c.want)
		}
	}
	// destinations
	for in, want := range map[string]migrateDest{
		"qemu+tls://host2/system":      {transport: "tls", host: "host2", endpoint: "tls://host2:16514"},
		"qemu://host2/system":          {transport: "tls", host: "host2", endpoint: "tls://host2:16514"},
		"qemu+tcp://10.0.0.2:5/system": {transport: "tcp", host: "10.0.0.2", endpoint: "tcp://10.0.0.2:5"},
		"qemu+ssh://root@host2/system": {transport: "ssh", host: "host2", endpoint: ""},
		"qemu+tcp://[fe80::1]/system":  {transport: "tcp", host: "fe80::1", endpoint: "tcp://[fe80::1]:16509"},
	} {
		got, err := parseMigrateDest(in)
		if err != nil || got.transport != want.transport || got.host != want.host || got.endpoint != want.endpoint || got.uri != in {
			t.Errorf("parseMigrateDest(%q) = %+v, %v", in, got, err)
		}
	}
	const caps = `<capabilities><host><uuid>x</uuid><cpu><arch>x86_64</arch><model>EPYC</model><feature name='avx2'/></cpu><topology><cells><cell><cpus><cpu id='0'/></cpus></cell></cells></topology></host><guest><arch><cpu>no</cpu></arch></guest></capabilities>`
	if got := hostCPUXML(caps); got != `<cpu><arch>x86_64</arch><model>EPYC</model><feature name='avx2'/></cpu>` {
		t.Errorf("hostCPUXML = %q", got)
	}
	if cpuCompareReason(int32(libvirt.CPUCompareIdentical)) != "" || cpuCompareReason(int32(libvirt.CPUCompareSuperset)) != "" ||
		cpuCompareReason(int32(libvirt.CPUCompareIncompatible)) == "" || cpuCompareReason(int32(libvirt.CPUCompareError)) == "" {
		t.Error("cpuCompareReason")
	}
}

func TestUnit_OVFAndImageSniffing(t *testing.T) {
	info, err := parseOVF([]byte(strings.Replace(proofOVF, "%s", "disk1.vmdk", 1)))
	if err != nil || info.VCPUs != 2 || info.MemoryMB != 256 || info.Firmware != vp.FirmwareBIOS || len(info.DiskFiles) != 1 || info.DiskFiles[0] != "disk1.vmdk" {
		t.Fatalf("parseOVF: %+v, %v", info, err)
	}
	efi := strings.Replace(strings.Replace(proofOVF, "%s", "d.vmdk", 1), "<Info>Virtual hardware</Info>", `<Info>Virtual hardware</Info><vmw:Config ovf:required="false" vmw:key="firmware" vmw:value="efi"/>`, 1)
	if info, err := parseOVF([]byte(efi)); err != nil || info.Firmware != vp.FirmwareUEFI {
		t.Errorf("OVF firmware: %+v, %v", info, err)
	}
	if _, err := parseOVF([]byte("<Envelope><oops")); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("broken OVF must be ErrInvalidSpec, got %v", err)
	}
	for units, want := range map[string]int64{"byte * 2^20": 4096, "byte * 2^30": 4096 * 1024, "byte * 2^10": 4, "MegaBytes": 4096, "": 4096} {
		if got := ovfMemoryMB(4096, units); got != want {
			t.Errorf("ovfMemoryMB(4096, %q) = %d, want %d", units, got, want)
		}
	}
	if got := ovfMemoryMB(2<<30, "byte"); got != 2048 {
		t.Errorf("ovfMemoryMB(bytes) = %d", got)
	}
}

func TestUnit_NWFilterRoundTrip(t *testing.T) {
	f := vp.FirewallFilter{Name: "web", Rules: []vp.FirewallRule{
		{Action: "accept", Direction: "in", Protocol: "tcp", PortStart: 443, RemoteCIDR: "192.168.0.0/16", Priority: 10},
		{Action: "reject", Direction: "out", Protocol: "udp", PortStart: 53, PortEnd: 54, RemoteCIDR: "8.8.8.8/32"},
		{Action: "drop", Direction: "inout", Protocol: "icmp"},
		{Action: "accept", Direction: "inout", Protocol: "tcp", PortStart: 22},
	}}
	if err := validateFirewallFilter(f); err != nil {
		t.Fatal(err)
	}
	x := renderNWFilterXML(f, "2d7891af-20be-4e5e-af83-190e8a922360")
	wellFormed(t, "nwfilter", x)
	back, uuid, err := parseNWFilter(x)
	if err != nil || uuid != "2d7891af-20be-4e5e-af83-190e8a922360" || back.Name != "web" {
		t.Fatalf("parseNWFilter: %+v %q %v", back, uuid, err)
	}
	// The inout rule with a port becomes one inbound + one outbound rule.
	if len(back.Rules) != 5 {
		t.Fatalf("rules read back: %+v", back.Rules)
	}
	r := back.Rules
	if r[0].RemoteCIDR != "192.168.0.0/16" || r[0].PortStart != 443 || r[0].PortEnd != 443 || r[0].Priority != 10 || r[0].Direction != "in" {
		t.Errorf("rule 0: %+v", r[0])
	}
	if r[1].Action != "reject" || r[1].Direction != "out" || r[1].RemoteCIDR != "8.8.8.8/32" || r[1].PortEnd != 54 || !strings.Contains(x, "dstipaddr='8.8.8.8'") {
		t.Errorf("rule 1: %+v\n%s", r[1], x)
	}
	if r[2].Protocol != "icmp" || r[2].Direction != "inout" || r[3].Direction != "in" || r[4].Direction != "out" || r[4].PortStart != 22 {
		t.Errorf("rules 2-4: %+v", r[2:])
	}
}

func TestUnit_EditDefinitionXML(t *testing.T) {
	const raw = `<domain type='qemu'>
  <name>e</name>
  <memory unit='KiB'>1048576</memory>
  <vcpu placement='static'>2</vcpu>
  <os firmware='efi'>
    <type arch='x86_64' machine='pc-q35-8.2'>hvm</type>
    <firmware>
      <feature enabled='yes' name='secure-boot'/>
    </firmware>
    <loader readonly='yes' secure='yes' type='pflash'>/usr/share/OVMF/OVMF_CODE_4M.ms.fd</loader>
    <nvram template='/usr/share/OVMF/OVMF_VARS_4M.ms.fd'>/var/lib/libvirt/qemu/nvram/e_VARS.fd</nvram>
    <boot dev='hd'/>
    <bootmenu enable='no'/>
  </os>
  <features>
    <acpi/>
    <smm state='on'/>
  </features>
  <cpu mode='custom' match='exact' check='none'>
    <model fallback='forbid'>qemu64</model>
  </cpu>
  <devices>
    <disk type='file' device='disk'>
      <source file='/a.qcow2'/>
      <target dev='vda' bus='virtio'/>
      <boot order='1'/>
    </disk>
    <graphics type='vnc' port='-1' passwd='Abcd2345'/>
  </devices>
</domain>
`
	model := &libvirtDomain{}
	applyDomainXML(model, raw)
	applyDomainHardwareXML(model, raw)
	bios := vp.FirmwareBIOS
	yes := true
	out, err := editDefinitionXML(raw, model, definitionEdit{firmware: &bios, bootOrder: []string{"network", "cdrom"}, bootMenu: &yes,
		cpu: &vp.CPUSpec{Sockets: 2, CoresPerSocket: 2, ThreadsPerCore: 2, Model: "host-model"}})
	if err != nil {
		t.Fatal(err)
	}
	wellFormed(t, "edited XML", out)
	for _, gone := range []string{"firmware='efi'", "<loader", "<nvram", "<firmware>", "<smm", "<boot dev='hd'/>", "<boot order='1'/>", "enable='no'", "qemu64"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q must be gone:\n%s", gone, out)
		}
	}
	for _, kept := range []string{"<vcpu placement='static'>8</vcpu>", "<cpu mode='host-model'>", "<topology sockets='2' cores='2' threads='2'/>",
		"<boot dev='network'/>\n    <boot dev='cdrom'/>", "<bootmenu enable='yes'/>", "passwd='Abcd2345'", "<source file='/a.qcow2'/>", "machine='pc-q35-8.2'"} {
		if !strings.Contains(out, kept) {
			t.Errorf("%q expected:\n%s", kept, out)
		}
	}
	back := &libvirtDomain{}
	applyDomainXML(back, out)
	applyDomainHardwareXML(back, out)
	if back.Firmware != vp.FirmwareBIOS || back.VCPUs != 8 || strings.Join(back.HW.BootOrder, ",") != "network,cdrom" || !back.HW.BootMenu {
		t.Errorf("edited definition read back: %+v %+v", back, back.HW)
	}
	// To UEFI from BIOS.
	uefi := vp.FirmwareUEFI
	out2, err := editDefinitionXML(out, back, definitionEdit{firmware: &uefi})
	if err != nil || !strings.Contains(out2, "<os firmware='efi'>") {
		t.Errorf("BIOS -> UEFI: %v\n%s", err, out2)
	}
	// A topology that contradicts the vCPU hot-add maximum is refused.
	hot := &libvirtDomain{VCPUs: 2, HW: &vp.HardwareSpec{MaxVCPUs: 6}}
	if _, err := editDefinitionXML(raw, hot, definitionEdit{cpu: &vp.CPUSpec{Sockets: 1, CoresPerSocket: 4, ThreadsPerCore: 1}}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("topology vs vCPU maximum must be ErrInvalidSpec, got %v", err)
	}
}

func TestUnit_NodeDeviceAndDomCaps(t *testing.T) {
	const pf = `<device><name>pci_0000_03_00_0</name><driver><name>ixgbe</name></driver>
<capability type='pci'><domain>0</domain><bus>3</bus><slot>0</slot><function>0</function>
<product id='0x10fb'>82599ES 10-Gigabit</product><vendor id='0x8086'>Intel Corporation</vendor>
<capability type='virt_functions' maxCount='63'><address domain='0x0000' bus='0x03' slot='0x10' function='0x0'/><address domain='0x0000' bus='0x03' slot='0x10' function='0x2'/></capability>
<capability type='mdev_types'><type id='nvidia-63'><name>GRID</name></type></capability>
<iommuGroup number='17'><address domain='0x0000' bus='0x03' slot='0x00' function='0x0'/></iommuGroup></capability></device>`
	hd, ok := parseNodeDevice(pf)
	if !ok || hd.Kind != "pci" || hd.Address != "0000:03:00.0" || hd.VendorID != "0x8086" || hd.ProductID != "0x10fb" || hd.Vendor != "Intel Corporation" ||
		hd.Driver != "ixgbe" || hd.IOMMUGroup != 17 || hd.SRIOVVirtualFunctions != 2 || hd.IsVirtualFunction || len(hd.MdevTypes) != 1 || hd.MdevTypes[0] != "nvidia-63" {
		t.Errorf("PF: %+v (%v)", hd, ok)
	}
	const vf = `<device><name>pci_0000_03_10_0</name><capability type='pci'><domain>0</domain><bus>3</bus><slot>16</slot><function>0</function>
<capability type='phys_function'><address domain='0x0000' bus='0x03' slot='0x00' function='0x0'/></capability></capability></device>`
	if hd, ok := parseNodeDevice(vf); !ok || !hd.IsVirtualFunction || hd.Address != "0000:03:10.0" || hd.IOMMUGroup != -1 {
		t.Errorf("VF: %+v", hd)
	}
	const usb = `<device><name>usb_1_2</name><capability type='usb_device'><bus>1</bus><device>4</device><product id='0x0002'>Hub</product><vendor id='0x1d6b'>Linux Foundation</vendor></capability></device>`
	if hd, ok := parseNodeDevice(usb); !ok || hd.Kind != "usb" || hd.Address != "1.4" || hd.VendorID != "0x1d6b" {
		t.Errorf("USB: %+v", hd)
	}
	const mdev = `<device><name>mdev_4b20d080</name><capability type='mdev'><type id='nvidia-63'/><uuid>4b20d080-1b54-4048-85b3-a6a62d165c01</uuid><iommuGroup number='3'/></capability></device>`
	if hd, ok := parseNodeDevice(mdev); !ok || hd.Kind != "mdev" || hd.Address != "4b20d080-1b54-4048-85b3-a6a62d165c01" || hd.IOMMUGroup != 3 {
		t.Errorf("mdev: %+v", hd)
	}
	if _, ok := parseNodeDevice(`<device><name>net_eth0</name><capability type='net'/></device>`); ok {
		t.Error("a network interface is not a passthrough device")
	}
	const dc = `<domainCapabilities><domain>kvm</domain><machine>pc-q35-8.2</machine><vcpu max='288'/>
<os supported='yes'><enum name='firmware'><value>efi</value></enum><loader supported='yes'><enum name='secure'><value>yes</value><value>no</value></enum></loader></os>
<cpu><mode name='host-passthrough' supported='yes'/><mode name='host-model' supported='no'/><mode name='custom' supported='yes'><model usable='yes'>EPYC</model><model usable='no'>Icelake-Server</model></mode></cpu>
<devices><disk supported='yes'><enum name='bus'><value>virtio</value><value>sata</value></enum></disk>
<graphics supported='yes'><enum name='type'><value>vnc</value></enum></graphics>
<video supported='yes'><enum name='modelType'><value>virtio</value></enum></video>
<hostdev supported='no'><enum name='subsysType'><value>pci</value></enum></hostdev></devices></domainCapabilities>`
	c, err := parseDomCaps(dc)
	if err != nil || c.Domain != "kvm" || c.MaxVCPUs != 288 || !c.Secure || strings.Join(c.CPUModes, ",") != "host-passthrough,custom" ||
		strings.Join(c.CPUModels, ",") != "EPYC" || strings.Join(c.DiskBuses, ",") != "virtio,sata" || len(c.Hostdev) != 0 || len(c.Graphics) != 1 {
		t.Errorf("parseDomCaps: %+v, %v", c, err)
	}
}

func TestUnit_PoolAndNetworkXML(t *testing.T) {
	nfs := renderPoolXML(vp.StoragePoolSpec{Name: "n", Type: "nfs", SourceHosts: []string{"nas"}, SourcePath: "/exp", TargetPath: "/mnt/n"})
	for _, w := range []string{"<pool type='netfs'>", "<host name='nas'/>", "<dir path='/exp'/>", "<format type='nfs'/>", "<path>/mnt/n</path>"} {
		if !strings.Contains(nfs, w) {
			t.Errorf("nfs pool lacks %q:\n%s", w, nfs)
		}
	}
	rbd := renderPoolXML(vp.StoragePoolSpec{Name: "c", Type: "ceph", SourceHosts: []string{"m1:6789", "m2"}, SourceName: "rbd", AuthUsername: "admin", AuthSecretUUID: "2d7891af-20be-4e5e-af83-190e8a922360"})
	for _, w := range []string{"<pool type='rbd'>", "<name>rbd</name>", "<host name='m1' port='6789'/>", "<host name='m2'/>", "<auth type='ceph' username='admin'>", "<secret uuid='2d7891af-20be-4e5e-af83-190e8a922360'/>"} {
		if !strings.Contains(rbd, w) {
			t.Errorf("rbd pool lacks %q:\n%s", w, rbd)
		}
	}
	iscsi := renderPoolXML(vp.StoragePoolSpec{Name: "i", Type: "iscsi", SourceHosts: []string{"10.0.0.9"}, SourceName: "iqn.2024-01.x:t"})
	if !strings.Contains(iscsi, "<device path='iqn.2024-01.x:t'/>") || !strings.Contains(iscsi, "<path>/dev/disk/by-path</path>") {
		t.Errorf("iscsi pool:\n%s", iscsi)
	}
	lvm := renderPoolXML(vp.StoragePoolSpec{Name: "l", Type: "lvm", SourceName: "vg0", SourceDevices: []string{"/dev/sdb"}})
	if !strings.Contains(lvm, "<pool type='logical'>") || !strings.Contains(lvm, "<name>vg0</name>") || !strings.Contains(lvm, "<device path='/dev/sdb'/>") || !strings.Contains(lvm, "<path>/dev/vg0</path>") {
		t.Errorf("lvm pool:\n%s", lvm)
	}
	zfs := renderPoolXML(vp.StoragePoolSpec{Name: "z", Type: "zfs", SourceName: "tank/vms"})
	if !strings.Contains(zfs, "<pool type='zfs'>") || !strings.Contains(zfs, "<name>tank/vms</name>") {
		t.Errorf("zfs pool:\n%s", zfs)
	}
	// A network without a bridge name lets libvirt pick one (no name collisions).
	n := renderNetworkXML(vp.NetworkSpec{Name: "unihv-proof-123-a", Type: "nat"})
	if strings.Contains(n, "<bridge name=") || !strings.Contains(n, "<forward mode='nat'/>") || !strings.Contains(n, "<dhcp>") {
		t.Errorf("nat network:\n%s", n)
	}
	var ln libvirtNet
	applyNetworkXML(&ln, `<network><name>x</name><forward mode='route'/><bridge name='virbr7'/><ip address='10.5.0.1' netmask='255.255.254.0'><dhcp><range start='10.5.0.9' end='10.5.1.9'/></dhcp></ip></network>`)
	if ln.Mode != "route" || ln.Bridge != "virbr7" || ln.CIDR != "10.5.0.0/23" || ln.DHCPStart != "10.5.0.9" || ln.DHCPEnd != "10.5.1.9" {
		t.Errorf("applyNetworkXML: %+v", ln)
	}
}

// TestUnit_SimProviderRefusesLiveOnlyFeatures: the sim-backed provider advertises
// none of the new capabilities and every new entry point returns ErrUnsupported —
// even when the capability bits are forced on.
func TestUnit_SimProviderRefusesLiveOnlyFeatures(t *testing.T) {
	ctx := context.Background()
	if FullCaps&(liveExtraCaps|vp.CapHostMigrate) != 0 {
		t.Fatalf("the sim capability set advertises live-only features: %v", (FullCaps & (liveExtraCaps | vp.CapHostMigrate)).ExtStrings())
	}
	if LiveCaps.Has(vp.CapHostMigrate) || LiveCaps.Has(vp.CapMigrate) {
		t.Fatal("LiveCaps must not advertise migration: it is not validated end to end")
	}
	for _, p := range []*Provider{New("sim"), New("sim-forced", WithCaps(LiveCaps|vp.CapHostMigrate))} {
		vms, _ := p.ListVMs(ctx, vp.ListOptions{})
		id := vms[0].ID
		hosts, _ := p.ListHosts(ctx)
		checks := map[string]error{}
		_, checks["SerialConsole"] = p.SerialConsole(ctx, id)
		_, checks["CreateStoragePool"] = p.CreateStoragePool(ctx, vp.StoragePoolSpec{Name: "x", Type: "dir", TargetPath: "/x"})
		_, checks["DeleteStoragePool"] = p.DeleteStoragePool(ctx, "x", false)
		_, checks["SetStoragePoolActive"] = p.SetStoragePoolActive(ctx, "x", true)
		_, checks["CreateNetworkWithOptions"] = p.CreateNetworkWithOptions(ctx, vp.NetworkSpec{Name: "x"}, vp.NetworkOptions{})
		_, checks["ListDHCPLeases"] = p.ListDHCPLeases(ctx, "x")
		_, checks["ListDHCPReservations"] = p.ListDHCPReservations(ctx, "x")
		checks["ReserveDHCPHost"] = p.ReserveDHCPHost(ctx, "x", vp.DHCPHost{})
		checks["ReleaseDHCPHost"] = p.ReleaseDHCPHost(ctx, "x", "y")
		_, checks["ListFirewallFilters"] = p.ListFirewallFilters(ctx)
		checks["SetFirewallFilter"] = p.SetFirewallFilter(ctx, vp.FirewallFilter{Name: "x"})
		checks["DeleteFirewallFilter"] = p.DeleteFirewallFilter(ctx, "x")
		_, checks["BackupVM"] = p.BackupVM(ctx, id, vp.BackupRequest{Checkpoint: "c"})
		_, checks["ListCheckpoints"] = p.ListCheckpoints(ctx, id)
		checks["DeleteCheckpoint"] = p.DeleteCheckpoint(ctx, id, "c")
		_, checks["CheckMigration"] = p.CheckMigration(ctx, id, "qemu+tls://h/system", vp.HostMigrateOptions{})
		_, checks["MigrateToHost"] = p.MigrateToHost(ctx, id, "qemu+tls://h/system", vp.HostMigrateOptions{})
		_, checks["ImportImage"] = p.ImportImage(ctx, vp.ImageImportSpec{Name: "x"}, strings.NewReader("x"))
		_, checks["HostDetails"] = p.HostDetails(ctx, hosts[0].ID)
		_, checks["HardwareCapabilities"] = p.HardwareCapabilities(ctx, hosts[0].ID, "")
		_, checks["ListHostDevices"] = p.ListHostDevices(ctx, hosts[0].ID, "pci")
		_, _, checks["ExportDisk"] = p.ExportDisk(ctx, id, "vda", vp.DiskRaw)
		_, checks["SnapshotEx"] = p.SnapshotEx(ctx, id, vp.SnapshotRequest{Name: "s"})
		_, checks["ConsolidateDisks"] = p.ConsolidateDisks(ctx, id)
		for name, err := range checks {
			if !errors.Is(err, vp.ErrUnsupported) {
				t.Errorf("%s on %s: expected ErrUnsupported, got %v", name, p.ID(), err)
			}
		}
	}
	// Every advertised bit has a wire token.
	tokens := strings.Join(LiveCaps.ExtStrings(), " ")
	for _, tok := range []string{"serial_console", "storage_pool_write", "network_ipam", "firewall", "incremental_backup", "image_import",
		"host_details", "host_devices", "disk_export", "snapshot_advanced", "hardware_options", "disk_encryption", "device_passthrough"} {
		if !strings.Contains(tokens, tok) {
			t.Errorf("LiveCaps lacks the %q token", tok)
		}
	}
	if strings.Contains(tokens, "host_migrate") {
		t.Error("host_migrate must not be advertised")
	}
	if got := (vp.CapHostMigrate).ExtStrings(); len(got) != 1 || got[0] != "host_migrate" {
		t.Errorf("CapHostMigrate token: %v", got)
	}
	// The sim still honours the new spec fields in its own model (no error).
	sim := New("sim2")
	task, err := sim.CreateVM(ctx, vp.VMSpec{Name: "s", VCPUs: 1, MemoryMB: 64, Disks: []vp.DiskSpec{{CapacityGB: 1, Bus: "scsi"}},
		Hardware: &vp.HardwareSpec{RNG: true}})
	if err != nil {
		t.Fatalf("sim CreateVM with hardware options: %v", err)
	}
	if d, _ := sim.GetVM(ctx, task.EntityID); d.Disks[0].Bus != "scsi" || d.Disks[0].Label != "sdd" || d.Hardware == nil || !d.Hardware.RNG {
		t.Errorf("sim model: %+v %+v", d.Disks, d.Hardware)
	}
	if _, err := sim.CreateVM(ctx, vp.VMSpec{Name: "bad", VCPUs: 1, MemoryMB: 64, Disks: []vp.DiskSpec{{CapacityGB: 1, Bus: "floppy"}}}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("sim CreateVM with a bad bus must be ErrInvalidSpec, got %v", err)
	}
}
