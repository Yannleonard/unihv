// live_reconfig.go: device attach/detach with the full disk/NIC option set,
// REAL reconfigure (disks, NICs, labels in domain <metadata>, firmware, CPU, boot
// order, autostart), and the password-protected graphical console ticket.
package kvm

import (
	"encoding/xml"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// isRunning reports whether the domain has a live qemu process.
func isRunning(l *libvirt.Libvirt, dom libvirt.Domain) bool {
	st, _, err := l.DomainGetState(dom, 0)
	if err != nil {
		return false
	}
	switch libvirtState(st) {
	case domRunning, domBlocked, domPaused, domPMSuspended:
		return true
	}
	return false
}

// modifyFlags returns the device-modify flags for the domain's state: the
// persistent config always, plus the live instance when there is one.
func (b *liveBackend) modifyFlags(l *libvirt.Libvirt, dom libvirt.Domain) uint32 {
	if b.virtType == "test" {
		// libvirt's test driver only implements the LIVE half of device changes.
		return uint32(libvirt.DomainDeviceModifyLive)
	}
	if isRunning(l, dom) {
		return uint32(libvirt.DomainDeviceModifyLive | libvirt.DomainDeviceModifyConfig)
	}
	return uint32(libvirt.DomainDeviceModifyConfig)
}

// domainModel parses a domain's XML into the libvirt model (devices + hardware).
func (b *liveBackend) domainModel(l *libvirt.Libvirt, dom libvirt.Domain, flags libvirt.DomainXMLFlags) (*libvirtDomain, string, error) {
	raw, err := l.DomainGetXMLDesc(dom, flags)
	if err != nil {
		b.fail(err)
		return nil, "", mapLibvirtErr(err)
	}
	d := &libvirtDomain{UUID: uuidString(dom.UUID), Name: dom.Name}
	applyDomainXML(d, raw)
	applyDomainHardwareXML(d, raw)
	return d, raw, nil
}

// usedTargets lists every disk/cdrom target dev of a domain XML.
func usedTargets(raw string) map[string]bool {
	var dx domainXML
	used := map[string]bool{}
	if err := xml.Unmarshal([]byte(raw), &dx); err == nil {
		for _, dk := range dx.Devices.Disks {
			used[dk.Target.Dev] = true
		}
	}
	return used
}

func (b *liveBackend) attachDisk(uuid string, spec vp.DiskSpec) error {
	if err := validateDiskSpec(spec); err != nil {
		return err
	}
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	model, raw, err := b.domainModel(l, dom, 0)
	if err != nil {
		return err
	}
	ld := diskFromSpec(spec)
	if ld.Bus == "" {
		ld.Bus = "virtio"
	}
	if dc, _ := b.domCapsFor(machineOf(model)); dc != nil && len(dc.DiskBuses) > 0 && !contains(dc.DiskBuses, ld.Bus) {
		return invalid("disk bus %q is not offered by this host (offered: %s)", ld.Bus, strings.Join(dc.DiskBuses, ", "))
	}
	used := usedTargets(raw)
	if ld.Bus == "nvme" {
		n := 0
		for used[nvmeTarget(n)] {
			n++
		}
		ld.Target = nvmeTarget(n)
	} else {
		ld.Target = nextTarget(diskTargetPrefix(ld.Bus), used)
	}
	undo, err := b.materializeDisk(dom.Name, &ld)
	if err != nil {
		return err
	}
	if ld.Source == "" {
		return invalid("a disk needs a size or an existing source")
	}
	if ld.Bus == "scsi" && !strings.Contains(raw, "model='virtio-scsi'") {
		ctl := "<controller type='scsi' model='virtio-scsi'/>"
		if err := l.DomainAttachDeviceFlags(dom, ctl, b.modifyFlags(l, dom)); err != nil {
			undo()
			b.fail(err)
			return mapLibvirtErr(err)
		}
	}
	if err := l.DomainAttachDeviceFlags(dom, renderDiskXML(ld, ""), b.modifyFlags(l, dom)); err != nil {
		undo()
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

func (b *liveBackend) detachDisk(uuid, diskID string) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	dk, found := b.findDisk(l, dom, diskID)
	if !found {
		return vp.ErrNotFound
	}
	live := isRunning(l, dom)
	if err := l.DomainDetachDeviceFlags(dom, renderDiskXML(dk.full, ""), b.modifyFlags(l, dom)); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	if live {
		return b.waitUnplugged(l, dom, "disk "+dk.target, func() bool {
			_, still := b.findDisk(l, dom, dk.target)
			return !still
		})
	}
	return nil
}

// unplugTimeout is how long a hot-unplug may take before it is reported pending.
var unplugTimeout = 8 * time.Second

// waitUnplugged waits for a hot-unplugged device to leave the RUNNING domain. A
// PCI(e) unplug is only a REQUEST to the guest: until its OS releases the device
// it is still attached, and reporting the detach as done would be false.
func (b *liveBackend) waitUnplugged(l *libvirt.Libvirt, dom libvirt.Domain, what string, gone func() bool) error {
	deadline := time.Now().Add(unplugTimeout)
	for {
		if gone() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: the unplug of %s is pending: the guest has not released the device yet (it is already removed from the VM's saved configuration and will disappear when the guest acknowledges it, or at the next power cycle)", vp.ErrConflict, what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (b *liveBackend) attachNIC(uuid string, spec vp.NICSpec) error {
	if err := validateNICSpec(spec); err != nil {
		return err
	}
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	if err := l.DomainAttachDeviceFlags(dom, renderNICXML(b.resolveNICNetwork(nicFromSpec(spec)), ""), b.modifyFlags(l, dom)); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

func (b *liveBackend) detachNIC(uuid, nicID string) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	nic, found := b.findNIC(l, dom, nicID)
	if !found {
		return vp.ErrNotFound
	}
	// libvirt matches the interface to remove by MAC + type; the rest is ignored.
	x := nic.full
	x.Bandwidth, x.FilterRef, x.BootOrder = nil, "", 0
	live := isRunning(l, dom)
	if err := l.DomainDetachDeviceFlags(dom, renderNICXML(x, ""), b.modifyFlags(l, dom)); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	if live && nic.mac != "" {
		return b.waitUnplugged(l, dom, "NIC "+nic.mac, func() bool {
			_, still := b.findNIC(l, dom, nic.mac)
			return !still
		})
	}
	return nil
}

// liveDisk / liveNIC are the resolved device coordinates of a domain device.
type liveDisk struct {
	target, driver, source string
	full                   libvirtDisk
}
type liveNIC struct {
	network, model, mac string
	full                libvirtNIC
}

// findDisk locates a disk on the domain by the normalized device id (uuid-target,
// as surfaced by GetVM/normalizeDomain), or by bare target dev, or by source path.
func (b *liveBackend) findDisk(l *libvirt.Libvirt, dom libvirt.Domain, diskID string) (liveDisk, bool) {
	model, _, err := b.domainModel(l, dom, 0)
	if err != nil {
		return liveDisk{}, false
	}
	uuid := uuidString(dom.UUID)
	for _, dk := range model.Disks {
		if diskID == uuid+"-"+dk.Target || diskID == dk.Target || (dk.Source != "" && diskID == dk.Source) {
			driver := dk.Driver
			if driver == "" {
				driver = "qcow2"
			}
			return liveDisk{target: dk.Target, driver: driver, source: dk.Source, full: dk}, true
		}
	}
	return liveDisk{}, false
}

// findNIC locates a NIC by normalized id (uuid-nic<index>), by MAC, or by network.
func (b *liveBackend) findNIC(l *libvirt.Libvirt, dom libvirt.Domain, nicID string) (liveNIC, bool) {
	model, _, err := b.domainModel(l, dom, 0)
	if err != nil {
		return liveNIC{}, false
	}
	uuid := uuidString(dom.UUID)
	for i, n := range model.NICs {
		if nicID == fmt.Sprintf("%s-nic%d", uuid, i) || (n.MAC != "" && strings.EqualFold(nicID, n.MAC)) || (n.Network != "" && nicID == n.Network) {
			return liveNIC{network: n.Network, model: n.Model, mac: n.MAC, full: n}, true
		}
	}
	return liveNIC{}, false
}

// --- labels in domain <metadata> ---

// setLabels replaces the persisted label set of a domain (DomainSetMetadata on
// the UniHV labels element; an empty set removes the element).
func (b *liveBackend) setLabels(l *libvirt.Libvirt, dom libvirt.Domain, labels map[string]string) error {
	meta := libvirt.OptString{}
	if x := renderLabelsXML(labels, false); x != "" {
		meta = libvirt.OptString{x}
	}
	impacts := []libvirt.DomainModificationImpact{libvirt.DomainAffectConfig}
	if isRunning(l, dom) {
		impacts = append(impacts, libvirt.DomainAffectLive)
	}
	for _, impact := range impacts {
		if err := l.DomainSetMetadata(dom, int32(libvirt.DomainMetadataElement), meta,
			libvirt.OptString{"unihvl"}, libvirt.OptString{unihvLabelsNS}, impact); err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
	}
	return nil
}

// --- definition edits on a stopped domain ---

var (
	cpuElRe      = regexp.MustCompile(`(?s)[ \t]*<cpu(\s[^>]*)?(/>|>.*?</cpu>)\n?`)
	vcpuElRe     = regexp.MustCompile(`(?s)<vcpu[^>]*>\s*\d+\s*</vcpu>`)
	osBootRe     = regexp.MustCompile(`[ \t]*<boot dev='[^']*'/>\n?`)
	devBootRe    = regexp.MustCompile(`[ \t]*<boot order='[^']*'/>\n?`)
	bootMenuRe   = regexp.MustCompile(`[ \t]*<bootmenu[^>]*/>\n?`)
	osOpenRe     = regexp.MustCompile(`<os(\s[^>]*)?>`)
	osTypeRe     = regexp.MustCompile(`(?s)(<type[^>]*>[^<]*</type>\n?)`)
	loaderRe     = regexp.MustCompile(`(?s)[ \t]*<loader[^>]*(/>|>.*?</loader>)\n?`)
	nvramRe      = regexp.MustCompile(`(?s)[ \t]*<nvram[^>]*(/>|>.*?</nvram>)\n?`)
	osFirmwareRe = regexp.MustCompile(`(?s)[ \t]*<firmware>.*?</firmware>\n?`)
	smmRe        = regexp.MustCompile(`[ \t]*<smm[^>]*/>\n?`)
)

// definitionEdit is a set of changes to a STOPPED domain's persistent XML.
type definitionEdit struct {
	firmware  *vp.Firmware
	cpu       *vp.CPUSpec
	bootOrder []string
	bootMenu  *bool
}

func (e definitionEdit) empty() bool {
	return e.firmware == nil && e.cpu == nil && len(e.bootOrder) == 0 && e.bootMenu == nil
}

// editDefinitionXML applies e to an inactive domain XML dump and returns the new
// XML. model is the parsed current definition.
func editDefinitionXML(raw string, model *libvirtDomain, e definitionEdit) (string, error) {
	out := raw
	if e.cpu != nil {
		tmp := *model
		c := *e.cpu
		tmp.CPU = &c
		vcpuMax := model.VCPUs
		if model.HW != nil && model.HW.MaxVCPUs > vcpuMax {
			vcpuMax = model.HW.MaxVCPUs
		}
		if n := cpuTopologyVCPUs(&c); n > 0 {
			if model.HW != nil && model.HW.MaxVCPUs > 0 && model.HW.MaxVCPUs != n {
				return "", invalid("the new CPU topology (%d vCPUs) does not match the vCPU hot-add maximum (%d)", n, model.HW.MaxVCPUs)
			}
			vcpuMax = n
			if !vcpuElRe.MatchString(out) {
				return "", fmt.Errorf("kvm: domain XML has no <vcpu> element")
			}
			out = vcpuElRe.ReplaceAllLiteralString(out, fmt.Sprintf("<vcpu placement='static'>%d</vcpu>", n))
		}
		el := renderCPUEl(&tmp, model.MemoryKB, vcpuMax)
		if cpuElRe.MatchString(out) {
			out = cpuElRe.ReplaceAllLiteralString(out, el)
		} else if el != "" {
			i := strings.Index(out, "</vcpu>\n")
			if i < 0 {
				return "", fmt.Errorf("kvm: domain XML has no <vcpu> element")
			}
			i += len("</vcpu>\n")
			out = out[:i] + el + out[i:]
		}
	}
	osStart := strings.Index(out, "<os")
	osEnd := strings.Index(out, "</os>")
	if (e.firmware != nil || len(e.bootOrder) > 0 || e.bootMenu != nil) && (osStart < 0 || osEnd < osStart) {
		return "", fmt.Errorf("kvm: domain XML has no <os> element")
	}
	if e.firmware != nil || len(e.bootOrder) > 0 || e.bootMenu != nil {
		osXML := out[osStart : osEnd+len("</os>")]
		if e.firmware != nil {
			osXML = loaderRe.ReplaceAllString(osXML, "")
			osXML = nvramRe.ReplaceAllString(osXML, "")
			osXML = osFirmwareRe.ReplaceAllString(osXML, "")
			open := "<os>"
			if *e.firmware == vp.FirmwareUEFI {
				open = "<os firmware='efi'>"
			}
			osXML = osOpenRe.ReplaceAllLiteralString(osXML, open)
		}
		if len(e.bootOrder) > 0 {
			osXML = osBootRe.ReplaceAllString(osXML, "")
			els := ""
			for _, dev := range e.bootOrder {
				els += fmt.Sprintf("    <boot dev='%s'/>\n", xmlEscape(strings.ToLower(dev)))
			}
			if !osTypeRe.MatchString(osXML) {
				return "", fmt.Errorf("kvm: domain XML has no <os><type>")
			}
			osXML = osTypeRe.ReplaceAllString(osXML, "${1}"+els)
		}
		if e.bootMenu != nil {
			osXML = bootMenuRe.ReplaceAllString(osXML, "")
			val := "no"
			if *e.bootMenu {
				val = "yes"
			}
			osXML = strings.Replace(osXML, "</os>", "  <bootmenu enable='"+val+"'/>\n  </os>", 1)
		}
		out = out[:osStart] + osXML + out[osEnd+len("</os>"):]
		if len(e.bootOrder) > 0 {
			// A device class order and per-device orders are mutually exclusive.
			out = devBootRe.ReplaceAllString(out, "")
		}
		if e.firmware != nil && *e.firmware != vp.FirmwareUEFI {
			out = smmRe.ReplaceAllString(out, "")
		}
	}
	return out, nil
}

// reconfigureEx applies the parts of a VMReconfigureSpec the core seam does not
// cover. Every part either takes effect on libvirt or returns an error.
func (b *liveBackend) reconfigureEx(uuid string, spec vp.VMReconfigureSpec) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	edit := definitionEdit{firmware: spec.Firmware, cpu: spec.CPU, bootOrder: spec.BootOrder, bootMenu: spec.BootMenu}
	if !edit.empty() {
		if err := validateBootOrder(spec.BootOrder); err != nil {
			return err
		}
		if spec.Firmware != nil && *spec.Firmware != vp.FirmwareBIOS && *spec.Firmware != vp.FirmwareUEFI {
			return invalid("unknown firmware %q (bios, uefi)", *spec.Firmware)
		}
		if isRunning(l, dom) {
			return fmt.Errorf("%w: firmware, CPU topology/model and boot order can only be changed while the VM is stopped", vp.ErrConflict)
		}
		// SECURE keeps the console password in the re-defined XML.
		model, raw, err := b.domainModel(l, dom, libvirt.DomainXMLInactive|libvirt.DomainXMLSecure)
		if err != nil {
			return err
		}
		model.VirtType = b.virtType
		if spec.CPU != nil {
			probe := *model
			probe.CPU = spec.CPU
			probe.Disks = nil
			if err := b.checkAgainstCaps(&probe); err != nil {
				return err
			}
		}
		edited, err := editDefinitionXML(raw, model, edit)
		if err != nil {
			return err
		}
		if _, err := l.DomainDefineXML(edited); err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
	}
	if spec.Autostart != nil {
		v := int32(0)
		if *spec.Autostart {
			v = 1
		}
		if err := l.DomainSetAutostart(dom, v); err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
	}
	for _, dk := range spec.AddDisks {
		if dk.SourcePath == "" && dk.CapacityGB <= 0 {
			return invalid("a disk needs a size or an existing source")
		}
		if err := b.attachDisk(uuid, dk); err != nil {
			return err
		}
	}
	for _, n := range spec.AddNICs {
		if err := b.attachNIC(uuid, n); err != nil {
			return err
		}
	}
	if spec.Labels != nil || len(spec.RemoveLabels) > 0 {
		model, _, err := b.domainModel(l, dom, libvirt.DomainXMLInactive)
		if err != nil {
			return err
		}
		labels := map[string]string{}
		for k, v := range model.Labels {
			labels[k] = v
		}
		for k, v := range spec.Labels {
			if strings.TrimSpace(k) == "" {
				return invalid("a label needs a key")
			}
			labels[k] = v
		}
		for _, k := range spec.RemoveLabels {
			delete(labels, k)
		}
		if err := b.setLabels(l, dom, labels); err != nil {
			return err
		}
	}
	return nil
}

// --- graphical console ---

// graphicsXML is the subset of <domain><devices><graphics> we read.
type graphicsXML struct {
	Devices struct {
		Graphics []struct {
			Type     string `xml:"type,attr"`    // vnc|spice
			Port     string `xml:"port,attr"`    // numeric, or -1 if autoport not yet assigned
			TLSPort  string `xml:"tlsPort,attr"` // spice TLS port
			Listen   string `xml:"listen,attr"`  // legacy listen addr attr
			Passwd   string `xml:"passwd,attr"`  // console password, if set
			ListenEl []struct {
				Type    string `xml:"type,attr"`
				Address string `xml:"address,attr"`
			} `xml:"listen"`
		} `xml:"graphics"`
	} `xml:"devices"`
}

var (
	graphicsElRe     = regexp.MustCompile(`(?s)<graphics\s[^>]*?(/>|>.*?</graphics>)`)
	graphicsPasswdRe = regexp.MustCompile(`\s+passwd(ValidTo)?='[^']*'`)
)

// consoleTicketTTL is how long a console ticket stays valid for NEW connections
// (UNIHV_KVM_CONSOLE_TICKET_TTL seconds; 0 disables tickets: the VM's own console
// password is returned instead).
func consoleTicketTTL() time.Duration {
	if v := os.Getenv("UNIHV_KVM_CONSOLE_TICKET_TTL"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 5 * time.Minute
}

// issueConsoleTicket sets a fresh random password with an expiry on the RUNNING
// domain's graphics device (DomainUpdateDeviceFlags, live only) and returns it.
func (b *liveBackend) issueConsoleTicket(l *libvirt.Libvirt, dom libvirt.Domain, raw, gtype string, ttl time.Duration) (string, error) {
	var el string
	for _, m := range graphicsElRe.FindAllString(raw, -1) {
		if strings.Contains(m, "type='"+gtype+"'") {
			el = m
			break
		}
	}
	if el == "" {
		return "", fmt.Errorf("no %s graphics element", gtype)
	}
	pw, err := randomPassword(8)
	if err != nil {
		return "", err
	}
	el = graphicsPasswdRe.ReplaceAllString(el, "")
	valid := time.Now().UTC().Add(ttl).Format("2006-01-02T15:04:05")
	el = strings.Replace(el, "<graphics ", fmt.Sprintf("<graphics passwd='%s' passwdValidTo='%s' ", pw, valid), 1)
	if err := l.DomainUpdateDeviceFlags(dom, el, libvirt.DomainDeviceModifyLive); err != nil {
		return "", err
	}
	return pw, nil
}

// console resolves a domain's graphical console endpoint from its live domain XML
// <graphics> element. It prefers VNC, then SPICE. On a running domain the returned
// password is a short-lived ticket; otherwise it is the VM's console password.
func (b *liveBackend) console(uuid string) (*vp.ConsoleEndpoint, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		return nil, vp.ErrNotFound
	}
	// VIR_DOMAIN_XML_SECURE surfaces the (otherwise redacted) <graphics passwd>.
	raw, err := l.DomainGetXMLDesc(dom, libvirt.DomainXMLSecure)
	if err != nil {
		// Fall back to the non-secure dump if the connection is unprivileged.
		raw, err = l.DomainGetXMLDesc(dom, 0)
		if err != nil {
			b.fail(err)
			return nil, mapLibvirtErr(err)
		}
	}
	var gx graphicsXML
	if err := xml.Unmarshal([]byte(raw), &gx); err != nil {
		return nil, vp.ErrUnsupported
	}
	if len(gx.Devices.Graphics) == 0 {
		// No <graphics> device -> no graphical console on this domain.
		return nil, vp.ErrUnsupported
	}
	// Prefer a VNC graphics device, else fall back to the first one.
	g := gx.Devices.Graphics[0]
	for _, cand := range gx.Devices.Graphics {
		if strings.EqualFold(cand.Type, "vnc") {
			g = cand
			break
		}
	}
	kind := vp.ConsoleVNC
	if strings.EqualFold(g.Type, "spice") {
		kind = vp.ConsoleSPICE
	}
	host := g.Listen
	if host == "" {
		for _, le := range g.ListenEl {
			if le.Address != "" {
				host = le.Address
				break
			}
		}
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		// libvirt listens on all interfaces. Surface a host that is actually
		// REACHABLE by the console bridge: the libvirt RPC endpoint we connected on,
		// then libvirt's hostname, then loopback.
		host = endpointHost(b.endpoint)
		if host == "" {
			b.mu.RLock()
			host = b.nodeID
			b.mu.RUnlock()
		}
		if host == "" {
			host = "127.0.0.1"
		}
	}
	ep := &vp.ConsoleEndpoint{
		Kind:     kind,
		Host:     host,
		Port:     atoiSafe(g.Port),
		TLSPort:  atoiSafe(g.TLSPort),
		Password: g.Passwd,
	}
	if ttl := consoleTicketTTL(); ttl > 0 && isRunning(l, dom) {
		// A driver that cannot update the graphics device keeps the static password.
		if pw, terr := b.issueConsoleTicket(l, dom, raw, strings.ToLower(g.Type), ttl); terr == nil {
			ep.Password = pw
		}
	}
	return ep, nil
}
