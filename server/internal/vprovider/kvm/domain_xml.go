// domain_xml.go renders a libvirtDomain to libvirt <domain> XML (define/create)
// and reads the advanced hardware options back from a domain XML dump. Every
// user-supplied string goes through xmlEscape; every enumerated option is checked
// against a closed list first (validateDomainSpec), so a typo is a clear
// ErrInvalidSpec instead of a libvirt parse error.
package kvm

import (
	"encoding/xml"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// --- closed option lists ---

var (
	diskBuses      = map[string]string{"": "virtio", "virtio": "virtio", "scsi": "scsi", "virtio-scsi": "scsi", "sata": "sata", "ide": "ide", "usb": "usb", "nvme": "nvme"}
	diskCacheModes = map[string]bool{"": true, "none": true, "writeback": true, "writethrough": true, "directsync": true, "unsafe": true, "default": true}
	diskIOModes    = map[string]bool{"": true, "native": true, "threads": true, "io_uring": true}
	nicModels      = map[string]bool{"": true, "virtio": true, "e1000": true, "e1000e": true, "rtl8139": true, "vmxnet3": true, "ne2k_pci": true, "pcnet": true, "igb": true}
	nicSourceTypes = map[string]bool{"": true, "network": true, "bridge": true, "direct": true, "hostdev": true}
	directModes    = map[string]bool{"": true, "bridge": true, "vepa": true, "private": true, "passthrough": true}
	videoModels    = map[string]bool{"": true, "virtio": true, "qxl": true, "vga": true, "cirrus": true, "bochs": true, "ramfb": true, "none": true}
	graphicsTypes  = map[string]bool{"": true, "vnc": true, "spice": true, "none": true}
	soundModels    = map[string]bool{"": true, "ich9": true, "ich6": true, "ac97": true, "usb": true, "hda": true}
	watchdogModels = map[string]bool{"": true, "i6300esb": true, "ib700": true, "itco": true, "diag288": true}
	watchdogActs   = map[string]bool{"": true, "reset": true, "poweroff": true, "shutdown": true, "pause": true, "none": true, "dump": true, "inject-nmi": true}
	bootDevs       = map[string]bool{"hd": true, "cdrom": true, "network": true, "fd": true}
	numaModes      = map[string]bool{"": true, "strict": true, "preferred": true, "interleave": true, "restrictive": true}

	cpuSetRe  = regexp.MustCompile(`^\^?[0-9]+(-[0-9]+)?(,\^?[0-9]+(-[0-9]+)?)*$`)
	pciAddrRe = regexp.MustCompile(`^([0-9a-fA-F]{4}):([0-9a-fA-F]{2}):([0-9a-fA-F]{2})\.([0-7])$`)
	hexIDRe   = regexp.MustCompile(`^(0x)?[0-9a-fA-F]{1,4}$`)
	uuidRe    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	nameRe    = regexp.MustCompile(`^[A-Za-z0-9_.:+-]+$`)
)

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", vp.ErrInvalidSpec, fmt.Sprintf(format, a...))
}

// machineOf returns the libvirt machine type for a domain ("q35" by default).
func machineOf(d *libvirtDomain) string {
	m := ""
	if d.HW != nil {
		m = strings.ToLower(strings.TrimSpace(d.HW.MachineType))
	}
	switch m {
	case "", "q35":
		return "q35"
	case "i440fx", "pc":
		return "pc"
	default:
		return m // an explicit versioned machine (pc-q35-8.2, ...)
	}
}

func isQ35(machine string) bool { return strings.Contains(machine, "q35") }

// cdromBus returns the bus + target prefix for CD-ROM drives: SATA on q35, IDE on
// i440fx (which has no SATA controller).
func cdromBus(machine string) (bus, prefix string) {
	if isQ35(machine) {
		return "sata", "sd"
	}
	return "ide", "hd"
}

// diskTargetPrefix maps a normalized bus to the guest device-name prefix.
func diskTargetPrefix(bus string) string {
	switch bus {
	case "scsi", "sata", "usb":
		return "sd"
	case "ide":
		return "hd"
	default:
		return "vd"
	}
}

// nextTarget returns the first free "<prefix>a".."<prefix>z" target.
func nextTarget(prefix string, used map[string]bool) string {
	for c := 'a'; c <= 'z'; c++ {
		t := prefix + string(c)
		if !used[t] {
			return t
		}
	}
	return prefix + "z"
}

// nvmeTarget returns the libvirt target name of the n-th NVMe disk.
func nvmeTarget(n int) string { return "nvme" + strconv.Itoa(n) + "n1" }

// assignDiskTargets gives every disk without a target a free one for its bus,
// keeping clear of the three CD-ROM slots the domain reserves.
func assignDiskTargets(d *libvirtDomain) {
	machine := machineOf(d)
	_, cdPrefix := cdromBus(machine)
	used := map[string]bool{cdPrefix + "a": true, cdPrefix + "b": true, cdPrefix + "c": true}
	nvme := 0
	for _, dk := range d.Disks {
		if dk.Target != "" {
			used[dk.Target] = true
		}
	}
	for i := range d.Disks {
		dk := &d.Disks[i]
		dk.Bus = diskBuses[strings.ToLower(dk.Bus)]
		if dk.Bus == "" {
			dk.Bus = "virtio"
		}
		if dk.Target != "" {
			continue
		}
		if dk.Bus == "nvme" {
			for used[nvmeTarget(nvme)] {
				nvme++
			}
			dk.Target = nvmeTarget(nvme)
		} else {
			dk.Target = nextTarget(diskTargetPrefix(dk.Bus), used)
		}
		used[dk.Target] = true
	}
}

// validateDiskSpec checks the enumerated disk options.
func validateDiskSpec(dk vp.DiskSpec) error {
	if _, ok := diskBuses[strings.ToLower(dk.Bus)]; !ok {
		return invalid("unknown disk bus %q (virtio, scsi, sata, ide, usb, nvme)", dk.Bus)
	}
	if !diskCacheModes[strings.ToLower(dk.Cache)] {
		return invalid("unknown disk cache mode %q (none, writeback, writethrough, directsync, unsafe)", dk.Cache)
	}
	if !diskIOModes[strings.ToLower(dk.IOMode)] {
		return invalid("unknown disk I/O mode %q (native, threads, io_uring)", dk.IOMode)
	}
	if strings.EqualFold(dk.IOMode, "native") && !(strings.EqualFold(dk.Cache, "none") || strings.EqualFold(dk.Cache, "directsync")) {
		return invalid("disk I/O mode native needs cache none or directsync")
	}
	if dk.BootOrder < 0 {
		return invalid("disk boot order must be positive")
	}
	if dk.Encryption != nil {
		if dk.Encryption.Passphrase == "" {
			return invalid("disk encryption needs a passphrase")
		}
		if dk.SourcePath != "" {
			return invalid("disk encryption applies to a NEW disk, not to an existing image (%s)", dk.SourcePath)
		}
	}
	return nil
}

