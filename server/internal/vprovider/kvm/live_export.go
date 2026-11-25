// live_export.go: REAL disk export, disk by disk. A disk is streamed straight from
// its storage when no conversion is needed (no temporary copy at all); a format
// conversion goes through qemu-img in the staging directory (UNIHV_STAGING_DIR).
// File, block (LVM / iSCSI) and pool-volume disks are supported; a disk that
// cannot be exported faithfully is refused with the reason.
package kvm

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// exportDisk is the single-stream export behind ExportVM. A VM with several disks
// is refused: one stream can only carry one disk, and reporting the VM as exported
// with its first disk alone would be a false success.
func (b *liveBackend) exportDisk(uuid string, format vp.DiskFormat) (io.ReadCloser, int64, error) {
	return b.exportDiskCtx(context.Background(), uuid, "", format)
}

// qemuFormatOf maps a libvirt driver type to a qemu-img format token.
func qemuFormatOf(driver string) string {
	switch driver {
	case "", "qcow2":
		return "qcow2"
	case "vhd":
		return "vpc"
	default:
		return driver
	}
}

// volumeBacking reports whether a volume has a backing image (overlay).
func volumeBacking(l *libvirt.Libvirt, vol libvirt.StorageVol) bool {
	raw, err := l.StorageVolGetXMLDesc(vol, 0)
	if err != nil {
		return false
	}
	var vx struct {
		Backing struct {
			Path string `xml:"path"`
		} `xml:"backingStore"`
	}
	return xml.Unmarshal([]byte(raw), &vx) == nil && strings.TrimSpace(vx.Backing.Path) != ""
}

