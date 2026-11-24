// live_host.go: host hardware details, the domain capabilities (which machine
// types / CPU models / buses the host accepts) and the host device inventory
// (PCI / USB / mediated devices, with IOMMU groups) for passthrough.
package kvm

import (
	"encoding/xml"
	"fmt"
	"sort"
	"strings"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// liveExtraCaps are the feature-completion capability bits the live backend
// fulfils. CapHostMigrate is deliberately absent (see LiveCaps).
const liveExtraCaps = vp.CapSerialConsole | vp.CapStoragePoolWrite | vp.CapNetworkIPAM | vp.CapFirewall |
	vp.CapIncrementalBackup | vp.CapImageImport | vp.CapHostDetails | vp.CapHostDevices | vp.CapDiskExport |
	vp.CapSnapshotAdvanced | vp.CapHardwareOptions | vp.CapDiskEncryption | vp.CapDevicePassthrough

// domCaps is the parsed subset of libvirt's <domainCapabilities>.
type domCaps struct {
	raw       string
	Domain    string
	Machine   string
	MaxVCPUs  int
	Firmwares []string
	Secure    bool
	CPUModes  []string
	CPUModels []string
	DiskBuses []string
	Graphics  []string
	Video     []string
	Hostdev   []string
	TPMModels []string
}

type domCapsXML struct {
	Domain  string `xml:"domain"`
	Machine string `xml:"machine"`
	VCPU    struct {
		Max int `xml:"max,attr"`
	} `xml:"vcpu"`
	OS struct {
		Enums  []enumXML `xml:"enum"`
		Loader struct {
			Enums []enumXML `xml:"enum"`
		} `xml:"loader"`
	} `xml:"os"`
	CPU struct {
		Modes []struct {
			Name      string `xml:"name,attr"`
			Supported string `xml:"supported,attr"`
			Models    []struct {
				Usable string `xml:"usable,attr"`
				Name   string `xml:",chardata"`
			} `xml:"model"`
		} `xml:"mode"`
	} `xml:"cpu"`
	Devices struct {
		Disk     devCapXML `xml:"disk"`
		Graphics devCapXML `xml:"graphics"`
		Video    devCapXML `xml:"video"`
		Hostdev  devCapXML `xml:"hostdev"`
		TPM      devCapXML `xml:"tpm"`
	} `xml:"devices"`
}

type enumXML struct {
	Name   string   `xml:"name,attr"`
	Values []string `xml:"value"`
}

type devCapXML struct {
	Supported string    `xml:"supported,attr"`
	Enums     []enumXML `xml:"enum"`
}

func (d devCapXML) enum(name string) []string {
	if strings.EqualFold(d.Supported, "no") {
		return nil
	}
	for _, e := range d.Enums {
		if e.Name == name {
			return e.Values
		}
	}
	return nil
}

func parseDomCaps(raw string) (*domCaps, error) {
	var x domCapsXML
	if err := xml.Unmarshal([]byte(raw), &x); err != nil {
		return nil, err
	}
	dc := &domCaps{raw: raw, Domain: x.Domain, Machine: x.Machine, MaxVCPUs: x.VCPU.Max}
	for _, e := range x.OS.Enums {
		if e.Name == "firmware" {
			dc.Firmwares = e.Values
		}
	}
	for _, e := range x.OS.Loader.Enums {
		if e.Name == "secure" {
			for _, v := range e.Values {
				if v == "yes" {
					dc.Secure = true
				}
			}
		}
	}
	for _, m := range x.CPU.Modes {
		if !strings.EqualFold(m.Supported, "yes") {
			continue
		}
		dc.CPUModes = append(dc.CPUModes, m.Name)
		if m.Name == "custom" {
			for _, mod := range m.Models {
				if !strings.EqualFold(mod.Usable, "no") {
					dc.CPUModels = append(dc.CPUModels, strings.TrimSpace(mod.Name))
				}
			}
		}
	}
	dc.DiskBuses = x.Devices.Disk.enum("bus")
	dc.Graphics = x.Devices.Graphics.enum("type")
	dc.Video = x.Devices.Video.enum("modelType")
	dc.Hostdev = x.Devices.Hostdev.enum("subsysType")
	dc.TPMModels = x.Devices.TPM.enum("model")
	return dc, nil
}

// domCapsFor returns the host's capabilities for a machine type ("" = default),
// cached per machine. It returns (nil, nil) when the driver has none to offer
// (libvirt's test driver).
func (b *liveBackend) domCapsFor(machine string) (*domCaps, error) {
	if b.virtType == "test" {
		return nil, nil
	}
	b.capsMu.Lock()
	defer b.capsMu.Unlock()
	if dc, ok := b.capsCache[machine]; ok {
		return dc, nil
	}
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	var m libvirt.OptString
	if machine != "" {
		m = libvirt.OptString{machine}
	}
	raw, err := l.ConnectGetDomainCapabilities(nil, libvirt.OptString{"x86_64"}, m, libvirt.OptString{b.virtType}, 0)
	if err != nil {
		if isTransportError(err) {
			b.fail(err)
			return nil, b.connErr()
		}
		var le libvirt.Error
		if errorAs(err, &le) && libvirt.ErrorNumber(le.Code) == libvirt.ErrNoSupport {
			b.capsCache[machine] = nil
			return nil, nil
		}
		return nil, mapLibvirtErr(err)
	}
	dc, err := parseDomCaps(raw)
	if err != nil {
		return nil, fmt.Errorf("kvm: parse domain capabilities: %w", err)
	}
	b.capsCache[machine] = dc
	return dc, nil
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// checkAgainstCaps refuses, with a precise message, hardware choices the host does
// not offer. It is a no-op when the driver publishes no capabilities.
func (b *liveBackend) checkAgainstCaps(d *libvirtDomain) error {
	dc, err := b.domCapsFor(machineOf(d))
	if err != nil {
		return err
	}
	if dc == nil {
		return nil
	}
	for _, dk := range d.Disks {
		bus := diskBuses[strings.ToLower(dk.Bus)]
		if bus == "" {
			bus = "virtio"
		}
		if len(dc.DiskBuses) > 0 && !contains(dc.DiskBuses, bus) {
			return invalid("disk bus %q is not offered by this host for machine %s (offered: %s)", bus, dc.Machine, strings.Join(dc.DiskBuses, ", "))
		}
	}
	if d.HW != nil {
		if g := strings.ToLower(d.HW.Graphics); g != "" && g != "none" && len(dc.Graphics) > 0 && !contains(dc.Graphics, g) {
			return invalid("graphics type %q is not offered by this host (offered: %s)", g, strings.Join(dc.Graphics, ", "))
		}
		if v := strings.ToLower(d.HW.VideoModel); v != "" && len(dc.Video) > 0 && !contains(dc.Video, v) {
			return invalid("video model %q is not offered by this host (offered: %s)", v, strings.Join(dc.Video, ", "))
		}
		if d.HW.MaxVCPUs > dc.MaxVCPUs && dc.MaxVCPUs > 0 {
			return invalid("this host allows at most %d vCPUs per VM", dc.MaxVCPUs)
		}
	}
	if c := d.CPU; c != nil {
		switch m := strings.ToLower(strings.TrimSpace(c.Model)); m {
		case "":
		case "host-passthrough", "host-model", "maximum":
			if len(dc.CPUModes) > 0 && !contains(dc.CPUModes, m) {
				return invalid("CPU mode %q is not supported by this host (%s; supported: %s)", m, dc.Domain, strings.Join(dc.CPUModes, ", "))
			}
		default:
			if len(dc.CPUModels) > 0 && !contains(dc.CPUModels, strings.TrimSpace(c.Model)) {
				return invalid("CPU model %q is not usable on this host", c.Model)
			}
		}
	}
	if d.SecureBoot && !dc.Secure {
		return invalid("this host offers no Secure Boot capable firmware for machine %s", dc.Machine)
	}
	return nil
}

// hardwareCapabilities builds the normalized capability view for the UI.
func (b *liveBackend) hardwareCapabilities(machine string) (*vp.HardwareCapabilities, error) {
	lm := ""
	switch strings.ToLower(machine) {
	case "", "q35":
		lm = "q35"
	case "i440fx", "pc":
		lm = "pc"
	default:
		lm = machine
	}
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	out := &vp.HardwareCapabilities{VirtType: b.virtType, NICModels: []string{"virtio", "e1000e", "e1000", "rtl8139"}}
	if raw, err := l.ConnectGetCapabilities(); err == nil {
		var hc hostCapsXML
		if xml.Unmarshal([]byte(raw), &hc) == nil {
			seen := map[string]bool{}
			for _, g := range hc.Guests {
				if g.OSType != "hvm" || g.Arch.Name != "x86_64" {
					continue
				}
				for _, m := range g.Arch.Machines {
					name := strings.TrimSpace(m.Name)
					if name != "" && !seen[name] {
						seen[name] = true
						out.MachineTypes = append(out.MachineTypes, name)
					}
				}
			}
			sort.Strings(out.MachineTypes)
		}
	}
	dc, err := b.domCapsFor(lm)
	if err != nil {
		return nil, err
	}
	if dc == nil {
		return nil, fmt.Errorf("%w: this libvirt driver publishes no domain capabilities", vp.ErrUnsupported)
	}
	out.MachineType = dc.Machine
	out.MaxVCPUs = dc.MaxVCPUs
	out.CPUModes = dc.CPUModes
	out.CPUModels = dc.CPUModels
	out.DiskBuses = dc.DiskBuses
	out.GraphicsTypes = dc.Graphics
	out.VideoModels = dc.Video
	out.HostdevTypes = dc.Hostdev
	out.TPMModels = dc.TPMModels
	out.Firmwares = append([]string{"bios"}, dc.Firmwares...)
	for i, f := range out.Firmwares {
		if f == "efi" {
			out.Firmwares[i] = "uefi"
		}
	}
	out.SecureBoot = dc.Secure
	out.Raw = dc.raw
	return out, nil
}

// hostDetails gathers the node's hardware view from ConnectGetCapabilities,
// NodeGetInfo, NodeGetFreeMemory / NodeGetCellsFreeMemory and the pool/network
// inventory. Nothing is estimated: a figure libvirt does not report stays zero.
func (b *liveBackend) hostDetails() (*vp.HostDetails, error) {
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	b.mu.RLock()
	hd := &vp.HostDetails{HostID: b.nodeID, Hostname: b.nodeID, LibraryVersion: strings.TrimPrefix(b.ver, "libvirt-"), Virtualization: b.virtType}
	note := b.virtNote
	b.mu.RUnlock()
	if note != "" {
		hd.Notes = append(hd.Notes, note)
	}
	_, memKiB, cpus, mhz, _, sockets, cores, threads, err := l.NodeGetInfo()
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	hd.CPUs, hd.CPUMHz, hd.MemoryMB = int(cpus), int(mhz), int64(memKiB)/1024
	hd.Sockets, hd.CoresPerSocket, hd.ThreadsPerCore = int(sockets), int(cores), int(threads)
	if free, err := l.NodeGetFreeMemory(); err == nil {
		hd.FreeMemoryMB = int64(free >> 20)
	}
	if v, err := l.ConnectGetVersion(); err == nil {
		hd.HypervisorVersion = formatLibVersion(v)
	}
	raw, err := l.ConnectGetCapabilities()
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	var hc hostCapsXML
	if err := xml.Unmarshal([]byte(raw), &hc); err != nil {
		return nil, fmt.Errorf("kvm: parse host capabilities: %w", err)
	}
	hd.Arch, hd.CPUModel, hd.CPUVendor = hc.Host.CPU.Arch, hc.Host.CPU.Model, hc.Host.CPU.Vendor
	for _, f := range hc.Host.CPU.Features {
		hd.CPUFeatures = append(hd.CPUFeatures, f.Name)
	}
	if t := hc.Host.CPU.Topology; t.Sockets > 0 {
		hd.Sockets, hd.CoresPerSocket, hd.ThreadsPerCore = t.Sockets, t.Cores, t.Threads
	}
	cells := hc.Host.Topology.Cells
	var freeByCell []uint64
	if len(cells) > 0 {
		freeByCell, _ = l.NodeGetCellsFreeMemory(0, int32(len(cells)))
	}
	pages := map[int64]*vp.HostHugePages{}
	for i, c := range cells {
		cell := vp.HostNUMACell{ID: c.ID, MemoryMB: toKiB(c.Memory.Value, c.Memory.Unit) / 1024}
		for _, cpu := range c.CPUs {
			cell.CPUs = append(cell.CPUs, cpu.ID)
		}
		if i < len(freeByCell) {
			cell.FreeMB = int64(freeByCell[i] >> 20)
		}
		hd.NUMA = append(hd.NUMA, cell)
		for _, pg := range c.Pages {
			size := toKiB(pg.Size, pg.Unit)
			if size <= 4 {
				continue // base pages are not huge pages
			}
			if pages[size] == nil {
				pages[size] = &vp.HostHugePages{SizeKB: size}
			}
			pages[size].Total += pg.Count
			// Free count per cell: NodeGetFreePages (best effort).
			if free, ferr := l.NodeGetFreePages([]uint32{uint32(size)}, int32(c.ID), 1, 0); ferr == nil && len(free) > 0 {
				pages[size].Free += int64(free[0])
			}
		}
	}
	sizes := make([]int64, 0, len(pages))
	for s := range pages {
		sizes = append(sizes, s)
	}
	sort.Slice(sizes, func(i, j int) bool { return sizes[i] < sizes[j] })
	for _, s := range sizes {
		hd.HugePages = append(hd.HugePages, *pages[s])
	}
	pools, err := b.listPoolsE()
	if err != nil {
		return nil, err
	}
	hd.StoragePools = len(pools)
	for _, p := range pools {
		hd.StorageCapacityGB += float64(p.CapBytes) / bytesPerGB
		hd.StorageFreeGB += float64(p.AvailBytes) / bytesPerGB
	}
	nets, err := b.listNetsE()
	if err != nil {
		return nil, err
	}
	hd.Networks = len(nets)
	return hd, nil
}

// nodeDeviceXML is the subset of a node device XML read for passthrough.
type nodeDeviceXML struct {
	Name   string `xml:"name"`
	Driver struct {
		Name string `xml:"name"`
	} `xml:"driver"`
	Caps []struct {
		Type     string `xml:"type,attr"`
		Domain   string `xml:"domain"`
		Bus      string `xml:"bus"`
		Slot     string `xml:"slot"`
		Function string `xml:"function"`
		Device   string `xml:"device"`
		Product  struct {
			ID   string `xml:"id,attr"`
			Name string `xml:",chardata"`
		} `xml:"product"`
		Vendor struct {
			ID   string `xml:"id,attr"`
			Name string `xml:",chardata"`
		} `xml:"vendor"`
		IOMMUGroup *struct {
			Number int `xml:"number,attr"`
		} `xml:"iommuGroup"`
		Sub []struct {
			Type      string `xml:"type,attr"`
			Addresses []struct {
				Bus string `xml:"bus,attr"`
			} `xml:"address"`
			Types []struct {
				ID string `xml:"id,attr"`
			} `xml:"type"`
		} `xml:"capability"`
		// mdev
		MdevType struct {
			ID string `xml:"id,attr"`
		} `xml:"type"`
		UUID string `xml:"uuid"`
	} `xml:"capability"`
}

// parseNodeDevice turns one node device XML into a HostDevice (ok=false for
// device classes that cannot be passed through).
func parseNodeDevice(raw string) (vp.HostDevice, bool) {
	var x nodeDeviceXML
	if err := xml.Unmarshal([]byte(raw), &x); err != nil || len(x.Caps) == 0 {
		return vp.HostDevice{}, false
	}
	c := x.Caps[0]
	hd := vp.HostDevice{ID: x.Name, Driver: x.Driver.Name, IOMMUGroup: -1,
		VendorID: c.Vendor.ID, ProductID: c.Product.ID,
		Vendor: strings.TrimSpace(c.Vendor.Name), Product: strings.TrimSpace(c.Product.Name)}
	if c.IOMMUGroup != nil {
		hd.IOMMUGroup = c.IOMMUGroup.Number
	}
	switch c.Type {
	case "pci":
		hd.Kind = "pci"
		hd.Address = fmt.Sprintf("%04x:%02x:%02x.%x", atoiAny(c.Domain), atoiAny(c.Bus), atoiAny(c.Slot), atoiAny(c.Function))
		for _, s := range c.Sub {
			switch s.Type {
			case "virt_functions":
				hd.SRIOVVirtualFunctions = len(s.Addresses)
			case "phys_function":
				hd.IsVirtualFunction = true
			case "mdev_types":
				for _, t := range s.Types {
					hd.MdevTypes = append(hd.MdevTypes, t.ID)
				}
			}
		}
	case "usb_device":
		hd.Kind = "usb"
		hd.Address = fmt.Sprintf("%d.%d", atoiAny(c.Bus), atoiAny(c.Device))
	case "mdev":
		hd.Kind = "mdev"
		hd.Address = c.UUID
		if c.MdevType.ID != "" {
			hd.MdevTypes = []string{c.MdevType.ID}
		}
	default:
		return vp.HostDevice{}, false
	}
	return hd, true
}

// atoiAny parses a decimal or 0x-prefixed integer (0 on error).
func atoiAny(s string) int {
	s = strings.TrimSpace(s)
	var n int
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		_, _ = fmt.Sscanf(s[2:], "%x", &n)
		return n
	}
	_, _ = fmt.Sscanf(s, "%d", &n)
	return n
}

// listHostDevices lists the node devices of a kind (pci | usb | mdev | "" = all)
// via NodeListDevices + NodeDeviceGetXMLDesc.
func (b *liveBackend) listHostDevices(kind string) ([]vp.HostDevice, error) {
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	capNames := map[string]string{"pci": "pci", "usb": "usb_device", "mdev": "mdev"}
	var want []string
	switch kind {
	case "":
		want = []string{"pci", "usb_device", "mdev"}
	default:
		c, ok := capNames[strings.ToLower(kind)]
		if !ok {
			return nil, invalid("unknown host device kind %q (pci, usb, mdev)", kind)
		}
		want = []string{c}
	}
	out := []vp.HostDevice{}
	for _, c := range want {
		names, err := l.NodeListDevices(libvirt.OptString{c}, 4096, 0)
		if err != nil {
			if isTransportError(err) {
				b.fail(err)
				return nil, b.connErr()
			}
			// A device class the host has no support for is simply empty when the
			// caller asked for everything; an explicit request reports the refusal.
			if kind == "" {
				continue
			}
			return nil, mapLibvirtErr(err)
		}
		sort.Strings(names)
		for _, name := range names {
			raw, err := l.NodeDeviceGetXMLDesc(name, 0)
			if err != nil {
				continue // unplugged between the two calls
			}
			if hd, ok := parseNodeDevice(raw); ok {
				out = append(out, hd)
			}
		}
	}
	return out, nil
}
