package kvm

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// This file holds the volume operations that make VM data REAL on the live
// libvirt backend: unique volume naming (two VMs never share an image), disk
// import (V2V / restore / replication land their bytes), and disk cloning (a
// clone owns a copy of the data instead of the source's own image).

// safeVolBase turns a VM name into a volume-name stem. Unlike sanitizeBridge
// (8 chars, for bridge names) it keeps the WHOLE name, so "web-server-01" and
// "web-server-02" do not collapse to the same stem.
func safeVolBase(name string) string {
	var sb strings.Builder
	for _, r := range name {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'),
			r == '-', r == '_':
			sb.WriteRune(r)
		case r == ' ' || r == '.':
			sb.WriteRune('-')
		}
		if sb.Len() >= 96 {
			break
		}
	}
	s := strings.Trim(sb.String(), "-_")
	if s == "" {
		return "disk"
	}
	return s
}

// uniqueVolName returns a volume name not yet present in pool: wanted, else
// "<stem>-1<ext>", "<stem>-2<ext>"… A VM is NEVER handed an existing volume:
// reusing one by name silently gave a new VM another VM's (or a deleted VM's)
// data.
func uniqueVolName(l *libvirt.Libvirt, pool libvirt.StoragePool, wanted string) string {
	if _, err := l.StorageVolLookupByName(pool, wanted); err != nil {
		return wanted
	}
	ext := filepath.Ext(wanted)
	stem := strings.TrimSuffix(wanted, ext)
	for i := 1; i < 10000; i++ {
		cand := fmt.Sprintf("%s-%d%s", stem, i, ext)
		if _, err := l.StorageVolLookupByName(pool, cand); err != nil {
			return cand
		}
	}
	return fmt.Sprintf("%s-%d%s", stem, time.Now().UnixNano(), ext)
}

// deleteVolumeByPath removes the volume at a host path (best-effort rollback of
// a volume this backend just created). The path is only a libvirt lookup key.
func (b *liveBackend) deleteVolumeByPath(path string) error {
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return errNoConn
	}
	vol, err := l.StorageVolLookupByPath(path)
	if err != nil {
		return mapLibvirtErr(err)
	}
	return mapLibvirtErr(l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal))
}