// exportDiskCtx exports one disk (diskID "" = the VM's only disk) converted to
// format. It returns the stream and its length (0 when streamed without one).
func (b *liveBackend) exportDiskCtx(ctx context.Context, uuid, diskID string, format vp.DiskFormat) (io.ReadCloser, int64, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return nil, 0, errNoConn
		}
		return nil, 0, vp.ErrNotFound
	}
	model, _, err := b.domainModel(l, dom, 0)
	if err != nil {
		return nil, 0, err
	}
	var dk *libvirtDisk
	if diskID == "" {
		switch len(model.Disks) {
		case 0:
			return nil, 0, errNoRealDisk
		case 1:
			dk = &model.Disks[0]
		default:
			return nil, 0, fmt.Errorf("%w: this VM has %d disks and a single export stream carries only one; export each disk separately (per-disk export)", vp.ErrUnsupported, len(model.Disks))
		}
	} else {
		for i := range model.Disks {
			d := &model.Disks[i]
			if diskID == uuid+"-"+d.Target || diskID == d.Target || (d.Source != "" && diskID == d.Source) {
				dk = d
				break
			}
		}
		if dk == nil {
			return nil, 0, vp.ErrNotFound
		}
	}
	if dk.Source == "" {
		return nil, 0, errNoRealDisk
	}
	if dk.Encrypted {
		return nil, 0, fmt.Errorf("%w: disk %s is encrypted (LUKS); exporting it would need its key outside the hypervisor", vp.ErrUnsupported, dk.Target)
	}
	srcFmt := qemuFormatOf(dk.Driver)
	toTok := qemuExportFormat(format)
	srcType := dk.SrcType
	if srcType == "" {
		srcType = "file"
	}

	// Resolve the libvirt volume behind the disk (when it is one).
	var vol libvirt.StorageVol
	haveVol := false
	switch srcType {
	case "volume":
		pool, perr := b.poolHandleStrict(dk.Pool)
		if perr != nil {
			return nil, 0, perr
		}
		v, verr := l.StorageVolLookupByName(pool, dk.Source)
		if verr != nil {
			return nil, 0, fmt.Errorf("export: volume %s/%s not found: %w", dk.Pool, dk.Source, mapLibvirtErr(verr))
		}
		vol, haveVol = v, true
	case "network":
		if ns, ok := parseNetDiskURL(dk.Source); ok {
			if v, verr := l.StorageVolLookupByKey(ns.name); verr == nil {
				vol, haveVol = v, true
			}
		}
	default:
		if v, verr := l.StorageVolLookupByPath(dk.Source); verr == nil {
			vol, haveVol = v, true
		}
	}

	// Is the source readable from THIS process (app co-located with the storage)?
	localSrc := ""
	switch srcType {
	case "file", "block":
		if _, serr := os.Stat(dk.Source); serr == nil {
			localSrc = dk.Source
		}
	case "network":
		localSrc = qemuNetURL(dk.Source)
	}
	chained := haveVol && volumeBacking(l, vol)

	// (1) No conversion needed and no backing chain: stream the bytes as they are.
	if srcFmt == toTok && !chained && srcType != "network" {
		// A stopped VM's image file readable from here is simply opened.
		if localSrc != "" && srcType == "file" && !isRunning(l, dom) {
			if f, err := os.Open(localSrc); err == nil {
				if fi, serr := f.Stat(); serr == nil {
					return f, fi.Size(), nil
				}
				_ = f.Close()
			}
		}
		if haveVol && (localSrc == "" || !isRunning(l, dom)) {
			return b.streamVolume(ctx, l, vol)
		}
	}

	// (2) Conversion: qemu-img reads the source directly when it can see it.
	qemuImg, err := exec.LookPath("qemu-img")
	if err != nil {
		return nil, 0, fmt.Errorf("%w: converting a disk to %s needs the qemu-img tool, which is not installed where UniHV runs", vp.ErrUnsupported, format)
	}
	tmpDir, err := os.MkdirTemp(stagingDir(), "unihv-export-*")
	if err != nil {
		return nil, 0, err
	}
	outPath := filepath.Join(tmpDir, "disk."+toTok)
	if localSrc != "" {
		// -U: shared lock, so a RUNNING VM's disk can be read (crash-consistent copy).
		// The source format is given explicitly (never probed from guest-writable data).
		cmd := exec.CommandContext(ctx, qemuImg, "convert", "-U", "-f", srcFmt, "-O", toTok, localSrc, outPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			os.RemoveAll(tmpDir)
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			return nil, 0, fmt.Errorf("qemu-img export convert failed: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return openExport(outPath, tmpDir)
	}

	// (3) Remote storage: pull the volume over the libvirt stream, then convert.
	if !haveVol {
		os.RemoveAll(tmpDir)
		return nil, 0, fmt.Errorf("%w: disk %s (%s) is neither a libvirt storage volume nor readable from where UniHV runs", vp.ErrUnsupported, dk.Target, dk.Source)
	}
	if chained {
		os.RemoveAll(tmpDir)
		return nil, 0, fmt.Errorf("%w: disk %s is an overlay on a backing image and the storage is not readable from where UniHV runs; consolidate the VM's disks first", vp.ErrConflict, dk.Target)
	}
	srcCopy := filepath.Join(tmpDir, "src.img")
	if err := b.downloadVolume(ctx, l, vol, srcCopy); err != nil {
		os.RemoveAll(tmpDir)
		return nil, 0, err
	}
	cmd := exec.CommandContext(ctx, qemuImg, "convert", "-f", srcFmt, "-O", toTok, srcCopy, outPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.RemoveAll(tmpDir)
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, fmt.Errorf("qemu-img export convert (rpc) failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	_ = os.Remove(srcCopy)
	return openExport(outPath, tmpDir)
}

// qemuNetURL turns a network disk URL into what qemu-img opens ("" = unsupported).
func qemuNetURL(src string) string {
	ns, ok := parseNetDiskURL(src)
	if !ok {
		return ""
	}
	switch ns.protocol {
	case "rbd":
		var mons []string
		for _, h := range ns.hosts {
			if h.port != "" {
				mons = append(mons, h.name+`\:`+h.port)
			} else {
				mons = append(mons, h.name)
			}
		}
		return "rbd:" + ns.name + ":mon_host=" + strings.Join(mons, ";")
	case "iscsi", "nbd":
		h := ns.hosts[0]
		host := h.name
		if h.port != "" {
			host += ":" + h.port
		}
		return ns.protocol + "://" + host + "/" + ns.name
	}
	return ""
}

// ctxWriter fails writes once ctx is done, which aborts a libvirt download.
type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}

// ctxReader fails reads once ctx is done, which aborts a libvirt upload.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// streamVolume returns the volume's bytes as a stream fed by StorageVolDownload —
// no temporary file. The length is the volume's physical size when libvirt
// reports it.
func (b *liveBackend) streamVolume(ctx context.Context, l *libvirt.Libvirt, vol libvirt.StorageVol) (io.ReadCloser, int64, error) {
	size := int64(0)
	if typ, _, phys, err := l.StorageVolGetInfoFlags(vol, uint32(libvirt.StorageVolGetPhysical)); err == nil {
		size = int64(phys)
		_ = typ
	}
	// The download runs on its own connection (see sideConn): the consumer may be
	// slow, or call the provider again before reading, without stalling it.
	sl, closeSide, err := b.sideConn()
	if err != nil {
		return nil, 0, err
	}
	pr, pw := io.Pipe()
	sctx, cancelCtx := context.WithCancel(ctx)
	cancel := func() { cancelCtx(); closeSide() }
	go func() {
		defer closeSide()
		err := sl.StorageVolDownload(vol, ctxWriter{sctx, pw}, 0, 0, 0)
		if err != nil {
			// A failure here is the side connection's: it says nothing about the
			// health of the provider's main connection.
			_ = pw.CloseWithError(fmt.Errorf("export: volume download failed: %w", err))
			return
		}
		_ = pw.Close()
	}()
	return &pipeExport{PipeReader: pr, cancel: cancel}, size, nil
}

// pipeExport closes the pipe and stops the download when the consumer is done.
type pipeExport struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (p *pipeExport) Close() error {
	p.cancel()
	return p.PipeReader.Close()
}

// downloadVolume pulls a whole volume into a local file over the libvirt stream.
func (b *liveBackend) downloadVolume(ctx context.Context, l *libvirt.Libvirt, vol libvirt.StorageVol, dstPath string) error {
	dst, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	if err := l.StorageVolDownload(vol, ctxWriter{ctx, dst}, 0, 0, 0); err != nil {
		_ = dst.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.fail(err)
		return fmt.Errorf("export: StorageVolDownload stream failed for %q: %w", vol.Name, mapLibvirtErr(err))
	}
	return dst.Close()
}

// downloadVolumeRPC streams the volume identified by its host path (a libvirt
// lookup KEY) into dstPath on the local filesystem.
func (b *liveBackend) downloadVolumeRPC(l *libvirt.Libvirt, srcPath, dstPath string) error {
	vol, err := l.StorageVolLookupByPath(srcPath)
	if err != nil {
		b.fail(err)
		return fmt.Errorf("export: storage volume not found for %q over RPC: %w", srcPath, mapLibvirtErr(err))
	}
	return b.downloadVolume(context.Background(), l, vol, dstPath)
}

// openExport opens a freshly-produced export file and wraps it so closing the
// reader also removes the working temp dir.
func openExport(outPath, tmpDir string) (io.ReadCloser, int64, error) {
	f, err := os.Open(outPath)
	if err != nil {
		os.RemoveAll(tmpDir)
		return nil, 0, err
	}
	fi, _ := f.Stat()
	size := int64(0)
	if fi != nil {
		size = fi.Size()
	}
	return &cleanupReadCloser{f: f, dir: tmpDir}, size, nil
}

// qemuExportFormat maps a DiskFormat to a qemu-img -O token.
func qemuExportFormat(f vp.DiskFormat) string {
	switch f {
	case vp.DiskVMDK:
		return "vmdk"
	case vp.DiskRaw:
		return "raw"
	case vp.DiskVHDX:
		return "vhdx"
	case vp.DiskVHD:
		return "vpc"
	default:
		return "qcow2"
	}
}

// cleanupReadCloser removes a temp dir when the underlying file is closed.
type cleanupReadCloser struct {
	f   *os.File
	dir string
}

func (c *cleanupReadCloser) Read(p []byte) (int, error) { return c.f.Read(p) }
func (c *cleanupReadCloser) Close() error {
	err := c.f.Close()
	_ = os.RemoveAll(c.dir)
	return err
}
