//go:build windows

package hyperv

// Device, disk and template operations of the live backend: hot-plug (DeviceManager),
// disk resize, storage migration, clone, disk import, per-disk export, templates and
// resource control.
//
// STATUS: every operation in this file is implemented and its decisions are
// unit-tested, but its on-host test (TestHyperVLiveWRITE_* in
// live_features_windows_test.go) has NOT been run against a real host yet. The
// capability bits are therefore in liveUnprovenCaps, which a provider only gets with
// WithUnprovenWrites.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

const classVSMigS = "Msvm_VirtualSystemMigrationService"

// removeResources removes resource settings (drives, images, adapters) from a VM.
func (l *liveBackend) removeResources(ctx context.Context, what string, paths ...string) error {
	_, err := l.serviceCall(ctx, what, classVSMS, "RemoveResourceSettings", func(*wmiConn) ([]wmiProp, error) {
		return []wmiProp{{"ResourceSettings", paths}}, nil
	})
	return err
}

// liveFor returns the live backend when the provider advertises capability c.
func (p *Provider) liveFor(c vp.CapabilityMatrix) (*liveBackend, error) {
	if !p.caps.Has(c) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	return be, nil
}

// --- DeviceManager -----------------------------------------------------------------------

// AttachDisk adds a virtual disk to the VM's SCSI controller. On a running VM this is
// a hot-add; Hyper-V refuses it when the VM has no SCSI controller yet (one cannot be
// added while it runs). A size-only spec creates the VHDX first.
func (p *Provider) AttachDisk(ctx context.Context, vmID string, spec vp.DiskSpec) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if err := be.reconfigureVM(ctx, vmID, vp.VMReconfigureSpec{AddDisks: []vp.DiskSpec{spec}}); err != nil {
		return nil, err
	}
	return p.finishTask("attachDisk", vmID), nil
}

// DetachDisk removes a disk from the VM (hot-remove for a SCSI disk of a running VM).
// The image file is kept.
func (p *Provider) DetachDisk(ctx context.Context, vmID, diskID string) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	vm, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	idx, err := deviceIndex(vmID, diskID, "disk", len(vm.Disks))
	if err != nil {
		return nil, err
	}
	d := vm.Disks[idx]
	if d.MediaPath == "" || d.DrivePath == "" {
		return nil, fmt.Errorf("hyperv: the drive of disk %s could not be identified", diskID)
	}
	if err := be.removeResources(ctx, "detach "+d.Path, d.MediaPath); err != nil {
		return nil, err
	}
	if err := be.removeResources(ctx, "remove the drive of "+d.Path, d.DrivePath); err != nil {
		return nil, fmt.Errorf("the image was detached but its empty drive could not be removed: %w", err)
	}
	got, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	for _, g := range got.Disks {
		if strings.EqualFold(g.Path, d.Path) {
			return nil, fmt.Errorf("hyperv: disk %s is still attached to the VM after the detach", d.Path)
		}
	}
	return p.finishTask("detachDisk", vmID), nil
}

// AttachNIC adds a synthetic network adapter (hot-add on a running generation-2 VM).
func (p *Provider) AttachNIC(ctx context.Context, vmID string, spec vp.NICSpec) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if err := be.reconfigureVM(ctx, vmID, vp.VMReconfigureSpec{AddNICs: []vp.NICSpec{spec}}); err != nil {
		return nil, err
	}
	return p.finishTask("attachNIC", vmID), nil
}

// DetachNIC removes a network adapter.
func (p *Provider) DetachNIC(ctx context.Context, vmID, nicID string) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	vm, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	idx, err := deviceIndex(vmID, nicID, "nic", len(vm.NICs))
	if err != nil {
		return nil, err
	}
	n := vm.NICs[idx]
	if n.PortPath == "" {
		return nil, fmt.Errorf("hyperv: network adapter %s could not be identified", nicID)
	}
	if err := be.removeResources(ctx, "remove network adapter "+nicID, n.PortPath); err != nil {
		return nil, err
	}
	got, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	for _, g := range got.NICs {
		if strings.EqualFold(g.GUID, n.GUID) {
			return nil, fmt.Errorf("hyperv: network adapter %s is still present after the removal", nicID)
		}
	}
	return p.finishTask("detachNIC", vmID), nil
}

