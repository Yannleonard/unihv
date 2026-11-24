// live_media.go: CD-ROM media (mount / eject), plain network create and volume
// create — the small extBackend operations that depend on the machine type or the
// pool type.
package kvm

import (
	"encoding/xml"
	"fmt"
	"strings"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// cdromSlot is the domain's first CD-ROM drive (or where to add one).
type cdromSlot struct {
	target, bus string
	exists      bool
}

// cdromSlotOf finds the domain's first CD-ROM. When there is none it proposes a
// free target on the machine's CD-ROM bus (SATA on q35, IDE on i440fx).
func (b *liveBackend) cdromSlotOf(l *libvirt.Libvirt, dom libvirt.Domain) (cdromSlot, error) {
	raw, err := l.DomainGetXMLDesc(dom, 0)
	if err != nil {
		b.fail(err)
		return cdromSlot{}, mapLibvirtErr(err)
	}
	var dx struct {
		OS struct {
			Type struct {
				Machine string `xml:"machine,attr"`
			} `xml:"type"`
		} `xml:"os"`
		Devices struct {
			Disks []struct {
				Device string `xml:"device,attr"`
				Target struct {
					Dev string `xml:"dev,attr"`
					Bus string `xml:"bus,attr"`
				} `xml:"target"`
			} `xml:"disk"`
		} `xml:"devices"`
	}
	if err := xml.Unmarshal([]byte(raw), &dx); err != nil {
		return cdromSlot{}, fmt.Errorf("kvm: parse domain XML: %w", err)
	}
	used := map[string]bool{}
	for _, dk := range dx.Devices.Disks {
		if dk.Device == "cdrom" {
			return cdromSlot{target: dk.Target.Dev, bus: dk.Target.Bus, exists: true}, nil
		}
		used[dk.Target.Dev] = true
	}
	bus, prefix := cdromBus(dx.OS.Type.Machine)
	return cdromSlot{target: nextTarget(prefix, used), bus: bus}, nil
}

// renderCDROMDeviceXML builds a <disk device='cdrom'> element. An empty isoPath
// renders an EMPTY cdrom (no <source>), which is exactly an eject when used with
// update-device.
func renderCDROMDeviceXML(target, bus, isoPath string) string {
	if target == "" {
		target = "sda"
	}
	if bus == "" {
		bus = "sata"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "<disk type='file' device='cdrom'>\n")
	fmt.Fprintf(&sb, "  <driver name='qemu' type='raw'/>\n")
	if isoPath != "" {
		fmt.Fprintf(&sb, "  <source file='%s'/>\n", xmlEscape(isoPath))
	}
	fmt.Fprintf(&sb, "  <target dev='%s' bus='%s'/>\n", xmlEscape(target), xmlEscape(bus))
	fmt.Fprintf(&sb, "  <readonly/>\n")
	fmt.Fprintf(&sb, "</disk>\n")
	return sb.String()
}

// mountISO inserts media into the domain's EXISTING cdrom via update-device. If the
// domain has no cdrom yet, one is attached carrying the media.
func (b *liveBackend) mountISO(uuid, isoPath string) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	slot, err := b.cdromSlotOf(l, dom)
	if err != nil {
		return err
	}
	xmlDesc := renderCDROMDeviceXML(slot.target, slot.bus, isoPath)
	flags := b.modifyFlags(l, dom)
	if !slot.exists {
		err = l.DomainAttachDeviceFlags(dom, xmlDesc, flags)
	} else {
		// Update-device swaps the media inside the existing cdrom (no reboot).
		err = l.DomainUpdateDeviceFlags(dom, xmlDesc, libvirt.DomainDeviceModifyFlags(flags))
	}
	if err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

// unmountISO ejects the media from the domain's cdrom (update-device with an empty
// <source>), leaving the empty cdrom in place.
func (b *liveBackend) unmountISO(uuid string) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	slot, err := b.cdromSlotOf(l, dom)
	if err != nil {
		return err
	}
	if !slot.exists {
		return vp.ErrNotFound
	}
	if err := l.DomainUpdateDeviceFlags(dom, renderCDROMDeviceXML(slot.target, slot.bus, ""), libvirt.DomainDeviceModifyFlags(b.modifyFlags(l, dom))); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

// createNetwork is the plain (no options) network create of NetworkWriter.
func (b *liveBackend) createNetwork(spec vp.NetworkSpec) error {
	return b.createNetworkOpts(spec, vp.NetworkOptions{})
}

// createVolume provisions a volume: qcow2 (default) or raw in a file-backed pool,
// a raw volume in a block / network pool (LVM, RBD, ZFS...).
func (b *liveBackend) createVolume(spec vp.VolumeSpec) error {
	pool, err := b.poolHandle(spec.StorageID)
	if err != nil {
		return err
	}
	l, err := b.lv()
	if err != nil {
		return err
	}
	sizeBytes := uint64(spec.CapacityGB * bytesPerGB)
	var xmlDesc string
	if isFilePoolType(b.poolType(l, pool)) {
		format := "qcow2"
		switch spec.Format {
		case vp.DiskRaw:
			format = "raw"
		case "", vp.DiskQcow2:
		default:
			return invalid("a KVM volume is qcow2 or raw, not %q", spec.Format)
		}
		xmlDesc = renderVolumeXML(spec.Name, format, sizeBytes)
	} else {
		if spec.Format != "" && spec.Format != vp.DiskRaw {
			return invalid("pool %q holds raw block volumes: %q is not possible there", pool.Name, spec.Format)
		}
		xmlDesc = renderRawVolumeXML(spec.Name, sizeBytes)
	}
	if _, err := l.StorageVolCreateXML(pool, xmlDesc, 0); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

// isVolumePath reports whether a host path is a volume of one of libvirt's pools.
func (b *liveBackend) isVolumePath(path string) bool {
	l, err := b.lv()
	if err != nil {
		return false
	}
	_, err = l.StorageVolLookupByPath(path)
	return err == nil
}
