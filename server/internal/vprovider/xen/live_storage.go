// live_storage.go implements the storage VOLUME operations of the live XAPI backend
// (vp.StorageProvider): the volumes of a storage repository are its VDIs.
//
//	VDI.get_all_records          -> the VDIs, filtered on their SR
//	VDI.create(record)           -> a new virtual disk on a disk SR
//	VBD.get_all_records          -> who uses a VDI (before a delete)
//	VDI.destroy(vdi)             -> delete a volume nothing is attached to
//
// A volume is identified by its VDI UUID: that is Volume.ID and Volume.Path, and it
// is what VMSpec.BootISO, DiskSpec.SourcePath and MountISO accept (resolveVDI).
//
// ISO media: the VDIs of an SR whose content_type or type is "iso" are ISO images
// (an ISO library, or the host's physical "DVD drives" SR, which is of type udev
// with content_type iso). They are listed with IsISO set.
package xen

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// srHoldsISOs reports whether the VDIs of an SR are CD/DVD media.
func srHoldsISOs(sr *xmlrpcValue) bool {
	return strings.EqualFold(sr.field("content_type").text(), "iso") ||
		strings.EqualFold(sr.field("type").text(), "iso")
}

// internalVDITypes are VDIs XAPI keeps for itself: they are not user volumes.
var internalVDITypes = map[string]bool{
	"suspend": true, "crashdump": true, "metadata": true, "redo_log": true,
	"ha_statefile": true, "rrd": true, "pvs_cache": true, "cbt_metadata": true,
}

// hiddenVDI reports whether a VDI is not a user-facing volume: a snapshot (managed
// through the VM snapshot operations), an unmanaged node of a VHD chain, or one of
// XAPI's internal images.
func hiddenVDI(v *xmlrpcValue) bool {
	if xapiBool(v.field("is_a_snapshot").text()) {
		return true
	}
	if m := v.field("managed"); m != nil && !xapiBool(m.text()) {
		return true
	}
	return internalVDITypes[v.field("type").text()]
}

// vdiFormat returns the on-disk format of a VDI when XAPI states it (sm_config
// vdi_type), raw for an ISO medium, and "" when XAPI does not say.
func vdiFormat(v *xmlrpcValue, iso bool) vp.DiskFormat {
	if iso {
		return vp.DiskRaw
	}
	switch strings.ToLower(v.field("sm_config").field("vdi_type").text()) {
	case "vhd":
		return vp.DiskVHD
	case "raw", "aio":
		return vp.DiskRaw
	case "qcow2":
		return vp.DiskQcow2
	}
	return ""
}

func volumeFromVDI(sr string, v *xmlrpcValue, iso bool) vp.Volume {
	uuid := v.field("uuid").text()
	return vp.Volume{
		ID:         uuid,
		Name:       v.field("name_label").text(),
		StorageID:  sr,
		Format:     vdiFormat(v, iso),
		CapacityGB: float64(atoi64Safe(v.field("virtual_size").text())) / bytesPerGB,
		AllocGB:    float64(atoi64Safe(v.field("physical_utilisation").text())) / bytesPerGB,
		IsISO:      iso,
		Path:       uuid,
	}
}