// dvdState finds the VM's first DVD drive and the image inserted in it.
func (l *liveBackend) dvdState(vmID string) (drive, media, iso string, err error) {
	err = l.run(func(c *wmiConn) error {
		vssd, err := c.vssdPath(vmID)
		if err != nil {
			return err
		}
		rasds, err := c.children(vssd, classRASD)
		if err != nil {
			return err
		}
		for _, r := range rasds {
			if drive == "" && prop(r, "ResourceSubType") == subTypeDVDDrive {
				drive = objPath(r)
			}
		}
		releaseAll(rasds)
		if drive == "" {
			return nil
		}
		sasds, err := c.children(vssd, classSASD)
		if err != nil {
			return err
		}
		defer releaseAll(sasds)
		for _, s := range sasds {
			if sameInstance(prop(s, "Parent"), drive) {
				media = objPath(s)
				iso = firstOf(propStrings(s, "HostResource"))
			}
		}
		return nil
	})
	return drive, media, iso, err
}

// MountISO inserts an ISO image in the VM's DVD drive, replacing the image already in
// it. A VM without a DVD drive gets one (generation 2: on the SCSI controller, also
// while running; generation 1: on IDE controller 1, VM off).
func (p *Provider) MountISO(ctx context.Context, vmID, isoPath string) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	vm, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	iso, err := be.resolveISO(isoPath)
	if err != nil {
		return nil, err
	}
	if iso == "" {
		return nil, fmt.Errorf("%w: no ISO path given", vp.ErrInvalidSpec)
	}
	drive, media, _, err := be.dvdState(vmID)
	if err != nil {
		return nil, fmt.Errorf("hyperv: reading the DVD drive of VM %s: %w", vmID, err)
	}
	switch {
	case drive == "":
		if err := be.attachImage(ctx, vmID, vm.Generation, iso, true, false); err != nil {
			return nil, err
		}
	default:
		if media != "" {
			if err := be.removeResources(ctx, "eject the current image", media); err != nil {
				return nil, err
			}
		}
		if _, err := be.addResource(ctx, "insert "+iso, vmID, mediaSpec(drive, iso, true)); err != nil {
			return nil, err
		}
	}
	if _, _, now, err := be.dvdState(vmID); err != nil || !strings.EqualFold(now, iso) {
		return nil, fmt.Errorf("hyperv: the DVD drive holds %q after the mount, wanted %q (%v)", now, iso, err)
	}
	return p.finishTask("mountISO", vmID), nil
}

// UnmountISO ejects the image from the VM's DVD drive, leaving the drive in place. An
// already empty drive is left as it is; a VM without a DVD drive is ErrNotFound.
func (p *Provider) UnmountISO(ctx context.Context, vmID string) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if _, err := be.getVM(vmID); err != nil {
		return nil, err
	}
	drive, media, _, err := be.dvdState(vmID)
	if err != nil {
		return nil, fmt.Errorf("hyperv: reading the DVD drive of VM %s: %w", vmID, err)
	}
	if drive == "" {
		return nil, fmt.Errorf("%w: VM %s has no DVD drive", vp.ErrNotFound, vmID)
	}
	if media != "" {
		if err := be.removeResources(ctx, "eject the image", media); err != nil {
			return nil, err
		}
		if _, m, _, err := be.dvdState(vmID); err != nil || m != "" {
			return nil, fmt.Errorf("hyperv: the DVD drive still holds an image after the eject (%v)", err)
		}
	}
	return p.finishTask("unmountISO", vmID), nil
}

// --- DiskResizer -----------------------------------------------------------------------------