// validateNICSpec checks the enumerated NIC options.
func validateNICSpec(n vp.NICSpec) error {
	st := strings.ToLower(n.SourceType)
	if !nicSourceTypes[st] {
		return invalid("unknown NIC source type %q (network, bridge, direct, hostdev)", n.SourceType)
	}
	if !nicModels[strings.ToLower(n.Model)] {
		return invalid("unknown NIC model %q (virtio, e1000e, e1000, rtl8139, vmxnet3)", n.Model)
	}
	if !directModes[strings.ToLower(n.DirectMode)] {
		return invalid("unknown macvtap mode %q (bridge, vepa, private, passthrough)", n.DirectMode)
	}
	if st == "hostdev" {
		if !pciAddrRe.MatchString(n.HostDevice) {
			return invalid("NIC source hostdev needs the PCI address of the virtual function (dddd:bb:ss.f), got %q", n.HostDevice)
		}
	} else if strings.TrimSpace(n.NetworkID) == "" {
		return invalid("NIC needs a network / bridge / host interface (networkId)")
	}
	if n.MAC != "" {
		if _, err := net.ParseMAC(n.MAC); err != nil {
			return invalid("bad MAC address %q", n.MAC)
		}
	}
	if n.VLAN < 0 || n.VLAN > 4094 {
		return invalid("VLAN tag %d out of range (1-4094)", n.VLAN)
	}
	for _, t := range n.TrunkVLANs {
		if t < 1 || t > 4094 {
			return invalid("trunk VLAN tag %d out of range (1-4094)", t)
		}
	}
	if (n.VLAN > 0 || len(n.TrunkVLANs) > 0) && st == "direct" {
		return invalid("a VLAN tag is not supported on a direct (macvtap) NIC; attach it to a VLAN sub-interface of the host instead")
	}
	if b := n.Bandwidth; b != nil {
		for _, v := range []int64{b.InboundAverageKBps, b.InboundPeakKBps, b.InboundBurstKB, b.OutboundAverageKBps, b.OutboundPeakKBps, b.OutboundBurstKB} {
			if v < 0 {
				return invalid("NIC bandwidth values must not be negative")
			}
		}
		if (b.InboundPeakKBps > 0 || b.InboundBurstKB > 0) && b.InboundAverageKBps <= 0 {
			return invalid("NIC inbound peak/burst need an inbound average")
		}
		if (b.OutboundPeakKBps > 0 || b.OutboundBurstKB > 0) && b.OutboundAverageKBps <= 0 {
			return invalid("NIC outbound peak/burst need an outbound average")
		}
		if st == "hostdev" {
			return invalid("bandwidth limits are not supported on a passthrough (hostdev) NIC")
		}
	}
	if n.FilterRef != "" {
		if !nameRe.MatchString(n.FilterRef) {
			return invalid("bad firewall filter name %q", n.FilterRef)
		}
		if st == "hostdev" || st == "direct" {
			return invalid("a firewall filter cannot be bound to a %s NIC", st)
		}
	}
	if n.BootOrder < 0 {
		return invalid("NIC boot order must be positive")
	}
	return nil
}

// validateHostDevice checks one passthrough device.
func validateHostDevice(h vp.HostDeviceSpec) error {
	switch strings.ToLower(h.Type) {
	case "pci":
		if !pciAddrRe.MatchString(h.Address) {
			return invalid("PCI passthrough needs an address dddd:bb:ss.f, got %q", h.Address)
		}
	case "usb":
		if !hexIDRe.MatchString(h.VendorID) || !hexIDRe.MatchString(h.ProductID) {
			return invalid("USB passthrough needs hex vendor and product ids, got %q:%q", h.VendorID, h.ProductID)
		}
	case "mdev":
		if !uuidRe.MatchString(h.MdevUUID) {
			return invalid("mediated device passthrough needs the mdev UUID, got %q", h.MdevUUID)
		}
	default:
		return invalid("unknown host device type %q (pci, usb, mdev)", h.Type)
	}
	return nil
}

// validateHardware checks a HardwareSpec against the VM's vCPU / memory figures.
func validateHardware(hw *vp.HardwareSpec, vcpus int, memMB int64, cpu *vp.CPUSpec) error {
	if hw == nil {
		return nil
	}
	if hw.MemoryBalloonMB < 0 || hw.MemoryBalloonMB > memMB {
		return invalid("memory balloon target (%d MB) must be between 1 and the VM memory (%d MB)", hw.MemoryBalloonMB, memMB)
	}
	if hw.MemoryMaxMB != 0 || hw.MemorySlots != 0 {
		if hw.MemoryMaxMB <= memMB {
			return invalid("memory hot-add maximum (%d MB) must exceed the VM memory (%d MB)", hw.MemoryMaxMB, memMB)
		}
		if hw.MemorySlots <= 0 || hw.MemorySlots > 255 {
			return invalid("memory hot-add needs 1-255 slots, got %d", hw.MemorySlots)
		}
	}
	if hw.HugePageSizeKB < 0 {
		return invalid("huge page size must be positive")
	}
	if hw.MaxVCPUs != 0 {
		if hw.MaxVCPUs < vcpus {
			return invalid("vCPU hot-add maximum (%d) is below the vCPU count (%d)", hw.MaxVCPUs, vcpus)
		}
		if n := cpuTopologyVCPUs(cpu); n > 0 && n != hw.MaxVCPUs {
			return invalid("with an explicit CPU topology the vCPU maximum must equal sockets*cores*threads (%d), got %d", n, hw.MaxVCPUs)
		}
	}
	maxV := vcpus
	if hw.MaxVCPUs > maxV {
		maxV = hw.MaxVCPUs
	}
	for _, p := range hw.CPUPinning {
		if p.VCPU < 0 || p.VCPU >= maxV {
			return invalid("CPU pinning refers to vCPU %d but the VM has %d", p.VCPU, maxV)
		}
		if !cpuSetRe.MatchString(p.CPUSet) {
			return invalid("bad host CPU set %q (e.g. 0-3,8)", p.CPUSet)
		}
	}
	if len(hw.NUMA) > 0 {
		var total int64
		for _, c := range hw.NUMA {
			if !cpuSetRe.MatchString(c.CPUs) || c.MemoryMB <= 0 {
				return invalid("NUMA cell needs a vCPU set and a memory size, got %q / %d MB", c.CPUs, c.MemoryMB)
			}
			total += c.MemoryMB
		}
		if total != memMB {
			return invalid("NUMA cells hold %d MB in total but the VM has %d MB", total, memMB)
		}
	}
	if hw.NUMANodeset != "" && !cpuSetRe.MatchString(hw.NUMANodeset) {
		return invalid("bad NUMA nodeset %q", hw.NUMANodeset)
	}
	if !numaModes[strings.ToLower(hw.NUMAMode)] {
		return invalid("unknown NUMA mode %q (strict, preferred, interleave)", hw.NUMAMode)
	}
	if !videoModels[strings.ToLower(hw.VideoModel)] {
		return invalid("unknown video model %q (virtio, qxl, vga, cirrus, bochs, none)", hw.VideoModel)
	}
	if !graphicsTypes[strings.ToLower(hw.Graphics)] {
		return invalid("unknown graphics type %q (vnc, spice, none)", hw.Graphics)
	}
	if !soundModels[strings.ToLower(hw.SoundModel)] {
		return invalid("unknown sound model %q (ich9, ich6, ac97, usb)", hw.SoundModel)
	}
	if !watchdogModels[strings.ToLower(hw.WatchdogModel)] {
		return invalid("unknown watchdog model %q (i6300esb, ib700, itco)", hw.WatchdogModel)
	}
	if !watchdogActs[strings.ToLower(hw.WatchdogAction)] {
		return invalid("unknown watchdog action %q (reset, poweroff, shutdown, pause, none)", hw.WatchdogAction)
	}
	if hw.WatchdogAction != "" && hw.WatchdogModel == "" {
		return invalid("a watchdog action needs a watchdog model")
	}
	if hw.USBRedirChannels < 0 || hw.USBRedirChannels > 4 {
		return invalid("USB redirection channels must be 0-4")
	}
	if hw.USBRedirChannels > 0 && !strings.EqualFold(hw.Graphics, "spice") {
		return invalid("USB redirection needs SPICE graphics")
	}
	if err := validateBootOrder(hw.BootOrder); err != nil {
		return err
	}
	if m := strings.TrimSpace(hw.MachineType); m != "" && !nameRe.MatchString(m) {
		return invalid("bad machine type %q", m)
	}
	for _, h := range hw.HostDevices {
		if err := validateHostDevice(h); err != nil {
			return err
		}
	}
	return nil
}

