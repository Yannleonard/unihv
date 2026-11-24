//go:build windows

package hyperv

// Disk images in and out of a live Hyper-V host: export of a VM's disks (ExportVM,
// vp.DiskExporter) and import of a disk image stream (vp.DiskImporter). Both go
// through the LOCAL filesystem and are refused on a remote connection.
//
// STATUS: exporting a standalone disk of a stopped VM is proven on a real host. The
// other paths (a disk with checkpoints, a running VM, per-disk export, import) are
// implemented but their on-host tests have not been run yet: they need
// WithUnprovenWrites (see liveUnprovenCaps).

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// tempExport is a flattened export image that is removed when the reader is closed.
type tempExport struct {
	*os.File
	path string
}

func (t *tempExport) Close() error {
	err := t.File.Close()
	if rerr := os.Remove(t.path); err == nil && rerr != nil && !os.IsNotExist(rerr) {
		err = rerr
	}
	return err
}

// openDiskExport opens disk idx of a VM for export and returns the stream, the VM as
// read, the image format and the stream length.
//
//   - VM stopped (or saved), standalone disk: the disk file itself is streamed.
//   - disk with a checkpoint chain: the attached file alone would be an incomplete
//     image, so the chain is flattened into a temporary standalone image
//     (ConvertVirtualHardDisk) next to the disk, streamed, and removed on Close.
//   - VM running: a temporary checkpoint freezes the attached image, which is then
//     flattened the same way; the checkpoint is deleted again before returning.
//
// The last two need WithUnprovenWrites; without it they are refused with ErrConflict.
func (l *liveBackend) openDiskExport(ctx context.Context, vmID string, idx int) (io.ReadCloser, *hypervVM, vp.DiskFormat, int64, error) {
	fail := func(err error) (io.ReadCloser, *hypervVM, vp.DiskFormat, int64, error) {
		return nil, nil, "", 0, err
	}
	if err := localFileOpError(l.remote, "exporting a VM disk", l.computerName); err != nil {
		return fail(err)
	}
	vm, err := l.getVM(vmID)
	if err != nil {
		return fail(err)
	}
	if len(vm.Disks) == 0 {
		return fail(fmt.Errorf("%w: VM %q has no virtual disk to export", vp.ErrUnsupported, vm.Name))
	}
	if idx < 0 || idx >= len(vm.Disks) {
		return fail(fmt.Errorf("%w: VM %q has no disk %d", vp.ErrNotFound, vm.Name, idx))
	}
	d := vm.Disks[idx]
	stopped := vm.State == enabledStopped || vm.State == enabledSaved
	standalone := winExt(d.Path) != ".avhdx" && l.vhdParent(d.Path) == ""
	format := d.Format
	if winExt(d.Path) == ".avhdx" {
		format = vp.DiskVHDX
	}

	open := func(path string, temp bool) (io.ReadCloser, *hypervVM, vp.DiskFormat, int64, error) {
		f, err := os.Open(path)
		if err != nil {
			if temp {
				_ = os.Remove(path)
			}
			if os.IsNotExist(err) {
				return fail(fmt.Errorf("%w: disk %q not found on this host", vp.ErrNotFound, path))
			}
			return fail(fmt.Errorf("hyperv: open disk %q for export: %w", path, err))
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			if temp {
				_ = os.Remove(path)
			}
			return fail(fmt.Errorf("hyperv: stat disk %q: %w", path, err))
		}
		if temp {
			return &tempExport{File: f, path: path}, vm, format, st.Size(), nil
		}
		return f, vm, format, st.Size(), nil
	}

	if stopped && standalone {
		return open(d.Path, false)
	}
	if !l.unproven {
		if !stopped {
			return fail(fmt.Errorf(
				"%w: VM %q is not stopped (EnabledState %s); its disk is open for writing — stop the VM before exporting",
				vp.ErrConflict, vm.Name, vm.StateRaw))
		}
		return fail(fmt.Errorf(
			"%w: disk %s of VM %q is a differencing disk (the VM has checkpoints): the file alone is not a complete image — delete the checkpoints before exporting",
			vp.ErrConflict, d.Path, vm.Name))
	}

	ext := ".vhdx"
	if format == vp.DiskVHD {
		ext = ".vhd"
	}
	temp, err := l.freeFile(winDir(d.Path), fmt.Sprintf("unihv-export-%d", time.Now().UnixNano()), ext)
	if err != nil {
		return fail(err)
	}
	if stopped {
		if err := l.convertVHD(ctx, d.Path, temp); err != nil {
			_ = os.Remove(temp)
			return fail(err)
		}
		return open(temp, true)
	}

	// Running VM: freeze the attached image behind a temporary checkpoint.
	before, err := l.snapshotIDs(vmID)
	if err != nil {
		return fail(fmt.Errorf("hyperv: listing checkpoints of %s: %w", vmID, err))
	}
	name := fmt.Sprintf("unihv-export-%d", time.Now().Unix())
	if err := l.createSnapshot(ctx, vmID, vp.Snapshot{Name: name, Description: "temporary checkpoint taken by UniHV for an export"}, vp.SnapshotOptions{}); err != nil {
		return fail(fmt.Errorf("exporting a running VM needs a temporary checkpoint: %w", err))
	}
	after, err := l.snapshotIDs(vmID)
	if err != nil {
		return fail(fmt.Errorf("hyperv: the temporary checkpoint %q was taken but the checkpoints could not be listed to remove it: %w", name, err))
	}
	snapID := ""
	for id := range after {
		if _, old := before[id]; !old {
			snapID = id
		}
	}
	convErr := l.convertVHD(ctx, d.Path, temp)
	var delErr error
	if snapID == "" {
		delErr = fmt.Errorf("the temporary checkpoint %q was not found", name)
	} else {
		cctx, cancel := cleanupCtx()
		delErr = l.deleteSnapshot(cctx, vmID, snapID)
		cancel()
	}
	if convErr != nil || delErr != nil {
		_ = os.Remove(temp)
		switch {
		case convErr != nil && delErr != nil:
			return fail(fmt.Errorf("%w; in addition the temporary checkpoint %q could not be deleted: %v", convErr, name, delErr))
		case convErr != nil:
			return fail(convErr)
		}
		return fail(fmt.Errorf("hyperv: the export image was made but the temporary checkpoint %q of VM %q could not be deleted: %w", name, vm.Name, delErr))
	}
	return open(temp, true)
}