// ResizeDisk grows a virtual disk (ResizeVirtualHardDisk). Hyper-V does it online for
// a VHDX on a SCSI controller and refuses the cases it cannot do (a disk with
// checkpoints, an IDE disk of a running VM). Shrinking is refused here.
func (p *Provider) ResizeDisk(ctx context.Context, vmID, diskID string, newCapacityGB float64) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapDiskResize)
	if err != nil {
		return nil, err
	}
	vm, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	idx, err := deviceIndex(vmID, diskID, "disk", len(vm.Disks))
	if err != nil {
		return nil, err
	}
	d := vm.Disks[idx]
	target, grow, err := resizeTarget(d.SizeBytes, newCapacityGB)
	if err != nil {
		return nil, err
	}
	if grow {
		if _, err := be.serviceCall(ctx, "resize "+d.Path, classIMS, "ResizeVirtualHardDisk", func(*wmiConn) ([]wmiProp, error) {
			return []wmiProp{{"Path", d.Path}, {"MaxInternalSize", strconv.FormatInt(target, 10)}}, nil
		}); err != nil {
			return nil, err
		}
		var now int64
		if err := be.run(func(c *wmiConn) error {
			var e error
			now, e = c.vhdMaxSize(d.Path)
			return e
		}); err != nil || now != target {
			return nil, fmt.Errorf("hyperv: disk %s is %d bytes after the resize, wanted %d (%v)", d.Path, now, target, err)
		}
	}
	return p.finishTask("resizeDisk", vmID), nil
}

// --- StorageMigrator ---------------------------------------------------------------------------

// MigrateStorage moves one virtual disk of a VM into another storage directory of the
// host (MigrateVirtualSystemToHost with storage-only migration data). The VM keeps
// running. A disk with checkpoints is refused: its chain of files must move together.
func (p *Provider) MigrateStorage(ctx context.Context, vmID, diskID, targetStorageID string) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapStorageMigrate)
	if err != nil {
		return nil, err
	}
	vm, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	idx, err := deviceIndex(vmID, diskID, "disk", len(vm.Disks))
	if err != nil {
		return nil, err
	}
	d := vm.Disks[idx]
	if winExt(d.Path) == ".avhdx" || be.vhdParent(d.Path) != "" {
		return nil, fmt.Errorf("%w: disk %s is a differencing disk (the VM has checkpoints or is a linked clone); only a standalone disk can be moved", vp.ErrConflict, d.Path)
	}
	dir, err := be.storageDir(targetStorageID)
	if err != nil {
		return nil, err
	}
	dest, err := resolveNewFile(dir, winBase(d.Path))
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(dest, d.Path) {
		return nil, fmt.Errorf("%w: disk %s is already in %s", vp.ErrInvalidSpec, d.Path, dir)
	}
	if exists, err := be.hostFileExists(dest); err != nil {
		return nil, err
	} else if exists {
		return nil, fmt.Errorf("%w: %s already exists", vp.ErrConflict, dest)
	}
	const migrationTypeStorage = 32769
	if _, err := be.serviceCall(ctx, "move "+d.Path+" to "+dir, classVSMigS, "MigrateVirtualSystemToHost",
		func(c *wmiConn) ([]wmiProp, error) {
			vmPath, err := c.vmPath(vmID)
			if err != nil {
				return nil, err
			}
			msd, err := c.first("SELECT * FROM Msvm_VirtualSystemMigrationSettingData WHERE InstanceID='Microsoft:Storage'")
			if err != nil {
				return nil, err
			}
			if msd == nil {
				if msd, err = c.spawn("Msvm_VirtualSystemMigrationSettingData"); err != nil {
					return nil, err
				}
			}
			defer msd.Release()
			if err := putProp(msd, "MigrationType", migrationTypeStorage); err != nil {
				return nil, err
			}
			msdText, err := objText(msd)
			if err != nil {
				return nil, err
			}
			sasd, err := c.get(d.MediaPath)
			if err != nil {
				return nil, err
			}
			defer sasd.Release()
			if err := putProp(sasd, "HostResource", []string{dest}); err != nil {
				return nil, err
			}
			sasdText, err := objText(sasd)
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"ComputerSystem", vmPath}, {"MigrationSettingData", msdText},
				{"NewResourceSettingData", []string{sasdText}}}, nil
		}); err != nil {
		return nil, err
	}
	got, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	if idx >= len(got.Disks) || !strings.EqualFold(got.Disks[idx].Path, dest) {
		return nil, fmt.Errorf("hyperv: the migration job completed but disk %s is not at %s", diskID, dest)
	}
	if exists, err := be.hostFileExists(dest); err != nil || !exists {
		return nil, fmt.Errorf("hyperv: the migration job completed but %s does not exist (%v)", dest, err)
	}
	return p.finishTask("migrateStorage", vmID), nil
}