// importDisk streams a disk image into a new volume and returns it. The volume
// is allocated at exactly the image's byte length and filled over the libvirt
// stream API (StorageVolUpload), so it works when UniHV runs in a container
// with no access to the hypervisor's filesystem. Any failure deletes the
// partial volume: the caller never gets a volume that is not the image.
func (b *liveBackend) importDisk(spec vp.DiskImportSpec, r io.Reader) (*vp.Volume, error) {
	if spec.SizeBytes <= 0 || strings.TrimSpace(spec.Name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	var ext string
	switch spec.Format {
	case vp.DiskQcow2:
		ext = ".qcow2"
	case vp.DiskRaw:
		ext = ".img"
	default:
		return nil, fmt.Errorf("%w: KVM imports qcow2 or raw images, not %q", vp.ErrInvalidSpec, spec.Format)
	}
	poolName := spec.StorageID
	if poolName == "" {
		poolName = "default"
	}
	pool, err := b.poolHandle(poolName)
	if err != nil {
		return nil, err
	}
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return nil, errNoConn
	}
	name := uniqueVolName(l, pool, safeVolBase(spec.Name)+ext)
	// Allocated as a raw container of the exact stream length; the bytes written
	// into it ARE the image (qcow2 or raw). The pool refresh below makes libvirt
	// re-probe the real format and virtual size from the image header.
	vol, err := l.StorageVolCreateXML(pool, renderVolumeXML(name, "raw", uint64(spec.SizeBytes)), 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	counted := &countingReader{r: r}
	// The upload runs on its own connection (see sideConn) so a slow source cannot
	// stall the provider's other calls for the length of the transfer.
	ul, closeSide, err := b.sideConn()
	if err != nil {
		_ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal)
		return nil, err
	}
	err = ul.StorageVolUpload(vol, counted, 0, uint64(spec.SizeBytes), 0)
	closeSide()
	if err != nil {
		_ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal)
		return nil, fmt.Errorf("disk import upload failed: %w", mapLibvirtErr(err))
	}
	if counted.n != spec.SizeBytes {
		_ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal)
		return nil, fmt.Errorf("disk import truncated: sent %d of %d bytes", counted.n, spec.SizeBytes)
	}
	_ = l.StoragePoolRefresh(pool, 0)
	path, err := l.StorageVolGetPath(vol)
	if err != nil {
		b.fail(err)
		_ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal)
		return nil, mapLibvirtErr(err)
	}
	gb := float64(spec.SizeBytes) / bytesPerGB
	if _, capBytes, _, ierr := l.StorageVolGetInfo(vol); ierr == nil && capBytes > 0 {
		gb = float64(capBytes) / bytesPerGB
	}
	return &vp.Volume{
		ID: path, Name: name, StorageID: poolName, Format: spec.Format,
		CapacityGB: gb, AllocGB: float64(spec.SizeBytes) / bytesPerGB, Path: path,
	}, nil
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// cloneDiskVolume gives a clone its OWN disk and returns the new volume's path.
//
// Full clone (default): StorageVolCreateXMLFrom copies every byte of the source
// volume into a new volume of the same pool.
//
// Linked clone (linked=true): a qcow2 overlay whose backing file is the source.
// The caller only asks for this when the source is a TEMPLATE (never started,
// so the backing image is immutable); it is only possible for qcow2/raw bases.
func (b *liveBackend) cloneDiskVolume(srcPath, baseName, format string, linked bool) (string, error) {
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return "", errNoConn
	}
	srcVol, err := l.StorageVolLookupByPath(srcPath)
	if err != nil {
		return "", fmt.Errorf("%w: disk %q is not a libvirt storage volume and cannot be cloned", vp.ErrUnsupported, srcPath)
	}
	pool, err := l.StoragePoolLookupByVolume(srcVol)
	if err != nil {
		b.fail(err)
		return "", mapLibvirtErr(err)
	}
	_, capBytes, _, err := l.StorageVolGetInfo(srcVol)
	if err != nil {
		b.fail(err)
		return "", mapLibvirtErr(err)
	}
	if format != "raw" {
		format = "qcow2"
	}
	ext := ".qcow2"
	if format == "raw" && !linked {
		ext = ".img"
	}
	name := uniqueVolName(l, pool, safeVolBase(baseName)+ext)

	var newVol libvirt.StorageVol
	if linked {
		var sb strings.Builder
		fmt.Fprintf(&sb, "<volume>\n  <name>%s</name>\n", xmlEscape(name))
		fmt.Fprintf(&sb, "  <capacity unit='bytes'>%d</capacity>\n", capBytes)
		fmt.Fprintf(&sb, "  <target><format type='qcow2'/></target>\n")
		fmt.Fprintf(&sb, "  <backingStore><path>%s</path><format type='%s'/></backingStore>\n",
			xmlEscape(srcPath), xmlEscape(format))
		fmt.Fprintf(&sb, "</volume>\n")
		newVol, err = l.StorageVolCreateXML(pool, sb.String(), 0)
	} else {
		newVol, err = l.StorageVolCreateXMLFrom(pool, renderVolumeXML(name, format, capBytes), srcVol, 0)
	}
	if err != nil {
		b.fail(err)
		return "", fmt.Errorf("clone disk %q: %w", srcPath, mapLibvirtErr(err))
	}
	path, err := l.StorageVolGetPath(newVol)
	if err != nil {
		b.fail(err)
		_ = l.StorageVolDelete(newVol, libvirt.StorageVolDeleteNormal)
		return "", mapLibvirtErr(err)
	}
	return path, nil
}

// cloneDiskVolumeCtx is cloneDiskVolume honouring ctx. libvirt offers no way to
// interrupt a volume copy, so on cancellation the call returns at once and the
// copy is deleted as soon as libvirt finishes it — the caller never keeps (or
// leaks) a volume it was told failed.
func (b *liveBackend) cloneDiskVolumeCtx(ctx context.Context, srcPath, baseName, format string, linked bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	type result struct {
		path string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		path, err := b.cloneDiskVolume(srcPath, baseName, format, linked)
		done <- result{path, err}
	}()
	select {
	case r := <-done:
		return r.path, r.err
	case <-ctx.Done():
		go func() {
			if r := <-done; r.err == nil {
				_ = b.deleteVolumeByPath(r.path)
			}
		}()
		return "", ctx.Err()
	}
}