func validateBootOrder(order []string) error {
	seen := map[string]bool{}
	for _, dev := range order {
		dev = strings.ToLower(dev)
		if !bootDevs[dev] {
			return invalid("unknown boot device %q (hd, cdrom, network, fd)", dev)
		}
		if seen[dev] {
			return invalid("boot device %q listed twice", dev)
		}
		seen[dev] = true
	}
	return nil
}

// validateDomain checks the cross-field rules renderDomainXML relies on.
func validateDomain(d *libvirtDomain) error {
	perDevice := false
	seen := map[int]bool{}
	check := func(o int) error {
		if o == 0 {
			return nil
		}
		if seen[o] {
			return invalid("boot order %d is used by two devices", o)
		}
		seen[o] = true
		perDevice = true
		return nil
	}
	for _, dk := range d.Disks {
		if err := check(dk.BootOrder); err != nil {
			return err
		}
	}
	for _, n := range d.NICs {
		if err := check(n.BootOrder); err != nil {
			return err
		}
	}
	if perDevice && d.HW != nil && len(d.HW.BootOrder) > 0 {
		return invalid("give either a boot device class order or per-device boot orders, not both")
	}
	if d.SecureBoot && !isQ35(machineOf(d)) {
		return invalid("Secure Boot needs the q35 machine type")
	}
	return nil
}

// --- rendering ---

// renderDiskXML builds one <disk device='disk'> element (define and hot-attach).
func renderDiskXML(dk libvirtDisk, indent string) string {
	driver := dk.Driver
	if driver == "" {
		driver = "qcow2"
	}
	bus := diskBuses[strings.ToLower(dk.Bus)]
	if bus == "" {
		bus = "virtio"
	}
	target := dk.Target
	if target == "" {
		target = "vda"
	}
	var sb strings.Builder
	enc := ""
	if dk.Encrypted && dk.SecretUUID != "" {
		enc = fmt.Sprintf("  <encryption format='luks'><secret type='passphrase' uuid='%s'/></encryption>\n", xmlEscape(dk.SecretUUID))
	}
	srcType := dk.SrcType
	if srcType == "" {
		srcType = "file"
	}
	switch srcType {
	case "block":
		fmt.Fprintf(&sb, "<disk type='block' device='disk'>\n")
	case "volume":
		fmt.Fprintf(&sb, "<disk type='volume' device='disk'>\n")
	case "network":
		fmt.Fprintf(&sb, "<disk type='network' device='disk'>\n")
	default:
		fmt.Fprintf(&sb, "<disk type='file' device='disk'>\n")
	}
	fmt.Fprintf(&sb, "  <driver name='qemu' type='%s'", xmlEscape(driver))
	if c := strings.ToLower(dk.Cache); c != "" {
		fmt.Fprintf(&sb, " cache='%s'", xmlEscape(c))
	}
	if io := strings.ToLower(dk.IO); io != "" {
		fmt.Fprintf(&sb, " io='%s'", xmlEscape(io))
	}
	if dk.Discard {
		fmt.Fprintf(&sb, " discard='unmap'")
	}
	fmt.Fprintf(&sb, "/>\n")
	closeSrc := "/>\n"
	if enc != "" {
		closeSrc = ">\n  " + enc + "  </source>\n"
	}
	switch srcType {
	case "block":
		fmt.Fprintf(&sb, "  <source dev='%s'%s", xmlEscape(dk.Source), closeSrc)
	case "volume":
		fmt.Fprintf(&sb, "  <source pool='%s' volume='%s'%s", xmlEscape(dk.Pool), xmlEscape(dk.Source), closeSrc)
	case "network":
		ns, _ := parseNetDiskURL(dk.Source)
		fmt.Fprintf(&sb, "  <source protocol='%s' name='%s'>\n", xmlEscape(ns.protocol), xmlEscape(ns.name))
		for _, h := range ns.hosts {
			if h.port != "" {
				fmt.Fprintf(&sb, "    <host name='%s' port='%s'/>\n", xmlEscape(h.name), xmlEscape(h.port))
			} else {
				fmt.Fprintf(&sb, "    <host name='%s'/>\n", xmlEscape(h.name))
			}
		}
		if enc != "" {
			fmt.Fprintf(&sb, "  %s", enc)
		}
		fmt.Fprintf(&sb, "  </source>\n")
	default:
		fmt.Fprintf(&sb, "  <source file='%s'%s", xmlEscape(dk.Source), closeSrc)
	}
	fmt.Fprintf(&sb, "  <target dev='%s' bus='%s'/>\n", xmlEscape(target), xmlEscape(bus))
	if iot := renderIotuneEl(dk.QoS); iot != "" {
		fmt.Fprintf(&sb, "%s", indentLines(iot, "  "))
	}
	if dk.BootOrder > 0 {
		fmt.Fprintf(&sb, "  <boot order='%d'/>\n", dk.BootOrder)
	}
	fmt.Fprintf(&sb, "</disk>\n")
	return indentLines(sb.String(), indent)
}

// netDiskSource is a parsed network disk URL.
type netDiskSource struct {
	protocol, name string
	hosts          []struct{ name, port string }
}

// parseNetDiskURL parses "rbd://mon1:6789,mon2/pool/image",
// "iscsi://portal:3260/iqn.2024-01.example:target/1" or "nbd://host:10809/export".
func parseNetDiskURL(s string) (netDiskSource, bool) {
	var ns netDiskSource
	i := strings.Index(s, "://")
	if i <= 0 {
		return ns, false
	}
	ns.protocol = strings.ToLower(s[:i])
	switch ns.protocol {
	case "rbd", "iscsi", "nbd", "gluster", "http", "https":
	default:
		return ns, false
	}
	rest := s[i+3:]
	j := strings.Index(rest, "/")
	if j <= 0 || j == len(rest)-1 {
		return ns, false
	}
	ns.name = rest[j+1:]
	for _, h := range strings.Split(rest[:j], ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		name, port := h, ""
		if hn, p, err := net.SplitHostPort(h); err == nil {
			name, port = hn, p
		}
		ns.hosts = append(ns.hosts, struct{ name, port string }{name, port})
	}
	return ns, len(ns.hosts) > 0
}

// diskSourceType classifies a DiskSpec.SourcePath: a /dev node is a block device,
// a <proto>:// URL a network disk, anything else an image file.
func diskSourceType(path string) string {
	switch {
	case strings.HasPrefix(path, "/dev/"):
		return "block"
	case strings.Contains(path, "://"):
		if _, ok := parseNetDiskURL(path); ok {
			return "network"
		}
		return "file"
	default:
		return "file"
	}
}

// pciAddressXML renders a host PCI address as libvirt <address> attributes.
func pciAddressXML(addr string) string {
	m := pciAddrRe.FindStringSubmatch(addr)
	if m == nil {
		return ""
	}
	return fmt.Sprintf("domain='0x%s' bus='0x%s' slot='0x%s' function='0x%s'", strings.ToLower(m[1]), strings.ToLower(m[2]), strings.ToLower(m[3]), m[4])
}