// listVolumes returns the user-facing VDIs of an SR. Unknown SR -> ErrNotFound.
func (b *liveBackend) listVolumes(ctx context.Context, sr string) ([]vp.Volume, error) {
	srec, err := b.record(ctx, "SR", sr)
	if err != nil {
		return nil, err
	}
	iso := srHoldsISOs(srec)
	vdis, err := b.records(ctx, "VDI")
	if err != nil {
		return nil, err
	}
	out := make([]vp.Volume, 0, 8)
	for _, v := range vdis {
		if v.field("SR").text() != sr || hiddenVDI(v) {
			continue
		}
		out = append(out, volumeFromVDI(sr, v, iso))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// createVolume provisions an empty virtual disk on a disk SR and returns its UUID.
// XAPI stores a disk in the format of the SR driver (VHD on ext/nfs/lvm...): the
// requested format is not something XAPI lets a caller choose, so it is not sent;
// the volume listing reports the real one.
func (b *liveBackend) createVolume(ctx context.Context, spec vp.VolumeSpec) (string, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return "", invalidSpec("volume name is required")
	}
	if spec.CapacityGB <= 0 {
		return "", invalidSpec("volume capacity must be > 0")
	}
	if spec.Format != "" && !spec.Format.Valid() {
		return "", invalidSpec("unknown disk format %q", spec.Format)
	}
	sr := spec.StorageID
	if sr == "" {
		def, err := b.defaultSR(ctx)
		if err != nil {
			return "", err
		}
		if def == "" {
			return "", invalidSpec("no storageId given and the pool has no default SR")
		}
		sr = def
	}
	srec, err := b.record(ctx, "SR", sr)
	if err != nil {
		return "", err
	}
	if srHoldsISOs(srec) {
		return "", invalidSpec("%q holds CD/DVD media; create disks on a disk storage repository", srec.field("name_label").text())
	}
	vdi, err := b.createVDI(ctx, sr, spec.Name, int64(spec.CapacityGB*bytesPerGB))
	if err != nil {
		return "", err
	}
	uuid := b.fieldText(ctx, "VDI", vdi, "uuid")
	if uuid == "" {
		// The disk exists but cannot be named back to the caller: report that, with
		// the reference, instead of a success nobody can use.
		return "", errors.New("xen: VDI " + vdi + " was created but its uuid could not be read back")
	}
	return uuid, nil
}

// resolveVolume turns a volume id (VDI uuid or opaque ref - never a name: a delete
// must not depend on a label) into the VDI ref + record, checking it lives on sr.
func (b *liveBackend) resolveVolume(ctx context.Context, sr, id string) (string, *xmlrpcValue, error) {
	if _, err := b.record(ctx, "SR", sr); err != nil {
		return "", nil, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", nil, vp.ErrNotFound
	}
	ref := id
	if !strings.HasPrefix(id, "OpaqueRef:") {
		var err error
		if ref, err = b.refCall(ctx, "VDI.get_by_uuid", xmlrpcString(id)); err != nil {
			return "", nil, err
		}
	}
	rec, err := b.record(ctx, "VDI", ref)
	if err != nil {
		return "", nil, err
	}
	if rec.field("SR").text() != sr {
		return "", nil, notFound("volume %s is not on storage repository %s", id, sr)
	}
	return ref, rec, nil
}

// deleteVolume destroys a VDI that NOTHING uses. A VDI that still has a VBD - a disk
// of a VM (running or not) or a medium sitting in a CD drive - is refused with
// ErrConflict naming the VM: XAPI itself would silently drop the VBDs of a halted
// VM and delete the data, which is not what "delete this volume" should do to a VM.
func (b *liveBackend) deleteVolume(ctx context.Context, sr, id string) error {
	ref, rec, err := b.resolveVolume(ctx, sr, id)
	if err != nil {
		return err
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return conflict("the volume belongs to a snapshot; delete the snapshot instead")
	}
	if m := rec.field("managed"); m != nil && !xapiBool(m.text()) {
		return conflict("the volume is an internal node of a disk chain, not a user volume")
	}
	if internalVDITypes[rec.field("type").text()] {
		return conflict("the volume is an internal %s image of XAPI", rec.field("type").text())
	}
	vbds, err := b.records(ctx, "VBD")
	if err != nil {
		return err
	}
	var users []string
	for _, vbd := range vbds {
		if vbd.field("VDI").text() != ref {
			continue
		}
		vm := vbd.field("VM").text()
		name := b.fieldText(ctx, "VM", vm, "name_label")
		if name == "" {
			name = vm
		}
		users = append(users, name)
	}
	if len(users) > 0 {
		sort.Strings(users)
		return conflict("the volume is attached to %s; detach it first", strings.Join(users, ", "))
	}
	return b.void(ctx, "VDI.destroy", xmlrpcString(ref))
}

func notFound(format string, args ...any) error {
	return fmt.Errorf("%w: %s", vp.ErrNotFound, fmt.Sprintf(format, args...))
}