// --- TemplateManager / ResourceController ----------------------------------------------------------

// MarkTemplate marks a VM as a template or back. The marker is stored with the VM (in
// its Notes, next to its labels) and surfaced as the "unihv.template" label. A
// template cannot be started; it must be off to be (un)marked.
func (p *Provider) MarkTemplate(ctx context.Context, vmID string, isTemplate bool) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapTemplates)
	if err != nil {
		return nil, err
	}
	vm, err := be.getVM(vmID)
	if err != nil {
		return nil, err
	}
	if vm.State != enabledStopped {
		return nil, fmt.Errorf("%w: VM %q must be off to be marked or unmarked as a template (EnabledState %s)", vp.ErrConflict, vm.Name, vm.StateRaw)
	}
	if vm.Meta.Template != isTemplate {
		meta := vmMeta{Labels: vm.Meta.Labels, Template: isTemplate}
		if err := be.applyOptions(ctx, vmID, nil, hwOptions{}, &meta); err != nil {
			return nil, err
		}
	}
	return p.finishTask("markTemplate", vmID), nil
}

// SetResources applies CPU / memory allocation settings (vp.ResourceController): CPU
// shares become the relative weight, the CPU reservation and limit a percentage of
// the VM's vCPUs, memory shares the memory weight, and the memory reservation and
// limit the dynamic-memory minimum and maximum. The values are read back.
func (p *Provider) SetResources(ctx context.Context, vmID string, spec vp.ResourceSpec) (*vp.Task, error) {
	be, err := p.liveFor(vp.CapResourceControl)
	if err != nil {
		return nil, err
	}
	if _, err := be.getVM(vmID); err != nil {
		return nil, err
	}
	if spec == (vp.ResourceSpec{}) {
		return nil, fmt.Errorf("%w: no resource setting given", vp.ErrInvalidSpec)
	}
	if err := be.reconfigureVM(ctx, vmID, vp.VMReconfigureSpec{Resources: &spec}); err != nil {
		return nil, err
	}
	return p.finishTask("setResources", vmID), nil
}

// --- virtual disk helpers ------------------------------------------------------------------------------

func vhdFormatCode(path string) int {
	if winExt(path) == ".vhd" {
		return 2
	}
	return 3
}

// convertVHD writes a standalone, dynamically expanding copy of src (with the content
// of its whole parent chain) to dest (ConvertVirtualHardDisk).
func (l *liveBackend) convertVHD(ctx context.Context, src, dest string) error {
	_, err := l.serviceCall(ctx, "copy "+src+" to "+dest, classIMS, "ConvertVirtualHardDisk",
		func(c *wmiConn) ([]wmiProp, error) {
			text, err := c.instanceText(wmiInstance{Class: classVHDSD, Props: []wmiProp{
				{"Type", 3}, {"Format", vhdFormatCode(dest)}, {"Path", dest}}})
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"SourcePath", src}, {"VirtualDiskSettingData", text}}, nil
		})
	if err != nil {
		return err
	}
	if exists, err := l.hostFileExists(dest); err != nil || !exists {
		return fmt.Errorf("hyperv: the copy job completed but %s does not exist (%v)", dest, err)
	}
	return nil
}