// renderNICXML builds one <interface> element (define and hot-attach).
func renderNICXML(n libvirtNIC, indent string) string {
	st := strings.ToLower(n.SrcType)
	if st == "" {
		st = "network"
	}
	model := strings.ToLower(n.Model)
	if model == "" {
		model = "virtio"
	}
	var sb strings.Builder
	switch st {
	case "bridge":
		fmt.Fprintf(&sb, "<interface type='bridge'>\n  <source bridge='%s'/>\n", xmlEscape(n.Network))
		// A VLAN tag on a host bridge port is an Open vSwitch feature in libvirt (a
		// Linux bridge has no per-port tagging here).
		if n.VLAN > 0 || len(n.Trunk) > 0 {
			fmt.Fprintf(&sb, "  <virtualport type='openvswitch'/>\n")
		}
	case "direct":
		mode := strings.ToLower(n.DirectMode)
		if mode == "" {
			mode = "bridge"
		}
		fmt.Fprintf(&sb, "<interface type='direct'>\n  <source dev='%s' mode='%s'/>\n", xmlEscape(n.Network), xmlEscape(mode))
	case "hostdev":
		fmt.Fprintf(&sb, "<interface type='hostdev' managed='yes'>\n  <source>\n    <address type='pci' %s/>\n  </source>\n", pciAddressXML(n.HostDev))
	default:
		fmt.Fprintf(&sb, "<interface type='network'>\n  <source network='%s'/>\n", xmlEscape(n.Network))
	}
	if n.MAC != "" {
		fmt.Fprintf(&sb, "  <mac address='%s'/>\n", xmlEscape(n.MAC))
	}
	if st != "hostdev" {
		fmt.Fprintf(&sb, "  <model type='%s'/>\n", xmlEscape(model))
	}
	if n.VLAN > 0 || len(n.Trunk) > 0 {
		if len(n.Trunk) > 0 {
			fmt.Fprintf(&sb, "  <vlan trunk='yes'>\n")
			if n.VLAN > 0 {
				fmt.Fprintf(&sb, "    <tag id='%d' nativeMode='untagged'/>\n", n.VLAN)
			}
			for _, t := range n.Trunk {
				if t != n.VLAN {
					fmt.Fprintf(&sb, "    <tag id='%d'/>\n", t)
				}
			}
		} else {
			fmt.Fprintf(&sb, "  <vlan>\n    <tag id='%d'/>\n", n.VLAN)
		}
		fmt.Fprintf(&sb, "  </vlan>\n")
	}
	if bw := n.Bandwidth; bw != nil && (bw.InboundAverageKBps > 0 || bw.OutboundAverageKBps > 0) {
		fmt.Fprintf(&sb, "  <bandwidth>\n")
		dir := func(name string, avg, peak, burst int64) {
			if avg <= 0 {
				return
			}
			fmt.Fprintf(&sb, "    <%s average='%d'", name, avg)
			if peak > 0 {
				fmt.Fprintf(&sb, " peak='%d'", peak)
			}
			if burst > 0 {
				fmt.Fprintf(&sb, " burst='%d'", burst)
			}
			fmt.Fprintf(&sb, "/>\n")
		}
		dir("inbound", bw.InboundAverageKBps, bw.InboundPeakKBps, bw.InboundBurstKB)
		dir("outbound", bw.OutboundAverageKBps, bw.OutboundPeakKBps, bw.OutboundBurstKB)
		fmt.Fprintf(&sb, "  </bandwidth>\n")
	}
	if n.FilterRef != "" {
		fmt.Fprintf(&sb, "  <filterref filter='%s'/>\n", xmlEscape(n.FilterRef))
	}
	if n.BootOrder > 0 {
		fmt.Fprintf(&sb, "  <boot order='%d'/>\n", n.BootOrder)
	}
	fmt.Fprintf(&sb, "</interface>\n")
	return indentLines(sb.String(), indent)
}

// renderHostDevXML builds one passthrough <hostdev> element.
func renderHostDevXML(h vp.HostDeviceSpec, indent string) string {
	var sb strings.Builder
	switch strings.ToLower(h.Type) {
	case "pci":
		fmt.Fprintf(&sb, "<hostdev mode='subsystem' type='pci' managed='yes'>\n  <source>\n    <address %s/>\n  </source>\n</hostdev>\n", pciAddressXML(h.Address))
	case "usb":
		fmt.Fprintf(&sb, "<hostdev mode='subsystem' type='usb' managed='yes'>\n  <source>\n    <vendor id='%s'/>\n    <product id='%s'/>\n  </source>\n</hostdev>\n",
			xmlEscape(hexID(h.VendorID)), xmlEscape(hexID(h.ProductID)))
	case "mdev":
		fmt.Fprintf(&sb, "<hostdev mode='subsystem' type='mdev' managed='no' model='vfio-pci' display='off'>\n  <source>\n    <address uuid='%s'/>\n  </source>\n</hostdev>\n", xmlEscape(strings.ToLower(h.MdevUUID)))
	}
	return indentLines(sb.String(), indent)
}

// hexID normalizes "1d6b" / "0x1D6B" to "0x1d6b".
func hexID(s string) string {
	s = strings.ToLower(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "0x"))
	for len(s) < 4 {
		s = "0" + s
	}
	return "0x" + s
}

// renderCPUEl renders the <cpu> element (mode/model, topology, NUMA cells).
func renderCPUEl(d *libvirtDomain, memKiB int64, vcpuMax int) string {
	c := d.CPU
	var numa []vp.NUMACell
	if d.HW != nil {
		numa = d.HW.NUMA
		// Memory hot-add needs at least one guest NUMA node: give the VM a single
		// cell holding all its vCPUs and memory when none was specified.
		if len(numa) == 0 && d.HW.MemoryMaxMB > 0 {
			cpus := "0"
			if vcpuMax > 1 {
				cpus = "0-" + strconv.Itoa(vcpuMax-1)
			}
			numa = []vp.NUMACell{{CPUs: cpus, MemoryMB: memKiB / 1024}}
		}
	}
	if c == nil && len(numa) == 0 {
		return ""
	}
	mode, model := "", ""
	if c != nil {
		model = strings.TrimSpace(c.Model)
		switch strings.ToLower(model) {
		case "":
			// Default: expose the host CPU. Software emulation (TCG) cannot pass the
			// host CPU through, so it keeps qemu's default model instead.
			if d.VirtType != "qemu" {
				mode = "host-passthrough"
			}
		case "host-passthrough", "host-model", "maximum":
			mode, model = strings.ToLower(model), ""
		default:
			mode = "custom"
		}
	}
	var inner strings.Builder
	if mode == "custom" {
		fmt.Fprintf(&inner, "    <model fallback='allow'>%s</model>\n", xmlEscape(model))
	}
	if c != nil && c.Sockets > 0 && c.CoresPerSocket > 0 && c.ThreadsPerCore > 0 {
		fmt.Fprintf(&inner, "    <topology sockets='%d' cores='%d' threads='%d'/>\n", c.Sockets, c.CoresPerSocket, c.ThreadsPerCore)
	}
	if len(numa) > 0 {
		fmt.Fprintf(&inner, "    <numa>\n")
		for i, cell := range numa {
			fmt.Fprintf(&inner, "      <cell id='%d' cpus='%s' memory='%d' unit='KiB'/>\n", i, xmlEscape(cell.CPUs), cell.MemoryMB*1024)
		}
		fmt.Fprintf(&inner, "    </numa>\n")
	}
	open := "  <cpu"
	switch mode {
	case "custom":
		open += " mode='custom' match='exact' check='partial'"
	case "":
	default:
		open += " mode='" + mode + "'"
	}
	if inner.Len() == 0 {
		if mode == "" {
			return ""
		}
		return open + "/>\n"
	}
	return open + ">\n" + inner.String() + "  </cpu>\n"
}