// ExportDisk streams ONE disk of a VM (vp.DiskExporter): a multi-disk VM is exported
// by calling it for each Disk.ID. The stream is a complete VHDX / VHD image.
func (p *Provider) ExportDisk(ctx context.Context, vmID, diskID string, format vp.DiskFormat) (io.ReadCloser, *vp.DiskExportInfo, error) {
	be, err := p.liveFor(vp.CapDiskExport)
	if err != nil {
		return nil, nil, err
	}
	if !format.Valid() {
		return nil, nil, vp.ErrInvalidSpec
	}
	vm, err := be.getVM(vmID)
	if err != nil {
		return nil, nil, err
	}
	idx, err := deviceIndex(vmID, diskID, "disk", len(vm.Disks))
	if err != nil {
		return nil, nil, err
	}
	rc, fresh, got, size, err := be.openDiskExport(ctx, vmID, idx)
	if err != nil {
		return nil, nil, err
	}
	return rc, &vp.DiskExportInfo{VMID: fresh.VMID, DiskID: fresh.VMID + "-disk-" + itoa(idx), Format: got, SizeBytes: size}, nil
}

// ImportDisk receives a VHDX / VHD image stream and stores it as a NEW file in a
// storage directory (vp.DiskImporter), so the host can be the target of a V2V
// migration, a backup restore or a replication. Exactly spec.SizeBytes bytes must
// arrive; a short or long stream, or a file Hyper-V does not recognise as a virtual
// hard disk, leaves nothing behind. An existing file is never overwritten.
func (p *Provider) ImportDisk(ctx context.Context, spec vp.DiskImportSpec, r io.Reader) (*vp.Volume, error) {
	be, err := p.liveFor(vp.CapDiskImport)
	if err != nil {
		return nil, err
	}
	if err := localFileOpError(be.remote, "importing a disk image", be.computerName); err != nil {
		return nil, err
	}
	if spec.SizeBytes <= 0 {
		return nil, fmt.Errorf("%w: the size of the image stream is required", vp.ErrInvalidSpec)
	}
	ext := ""
	switch spec.Format {
	case vp.DiskVHDX:
		ext = ".vhdx"
	case vp.DiskVHD:
		ext = ".vhd"
	default:
		return nil, fmt.Errorf("%w: Hyper-V stores VHDX or VHD images; a %q image must be converted before it is imported", vp.ErrInvalidSpec, spec.Format)
	}
	stem := "import"
	if strings.TrimSpace(spec.Name) != "" {
		stem = fileStem(strings.TrimSuffix(strings.TrimSuffix(spec.Name, ".vhdx"), ".vhd"))
	}
	roots, err := be.storageRoots()
	if err != nil {
		return nil, err
	}
	storage := spec.StorageID
	if strings.TrimSpace(storage) == "" {
		if len(roots) == 0 {
			return nil, fmt.Errorf("%w: the host has no default virtual hard disk path; give a storage id", vp.ErrInvalidSpec)
		}
		storage = roots[0].ID
	}
	dir, err := resolveStorageDir(storage, roots)
	if err != nil {
		return nil, err
	}
	// Reserve a new name: O_EXCL makes the creation itself the existence check.
	var f *os.File
	var full string
	for n := 0; n < 100 && f == nil; n++ {
		name := stem + ext
		if n > 0 {
			name = fmt.Sprintf("%s-%d%s", stem, n, ext)
		}
		if full, err = resolveNewFile(dir, name); err != nil {
			return nil, err
		}
		if err := realPathWithin(dir, full); err != nil {
			return nil, err
		}
		f, err = os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	if f == nil {
		return nil, fmt.Errorf("%w: no free file name for %s%s in %s", vp.ErrConflict, stem, ext, dir)
	}
	// One byte more than announced is read so a longer stream is detected.
	n, cerr := io.Copy(f, io.LimitReader(ctxReader{ctx, r}, spec.SizeBytes+1))
	if closeErr := f.Close(); cerr == nil {
		cerr = closeErr
	}
	if cerr == nil && n != spec.SizeBytes {
		if n > spec.SizeBytes {
			cerr = fmt.Errorf("hyperv: the image stream is longer than the %d bytes announced", spec.SizeBytes)
		} else {
			cerr = fmt.Errorf("hyperv: the image stream is incomplete: %d of %d bytes received", n, spec.SizeBytes)
		}
	}
	if cerr == nil {
		if verr := be.validateVHD(ctx, full); verr != nil {
			cerr = fmt.Errorf("%w: the received bytes are not a valid %s image: %v", vp.ErrInvalidSpec, spec.Format, verr)
		}
	}
	var capacity int64
	if cerr == nil {
		cerr = be.run(func(c *wmiConn) error {
			var e error
			capacity, e = c.vhdMaxSize(full)
			return e
		})
	}
	if cerr != nil {
		if rerr := removeLocalFile(context.Background(), full, 15*time.Second); rerr != nil {
			return nil, fmt.Errorf("%w; in addition the partial file %s could not be removed: %v", cerr, full, rerr)
		}
		return nil, cerr
	}
	return &vp.Volume{ID: full, Name: winBase(full), StorageID: dir, Path: full, Format: spec.Format,
		CapacityGB: float64(capacity) / bytesPerGB, AllocGB: float64(n) / bytesPerGB}, nil
}

var (
	_ vp.DiskExporter = (*Provider)(nil)
	_ vp.DiskImporter = (*Provider)(nil)
)