// createDifferencingVHD creates dest as a differencing disk on parent.
func (l *liveBackend) createDifferencingVHD(ctx context.Context, parent, dest string) error {
	_, err := l.serviceCall(ctx, "create differencing disk "+dest, classIMS, "CreateVirtualHardDisk",
		func(c *wmiConn) ([]wmiProp, error) {
			text, err := c.instanceText(wmiInstance{Class: classVHDSD, Props: []wmiProp{
				{"Type", 4}, {"Format", vhdFormatCode(dest)}, {"Path", dest}, {"ParentPath", parent}}})
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"VirtualDiskSettingData", text}}, nil
		})
	if err != nil {
		return err
	}
	if p := l.vhdParent(dest); !strings.EqualFold(p, parent) {
		return fmt.Errorf("hyperv: %s was created with parent %q instead of %q", dest, p, parent)
	}
	return nil
}

// validateVHD asks Hyper-V whether a file is a usable virtual hard disk.
func (l *liveBackend) validateVHD(ctx context.Context, path string) error {
	_, err := l.serviceCall(ctx, "validate "+path, classIMS, "ValidateVirtualHardDisk", func(*wmiConn) ([]wmiProp, error) {
		return []wmiProp{{"Path", path}}, nil
	})
	return err
}

// freeFile returns a file path in dir, derived from name, that does not exist yet.
func (l *liveBackend) freeFile(dir, stem, ext string) (string, error) {
	for n := 0; n < 100; n++ {
		name := stem + ext
		if n > 0 {
			name = fmt.Sprintf("%s-%d%s", stem, n, ext)
		}
		full, err := resolveNewFile(dir, name)
		if err != nil {
			return "", err
		}
		exists, err := l.hostFileExists(full)
		if err != nil {
			return "", err
		}
		if !exists {
			return full, nil
		}
	}
	return "", fmt.Errorf("%w: no free file name for %s%s in %s", vp.ErrConflict, stem, ext, dir)
}

// --- clone -----------------------------------------------------------------------------------------------