// renderDomainXML builds the libvirt domain XML for define/create.
//
// Secure-boot OVMF firmware paths (confirmed present on the WSL libvirt host) are
// the constants above (secureBootCodePath / secureBootVarsTemplate).
func renderDomainXML(d *libvirtDomain) string {
	hw := d.HW
	if hw == nil {
		hw = &vp.HardwareSpec{}
	}
	memKiB := d.MemoryKB
	if memKiB <= 0 {
		memKiB = 512 * 1024
	}
	vcpu := d.VCPUs
	if vcpu <= 0 {
		vcpu = 1
	}
	// CPU topology (Lot 4A): when an explicit topology is set, <vcpu> MUST equal
	// sockets*cores*threads or libvirt rejects the domain. Override the flat count.
	topo := cpuTopologyVCPUs(d.CPU)
	vcpuMax := vcpu
	if topo > 0 {
		vcpuMax = topo
		if hw.MaxVCPUs == 0 {
			vcpu = topo
		}
	}
	if hw.MaxVCPUs > vcpuMax {
		vcpuMax = hw.MaxVCPUs
	}
	machine := machineOf(d)
	q35 := isQ35(machine)

	var sb strings.Builder
	virtType := d.VirtType
	if virtType == "" {
		virtType = "kvm"
	}
	fmt.Fprintf(&sb, "<domain type='%s'>\n", xmlEscape(virtType))
	fmt.Fprintf(&sb, "  <name>%s</name>\n", xmlEscape(d.Name))
	// Metadata: the template marker (Lot 4A) and the user labels, both under UniHV's
	// own namespace so they never collide with other tools' metadata.
	if meta := renderUnihvMetadata(d.IsTemplate, d.Labels); meta != "" {
		fmt.Fprintf(&sb, "  <metadata>\n%s  </metadata>\n", indentLines(meta, "    "))
	}
	if hw.MemoryMaxMB > 0 && hw.MemorySlots > 0 {
		fmt.Fprintf(&sb, "  <maxMemory slots='%d' unit='KiB'>%d</maxMemory>\n", hw.MemorySlots, hw.MemoryMaxMB*1024)
	}
	fmt.Fprintf(&sb, "  <memory unit='KiB'>%d</memory>\n", memKiB)
	cur := memKiB
	if hw.MemoryBalloonMB > 0 && hw.MemoryBalloonMB*1024 < memKiB {
		cur = hw.MemoryBalloonMB * 1024
	}
	fmt.Fprintf(&sb, "  <currentMemory unit='KiB'>%d</currentMemory>\n", cur)
	if hw.HugePages {
		if hw.HugePageSizeKB > 0 {
			fmt.Fprintf(&sb, "  <memoryBacking><hugepages><page size='%d' unit='KiB'/></hugepages></memoryBacking>\n", hw.HugePageSizeKB)
		} else {
			fmt.Fprintf(&sb, "  <memoryBacking><hugepages/></memoryBacking>\n")
		}
	}
	if vcpuMax > vcpu {
		fmt.Fprintf(&sb, "  <vcpu placement='static' current='%d'>%d</vcpu>\n", vcpu, vcpuMax)
	} else {
		fmt.Fprintf(&sb, "  <vcpu placement='static'>%d</vcpu>\n", vcpuMax)
	}
	fmt.Fprintf(&sb, "%s", renderCPUEl(d, memKiB, vcpuMax))
	// CPU/memory resource control (Lot 5A) + vCPU pinning share <cputune>.
	cputune := renderCputuneEl(d.Resources, hostCPUMHzForTune)
	if len(hw.CPUPinning) > 0 {
		var pins strings.Builder
		for _, p := range hw.CPUPinning {
			fmt.Fprintf(&pins, "    <vcpupin vcpu='%d' cpuset='%s'/>\n", p.VCPU, xmlEscape(p.CPUSet))
		}
		if cputune == "" {
			cputune = "  <cputune>\n" + pins.String() + "  </cputune>\n"
		} else {
			cputune = strings.Replace(cputune, "  </cputune>\n", pins.String()+"  </cputune>\n", 1)
		}
	}
	fmt.Fprintf(&sb, "%s", cputune)
	if d.Resources != nil {
		fmt.Fprintf(&sb, "%s", renderMemtuneEl(d.Resources))
	}
	if hw.NUMANodeset != "" {
		mode := strings.ToLower(hw.NUMAMode)
		if mode == "" {
			mode = "strict"
		}
		fmt.Fprintf(&sb, "  <numatune><memory mode='%s' nodeset='%s'/></numatune>\n", xmlEscape(mode), xmlEscape(hw.NUMANodeset))
	}

	// <os>: machine type, firmware, boot order. q35 is the default so EVERY VM
	// supports PCIe hot-plug; i440fx is available for legacy guests.
	bootEls := ""
	for _, dev := range hw.BootOrder {
		bootEls += fmt.Sprintf("    <boot dev='%s'/>\n", xmlEscape(strings.ToLower(dev)))
	}
	if hw.BootMenu {
		bootEls += "    <bootmenu enable='yes'/>\n"
	}
	typeEl := fmt.Sprintf("    <type arch='x86_64' machine='%s'>hvm</type>\n", xmlEscape(machine))
	switch {
	case d.SecureBoot:
		// Secure Boot: pin the SECURE-BOOT OVMF firmware explicitly (loader secure='yes'
		// + a per-VM copy of the Microsoft-keys VARS template). firmware='efi' is NOT
		// set here: it asks libvirt to autoselect and conflicts with an explicit loader.
		nvram := secureBootNVRAMPath(d.Name)
		fmt.Fprintf(&sb, "  <os>\n%s", typeEl)
		fmt.Fprintf(&sb, "    <loader readonly='yes' secure='yes' type='pflash'>%s</loader>\n", xmlEscape(secureBootCodePath))
		fmt.Fprintf(&sb, "    <nvram template='%s'>%s</nvram>\n", xmlEscape(secureBootVarsTemplate), xmlEscape(nvram))
		fmt.Fprintf(&sb, "%s  </os>\n", bootEls)
	case d.Firmware == vp.FirmwareUEFI:
		fmt.Fprintf(&sb, "  <os firmware='efi'>\n%s%s  </os>\n", typeEl, bootEls)
	default:
		fmt.Fprintf(&sb, "  <os>\n%s%s  </os>\n", typeEl, bootEls)
	}
	// ACPI/APIC are expected by every modern guest; Secure Boot additionally REQUIRES
	// SMM so the firmware can protect the secure-boot variables.
	if d.SecureBoot {
		fmt.Fprintf(&sb, "  <features><acpi/><apic/><smm state='on'/></features>\n")
	} else {
		fmt.Fprintf(&sb, "  <features><acpi/><apic/></features>\n")
	}
	fmt.Fprintf(&sb, "  <devices>\n")
	if q35 {
		// Spare pcie-root-ports so devices can be HOT-PLUGGED later (CapHotPlug).
		for i := 1; i <= 14; i++ {
			fmt.Fprintf(&sb, "    <controller type='pci' index='%d' model='pcie-root-port'/>\n", i)
		}
	}
	for _, dk := range d.Disks {
		if dk.Source != "" && diskBuses[strings.ToLower(dk.Bus)] == "scsi" {
			fmt.Fprintf(&sb, "    <controller type='scsi' index='0' model='virtio-scsi'/>\n")
			break
		}
	}
	// USB devices (disks, redirection channels, passthrough) get an explicit USB 3
	// controller rather than relying on the driver adding a default one.
	needUSB := hw.USBRedirChannels > 0
	for _, dk := range d.Disks {
		needUSB = needUSB || (dk.Source != "" && diskBuses[strings.ToLower(dk.Bus)] == "usb")
	}
	for _, h := range hw.HostDevices {
		needUSB = needUSB || strings.EqualFold(h.Type, "usb")
	}
	if needUSB {
		fmt.Fprintf(&sb, "    <controller type='usb' index='0' model='qemu-xhci'/>\n")
	}
	// vTPM 2.0 (swtpm) — Windows 11 requires it.
	if d.TPM {
		fmt.Fprintf(&sb, "    <tpm model='tpm-crb'>\n      <backend type='emulator' version='2.0'/>\n    </tpm>\n")
	}
	maxOrder := 0
	for _, dk := range d.Disks {
		if dk.Source == "" {
			continue
		}
		if dk.BootOrder > maxOrder {
			maxOrder = dk.BootOrder
		}
		fmt.Fprintf(&sb, "%s", renderDiskXML(dk, "    "))
	}
	for _, nic := range d.NICs {
		if nic.BootOrder > maxOrder {
			maxOrder = nic.BootOrder
		}
	}
	// CD-ROM: always present so media can be MOUNTED LATER via update-device. A
	// sata/ide cdrom cannot be hot-added, so it exists from creation, empty unless
	// BootISO is set. With BootISO and no explicit class order it is bootable: first
	// when no device has an explicit order, else right after the ordered devices.
	cdBus, cdPrefix := cdromBus(machine)
	cdrom := func(letter, source string, order int) {
		fmt.Fprintf(&sb, "    <disk type='file' device='cdrom'>\n      <driver name='qemu' type='raw'/>\n")
		if source != "" {
			fmt.Fprintf(&sb, "      <source file='%s'/>\n", xmlEscape(source))
		}
		fmt.Fprintf(&sb, "      <target dev='%s%s' bus='%s'/>\n      <readonly/>\n", cdPrefix, letter, cdBus)
		if order > 0 {
			fmt.Fprintf(&sb, "      <boot order='%d'/>\n", order)
		}
		fmt.Fprintf(&sb, "    </disk>\n")
	}
	isoOrder := 0
	if d.BootISO != "" && len(hw.BootOrder) == 0 {
		isoOrder = maxOrder + 1
	}
	cdrom("a", d.BootISO, isoOrder)
	// Cloud-init NoCloud seed / Windows sysprep seed: extra read-only cdroms.
	if d.SeedISO != "" {
		cdrom("b", d.SeedISO, 0)
	}
	if d.SysprepISO != "" {
		cdrom("c", d.SysprepISO, 0)
	}
	for _, nic := range d.NICs {
		if nic.Network == "" && nic.SrcType != "hostdev" {
			continue
		}
		fmt.Fprintf(&sb, "%s", renderNICXML(nic, "    "))
	}
	// Serial console (pty) + the guest-agent channel.
	fmt.Fprintf(&sb, "    <serial type='pty'><target port='0'/></serial>\n")
	fmt.Fprintf(&sb, "    <console type='pty'><target type='serial' port='0'/></console>\n")
	fmt.Fprintf(&sb, "    <channel type='unix'><target type='virtio' name='org.qemu.guest_agent.0'/></channel>\n")
	// Graphical console. It listens on the address the console proxy needs (loopback
	// when libvirt is local, else all interfaces) and is ALWAYS password protected.
	gtype := strings.ToLower(hw.Graphics)
	if gtype == "" {
		gtype = "vnc"
	}
	if gtype != "none" {
		listen := d.VNCListen
		if listen == "" {
			listen = "127.0.0.1"
		}
		passwd := ""
		if d.GraphicsPassword != "" {
			passwd = fmt.Sprintf(" passwd='%s'", xmlEscape(d.GraphicsPassword))
		}
		fmt.Fprintf(&sb, "    <graphics type='%s' port='-1' autoport='yes' listen='%s'%s>\n      <listen type='address' address='%s'/>\n    </graphics>\n",
			gtype, xmlEscape(listen), passwd, xmlEscape(listen))
	}
	video := strings.ToLower(hw.VideoModel)
	if video == "" {
		video = "vga"
		if gtype == "none" {
			video = "none"
		}
	}
	fmt.Fprintf(&sb, "    <video><model type='%s'/></video>\n", xmlEscape(video))
	if m := strings.ToLower(hw.SoundModel); m != "" {
		if m == "hda" {
			m = "ich9"
		}
		fmt.Fprintf(&sb, "    <sound model='%s'/>\n", xmlEscape(m))
	}
	if hw.RNG {
		fmt.Fprintf(&sb, "    <rng model='virtio'><backend model='random'>/dev/urandom</backend></rng>\n")
	}
	if m := strings.ToLower(hw.WatchdogModel); m != "" {
		act := strings.ToLower(hw.WatchdogAction)
		if act == "" {
			act = "reset"
		}
		fmt.Fprintf(&sb, "    <watchdog model='%s' action='%s'/>\n", xmlEscape(m), xmlEscape(act))
	}
	fmt.Fprintf(&sb, "    <memballoon model='virtio'/>\n")
	for i := 0; i < hw.USBRedirChannels; i++ {
		fmt.Fprintf(&sb, "    <redirdev bus='usb' type='spicevmc'/>\n")
	}
	for _, h := range hw.HostDevices {
		fmt.Fprintf(&sb, "%s", renderHostDevXML(h, "    "))
	}
	fmt.Fprintf(&sb, "  </devices>\n")
	fmt.Fprintf(&sb, "</domain>\n")
	return sb.String()
}