// cloneVM clones a VM that is off: each of its disks is copied to a NEW file (never
// shared with the source) and a new VM with a new id is defined on the copies, with
// the source's vCPUs, memory configuration, firmware, hardware options, labels and
// switch connections (the adapters get new MAC addresses).
//
//   - full clone: ConvertVirtualHardDisk writes a standalone copy of each disk,
//     including the content of its checkpoint chain.
//   - linked clone: a differencing disk on each source disk. That is only safe while
//     the parent never changes, so the source must be a template (which cannot be
//     started) and its disk files are made read-only.
//
// If anything fails, the new VM and the files created are removed again.
func (l *liveBackend) cloneVM(ctx context.Context, from *hypervVM, spec vp.CloneSpec) (newID string, err error) {
	if !l.unproven {
		return "", fmt.Errorf("%w: cloning needs a provider built with WithUnprovenWrites", vp.ErrUnsupported)
	}
	if spec.HostID != "" && !strings.EqualFold(spec.HostID, l.hostID()) {
		return "", fmt.Errorf("%w: cloning to another host (%q) is not supported", vp.ErrInvalidSpec, spec.HostID)
	}
	src, err := l.getVM(from.VMID)
	if err != nil {
		return "", err
	}
	if src.State != enabledStopped {
		return "", fmt.Errorf("%w: VM %q must be off to be cloned (EnabledState %s)", vp.ErrConflict, src.Name, src.StateRaw)
	}
	if src.Opts.TPM != nil && *src.Opts.TPM {
		return "", fmt.Errorf("%w: VM %q has a virtual TPM, whose state cannot be cloned", vp.ErrUnsupported, src.Name)
	}
	if spec.Linked {
		if !src.Meta.Template {
			return "", fmt.Errorf("%w: a linked clone needs a template as its source (a parent disk must never change); mark VM %q as a template first", vp.ErrConflict, src.Name)
		}
		if err := localFileOpError(l.remote, "protecting the parent disks of a linked clone", l.computerName); err != nil {
			return "", err
		}
	}
	roots, err := l.storageRoots()
	if err != nil {
		return "", err
	}
	storage := spec.StorageID
	if strings.TrimSpace(storage) == "" {
		if len(roots) == 0 {
			return "", fmt.Errorf("%w: the host has no default virtual hard disk path; give a storage id", vp.ErrInvalidSpec)
		}
		storage = roots[0].ID
	}
	dir, err := resolveStorageDir(storage, roots)
	if err != nil {
		return "", err
	}

	var created []string
	defer func() {
		if err == nil {
			return
		}
		cctx, cancel := cleanupCtx()
		defer cancel()
		var left []string
		if newID != "" {
			if derr := l.destroySystem(cctx, newID); derr != nil && !errors.Is(derr, vp.ErrNotFound) {
				left = append(left, fmt.Sprintf("VM %s (%v)", newID, derr))
			}
			newID = ""
		}
		for _, f := range created {
			if l.remote {
				left = append(left, f+" (remote host)")
			} else if rerr := removeLocalFile(cctx, f, 20*time.Second); rerr != nil {
				left = append(left, fmt.Sprintf("%s (%v)", f, rerr))
			}
		}
		if len(left) > 0 {
			err = fmt.Errorf("%w; rollback left behind: %s", err, strings.Join(left, ", "))
		}
	}()

	vmSpec := vp.VMSpec{Name: spec.Name, VCPUs: src.VCPUs, MemoryMB: src.MemoryMB, Firmware: normalizeFirmware(src),
		Labels: cloneRequestLabels(src)}
	if src.Opts.SecureBoot != nil {
		vmSpec.SecureBoot = *src.Opts.SecureBoot
	}
	for i, d := range src.Disks {
		ext := winExt(d.Path)
		if ext == ".avhdx" {
			if spec.Linked {
				return "", fmt.Errorf("%w: the template has checkpoints; delete them before making linked clones", vp.ErrConflict)
			}
			ext = ".vhdx"
		}
		dest, ferr := l.freeFile(dir, fmt.Sprintf("%s_disk%d", fileStem(spec.Name), i), ext)
		if ferr != nil {
			return "", ferr
		}
		if spec.Linked {
			// Protect the parent first: a differencing disk is only valid while its
			// parent stays byte-for-byte what it was.
			if cerr := os.Chmod(d.Path, 0o444); cerr != nil {
				return "", fmt.Errorf("hyperv: making the parent disk %s read-only: %w", d.Path, cerr)
			}
			err = l.createDifferencingVHD(ctx, d.Path, dest)
		} else {
			err = l.convertVHD(ctx, d.Path, dest)
		}
		if err != nil {
			return "", err
		}
		created = append(created, dest)
		vmSpec.Disks = append(vmSpec.Disks, vp.DiskSpec{SourcePath: dest})
	}
	for _, n := range src.NICs {
		vmSpec.NICs = append(vmSpec.NICs, vp.NICSpec{NetworkID: n.SwitchID}) // new, dynamic MAC
	}
	vm := &hypervVM{Generation: src.Generation}
	if err = l.createVM(ctx, vm, vmSpec); err != nil {
		return "", err
	}
	newID = vm.VMID
	got, err := l.getVM(newID)
	if err != nil {
		return "", err
	}
	if len(got.Disks) != len(src.Disks) {
		err = fmt.Errorf("hyperv: the clone has %d disks, the source %d", len(got.Disks), len(src.Disks))
		return "", err
	}
	for _, g := range got.Disks {
		for _, s := range src.Disks {
			if strings.EqualFold(g.Path, s.Path) {
				err = fmt.Errorf("hyperv: the clone shares disk file %s with its source", g.Path)
				return "", err
			}
		}
	}
	if spec.PowerOn {
		if perr := l.powerOp(ctx, newID, vp.PowerStart); perr != nil {
			// The clone exists and is complete; only its start failed.
			return newID, fmt.Errorf("the clone %s was created but could not be started: %w", newID, perr)
		}
	}
	return newID, nil
}

var (
	_ vp.DeviceManager      = (*Provider)(nil)
	_ vp.DiskResizer        = (*Provider)(nil)
	_ vp.StorageMigrator    = (*Provider)(nil)
	_ vp.TemplateManager    = (*Provider)(nil)
	_ vp.ResourceController = (*Provider)(nil)
	_ cloneBackend          = (*liveBackend)(nil)
)