// --- UniHV metadata (template marker + labels) ---

// renderUnihvMetadata renders the <unihv:*> metadata children ("" when none).
func renderUnihvMetadata(isTemplate bool, labels map[string]string) string {
	var sb strings.Builder
	if isTemplate {
		fmt.Fprintf(&sb, "<unihv:template xmlns:unihv='%s'>true</unihv:template>\n", xmlEscape(unihvMetadataNS))
	}
	if lx := renderLabelsXML(labels, true); lx != "" {
		sb.WriteString(lx)
	}
	return sb.String()
}

// unihvLabelsNS is the namespace of the <labels> metadata element (separate from
// the template marker so DomainSetMetadata can replace each independently).
const unihvLabelsNS = "https://unihv.gtek.it/metadata/labels/1"

// renderLabelsXML renders the labels element. withNS adds the namespace
// declaration (domain XML); DomainSetMetadata wants the bare element instead.
func renderLabelsXML(labels map[string]string, withNS bool) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k == labelTemplate {
			continue // the template marker has its own element
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	var sb strings.Builder
	if withNS {
		fmt.Fprintf(&sb, "<unihvl:labels xmlns:unihvl='%s'>\n", xmlEscape(unihvLabelsNS))
	} else {
		sb.WriteString("<labels>\n")
	}
	for _, k := range keys {
		fmt.Fprintf(&sb, "  <label key='%s'>%s</label>\n", xmlEscape(k), xmlEscape(labels[k]))
	}
	if withNS {
		sb.WriteString("</unihvl:labels>\n")
	} else {
		sb.WriteString("</labels>\n")
	}
	return sb.String()
}

// --- reading the hardware options back ---

// hwXML is the subset of <domain> read for the advanced hardware options.
type hwXML struct {
	Metadata struct {
		Labels struct {
			Label []struct {
				Key   string `xml:"key,attr"`
				Value string `xml:",chardata"`
			} `xml:"label"`
		} `xml:"labels"`
	} `xml:"metadata"`
	MaxMemory struct {
		Slots int    `xml:"slots,attr"`
		Unit  string `xml:"unit,attr"`
		Value int64  `xml:",chardata"`
	} `xml:"maxMemory"`
	Memory struct {
		Unit  string `xml:"unit,attr"`
		Value int64  `xml:",chardata"`
	} `xml:"memory"`
	CurrentMemory struct {
		Unit  string `xml:"unit,attr"`
		Value int64  `xml:",chardata"`
	} `xml:"currentMemory"`
	MemoryBacking struct {
		HugePages *struct {
			Page []struct {
				Size int64  `xml:"size,attr"`
				Unit string `xml:"unit,attr"`
			} `xml:"page"`
		} `xml:"hugepages"`
	} `xml:"memoryBacking"`
	VCPU struct {
		Current string `xml:"current,attr"`
		Max     int    `xml:",chardata"`
	} `xml:"vcpu"`
	CPUTune struct {
		VCPUPin []struct {
			VCPU   int    `xml:"vcpu,attr"`
			CPUSet string `xml:"cpuset,attr"`
		} `xml:"vcpupin"`
	} `xml:"cputune"`
	NUMATune struct {
		Memory struct {
			Mode    string `xml:"mode,attr"`
			Nodeset string `xml:"nodeset,attr"`
		} `xml:"memory"`
	} `xml:"numatune"`
	CPU struct {
		NUMA struct {
			Cells []struct {
				CPUs   string `xml:"cpus,attr"`
				Memory int64  `xml:"memory,attr"`
				Unit   string `xml:"unit,attr"`
			} `xml:"cell"`
		} `xml:"numa"`
	} `xml:"cpu"`
	OS struct {
		Type struct {
			Machine string `xml:"machine,attr"`
		} `xml:"type"`
		Loader struct {
			Secure string `xml:"secure,attr"`
		} `xml:"loader"`
		Boot []struct {
			Dev string `xml:"dev,attr"`
		} `xml:"boot"`
		BootMenu struct {
			Enable string `xml:"enable,attr"`
		} `xml:"bootmenu"`
	} `xml:"os"`
	Devices struct {
		Disks []struct {
			Type   string `xml:"type,attr"`
			Device string `xml:"device,attr"`
			Driver struct {
				Cache string `xml:"cache,attr"`
				IO    string `xml:"io,attr"`
			} `xml:"driver"`
			Source struct {
				File       string `xml:"file,attr"`
				Dev        string `xml:"dev,attr"`
				Pool       string `xml:"pool,attr"`
				Volume     string `xml:"volume,attr"`
				Protocol   string `xml:"protocol,attr"`
				Name       string `xml:"name,attr"`
				Encryption struct {
					Format string `xml:"format,attr"`
					Secret struct {
						UUID string `xml:"uuid,attr"`
					} `xml:"secret"`
				} `xml:"encryption"`
				Hosts []struct {
					Name string `xml:"name,attr"`
					Port string `xml:"port,attr"`
				} `xml:"host"`
			} `xml:"source"`
			Encryption struct {
				Format string `xml:"format,attr"`
				Secret struct {
					UUID string `xml:"uuid,attr"`
				} `xml:"secret"`
			} `xml:"encryption"`
			Target struct {
				Dev string `xml:"dev,attr"`
				Bus string `xml:"bus,attr"`
			} `xml:"target"`
			Boot struct {
				Order int `xml:"order,attr"`
			} `xml:"boot"`
		} `xml:"disk"`
		Interfaces []struct {
			Type   string `xml:"type,attr"`
			Source struct {
				Dev     string `xml:"dev,attr"`
				Mode    string `xml:"mode,attr"`
				Address struct {
					Domain   string `xml:"domain,attr"`
					Bus      string `xml:"bus,attr"`
					Slot     string `xml:"slot,attr"`
					Function string `xml:"function,attr"`
				} `xml:"address"`
			} `xml:"source"`
			VLAN struct {
				Trunk string `xml:"trunk,attr"`
				Tags  []struct {
					ID         int    `xml:"id,attr"`
					NativeMode string `xml:"nativeMode,attr"`
				} `xml:"tag"`
			} `xml:"vlan"`
			Bandwidth struct {
				Inbound  bwXML `xml:"inbound"`
				Outbound bwXML `xml:"outbound"`
			} `xml:"bandwidth"`
			FilterRef struct {
				Filter string `xml:"filter,attr"`
			} `xml:"filterref"`
			Boot struct {
				Order int `xml:"order,attr"`
			} `xml:"boot"`
		} `xml:"interface"`
		Graphics []struct {
			Type string `xml:"type,attr"`
		} `xml:"graphics"`
		Video []struct {
			Model struct {
				Type string `xml:"type,attr"`
			} `xml:"model"`
		} `xml:"video"`
		Sound []struct {
			Model string `xml:"model,attr"`
		} `xml:"sound"`
		RNG []struct {
			Model string `xml:"model,attr"`
		} `xml:"rng"`
		Watchdog []struct {
			Model  string `xml:"model,attr"`
			Action string `xml:"action,attr"`
		} `xml:"watchdog"`
		RedirDev []struct {
			Bus string `xml:"bus,attr"`
		} `xml:"redirdev"`
		HostDevs []struct {
			Type   string `xml:"type,attr"`
			Source struct {
				Address struct {
					Domain   string `xml:"domain,attr"`
					Bus      string `xml:"bus,attr"`
					Slot     string `xml:"slot,attr"`
					Function string `xml:"function,attr"`
					UUID     string `xml:"uuid,attr"`
				} `xml:"address"`
				Vendor struct {
					ID string `xml:"id,attr"`
				} `xml:"vendor"`
				Product struct {
					ID string `xml:"id,attr"`
				} `xml:"product"`
			} `xml:"source"`
		} `xml:"hostdev"`
	} `xml:"devices"`
}

type bwXML struct {
	Average int64 `xml:"average,attr"`
	Peak    int64 `xml:"peak,attr"`
	Burst   int64 `xml:"burst,attr"`
}

// pciAddrFromXML rebuilds dddd:bb:ss.f from libvirt's 0x-prefixed attributes.
func pciAddrFromXML(domain, bus, slot, function string) string {
	h := func(s string, width int) string {
		s = strings.TrimPrefix(strings.ToLower(s), "0x")
		for len(s) < width {
			s = "0" + s
		}
		return s
	}
	if bus == "" && slot == "" {
		return ""
	}
	return fmt.Sprintf("%s:%s:%s.%s", h(domain, 4), h(bus, 2), h(slot, 2), h(function, 1))
}

// applyDomainHardwareXML enriches a libvirtDomain (already filled by
// applyDomainXML) with the advanced hardware options and the user labels.
func applyDomainHardwareXML(d *libvirtDomain, raw string) {
	var hx hwXML
	if err := xml.Unmarshal([]byte(raw), &hx); err != nil {
		return
	}
	// Labels stored in <metadata>.
	if len(hx.Metadata.Labels.Label) > 0 {
		lbls := map[string]string{}
		for k, v := range d.Labels {
			lbls[k] = v
		}
		for _, l := range hx.Metadata.Labels.Label {
			if l.Key != "" {
				lbls[l.Key] = l.Value
			}
		}
		d.Labels = lbls
	}
	hw := &vp.HardwareSpec{}
	if m := hx.OS.Type.Machine; m != "" {
		switch {
		case isQ35(m):
			hw.MachineType = "q35"
		case strings.HasPrefix(m, "pc"):
			hw.MachineType = "i440fx"
		default:
			hw.MachineType = m
		}
	}
	if strings.EqualFold(hx.OS.Loader.Secure, "yes") {
		d.SecureBoot = true
	}
	memKiB := toKiB(hx.Memory.Value, hx.Memory.Unit)
	if cur := toKiB(hx.CurrentMemory.Value, hx.CurrentMemory.Unit); cur > 0 && cur < memKiB {
		hw.MemoryBalloonMB = cur / 1024
	}
	if hx.MaxMemory.Value > 0 {
		hw.MemoryMaxMB = toKiB(hx.MaxMemory.Value, hx.MaxMemory.Unit) / 1024
		hw.MemorySlots = hx.MaxMemory.Slots
	}
	if hp := hx.MemoryBacking.HugePages; hp != nil {
		hw.HugePages = true
		if len(hp.Page) > 0 {
			hw.HugePageSizeKB = toKiB(hp.Page[0].Size, hp.Page[0].Unit)
		}
	}
	if cur := atoiSafe(hx.VCPU.Current); cur > 0 && hx.VCPU.Max > cur {
		hw.MaxVCPUs = hx.VCPU.Max
	}
	for _, p := range hx.CPUTune.VCPUPin {
		hw.CPUPinning = append(hw.CPUPinning, vp.VCPUPin{VCPU: p.VCPU, CPUSet: p.CPUSet})
	}
	for _, c := range hx.CPU.NUMA.Cells {
		hw.NUMA = append(hw.NUMA, vp.NUMACell{CPUs: c.CPUs, MemoryMB: toKiB(c.Memory, c.Unit) / 1024})
	}
	hw.NUMANodeset = hx.NUMATune.Memory.Nodeset
	if hw.NUMANodeset != "" {
		hw.NUMAMode = hx.NUMATune.Memory.Mode
	}
	for _, b := range hx.OS.Boot {
		if b.Dev != "" {
			hw.BootOrder = append(hw.BootOrder, b.Dev)
		}
	}
	hw.BootMenu = strings.EqualFold(hx.OS.BootMenu.Enable, "yes")
	if len(hx.Devices.Graphics) > 0 {
		hw.Graphics = hx.Devices.Graphics[0].Type
		for _, g := range hx.Devices.Graphics {
			if g.Type == "vnc" {
				hw.Graphics = "vnc"
			}
		}
	} else {
		hw.Graphics = "none"
	}
	if len(hx.Devices.Video) > 0 {
		hw.VideoModel = hx.Devices.Video[0].Model.Type
	}
	if len(hx.Devices.Sound) > 0 {
		hw.SoundModel = hx.Devices.Sound[0].Model
	}
	hw.RNG = len(hx.Devices.RNG) > 0
	// libvirt adds an "itco" watchdog to every q35 domain by itself; report the one
	// that was asked for (any other model), else nothing.
	for _, w := range hx.Devices.Watchdog {
		if w.Model != "itco" || hw.WatchdogModel == "" {
			hw.WatchdogModel, hw.WatchdogAction = w.Model, w.Action
		}
	}
	if len(hx.Devices.Watchdog) == 1 && hx.Devices.Watchdog[0].Model == "itco" && hw.MachineType == "q35" {
		hw.WatchdogModel, hw.WatchdogAction = "", "" // implicit chipset watchdog
	}
	hw.USBRedirChannels = len(hx.Devices.RedirDev)
	for _, h := range hx.Devices.HostDevs {
		a := h.Source.Address
		switch h.Type {
		case "pci":
			hw.HostDevices = append(hw.HostDevices, vp.HostDeviceSpec{Type: "pci", Address: pciAddrFromXML(a.Domain, a.Bus, a.Slot, a.Function)})
		case "usb":
			hw.HostDevices = append(hw.HostDevices, vp.HostDeviceSpec{Type: "usb", VendorID: h.Source.Vendor.ID, ProductID: h.Source.Product.ID})
		case "mdev":
			hw.HostDevices = append(hw.HostDevices, vp.HostDeviceSpec{Type: "mdev", MdevUUID: a.UUID})
		}
	}
	d.HW = hw

	// Disks: same order as applyDomainXML (CD-ROMs / floppies skipped).
	i := 0
	for _, dk := range hx.Devices.Disks {
		if dk.Device == "cdrom" {
			continue
		}
		if i >= len(d.Disks) {
			break
		}
		ld := &d.Disks[i]
		i++
		ld.Bus = dk.Target.Bus
		ld.Cache = dk.Driver.Cache
		ld.IO = dk.Driver.IO
		ld.BootOrder = dk.Boot.Order
		ld.SrcType = dk.Type
		switch dk.Type {
		case "volume":
			ld.Pool, ld.Source = dk.Source.Pool, dk.Source.Volume
		case "network":
			var hosts []string
			for _, h := range dk.Source.Hosts {
				if h.Port != "" {
					hosts = append(hosts, net.JoinHostPort(h.Name, h.Port))
				} else {
					hosts = append(hosts, h.Name)
				}
			}
			ld.Source = dk.Source.Protocol + "://" + strings.Join(hosts, ",") + "/" + dk.Source.Name
		}
		enc := dk.Source.Encryption
		if enc.Format == "" {
			enc = dk.Encryption
		}
		if enc.Format != "" {
			ld.Encrypted = true
			ld.SecretUUID = enc.Secret.UUID
		}
	}
	for j, nic := range hx.Devices.Interfaces {
		if j >= len(d.NICs) {
			break
		}
		ln := &d.NICs[j]
		ln.SrcType = nic.Type
		switch nic.Type {
		case "direct":
			ln.Network, ln.DirectMode = nic.Source.Dev, nic.Source.Mode
		case "hostdev":
			a := nic.Source.Address
			ln.HostDev = pciAddrFromXML(a.Domain, a.Bus, a.Slot, a.Function)
		}
		trunk := strings.EqualFold(nic.VLAN.Trunk, "yes") || len(nic.VLAN.Tags) > 1
		for _, t := range nic.VLAN.Tags {
			if !trunk || t.NativeMode != "" {
				ln.VLAN = t.ID
			}
			if trunk && t.NativeMode == "" {
				ln.Trunk = append(ln.Trunk, t.ID)
			}
		}
		in, out := nic.Bandwidth.Inbound, nic.Bandwidth.Outbound
		if in.Average > 0 || out.Average > 0 {
			ln.Bandwidth = &vp.NICBandwidth{
				InboundAverageKBps: in.Average, InboundPeakKBps: in.Peak, InboundBurstKB: in.Burst,
				OutboundAverageKBps: out.Average, OutboundPeakKBps: out.Peak, OutboundBurstKB: out.Burst,
			}
		}
		ln.FilterRef = nic.FilterRef.Filter
		ln.BootOrder = nic.Boot.Order
	}
}
