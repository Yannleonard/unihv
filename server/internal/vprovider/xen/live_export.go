// live_export.go streams a VM disk out of XAPI through the documented raw/VHD VDI
// export handler
//
//	GET /export_raw_vdi?vdi=<VDI uuid>&format=vhd|raw
//
// which yields a real, single-disk image in the requested format (what a V2V /
// backup pipeline needs) — NOT the XVA archive of /export. Rules:
//   - only the formats XAPI can produce (vhd, raw) are served; any other format is
//     ErrUnsupported, never a mislabelled stream;
//   - the VM must have exactly one virtual disk (the contract returns one stream);
//   - a VM that is not halted is exported from a temporary snapshot (XAPI cannot
//     export a VDI that is attached read-write); the snapshot is removed when the
//     stream is closed;
//   - the stream uses the no-total-timeout HTTP client, so an export is never cut
//     after a fixed time: only the caller's context ends it.
package xen

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"sync"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// exportDisk returns the VM's single disk as a stream in the given format and the
// stream length when XAPI announces it (else 0).
func (b *liveBackend) exportDisk(ctx context.Context, vm string, format vp.DiskFormat) (io.ReadCloser, int64, error) {
	var xapiFormat string
	switch format {
	case vp.DiskVHD:
		xapiFormat = "vhd"
	case vp.DiskRaw:
		xapiFormat = "raw"
	default:
		return nil, 0, unsupported("XAPI exports disks as vhd or raw, not %s", format)
	}
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return nil, 0, err
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return nil, 0, vp.ErrNotFound
	}
	vdis, err := b.vmDiskVDIs(ctx, rec)
	if err != nil {
		return nil, 0, err
	}
	switch len(vdis) {
	case 0:
		return nil, 0, conflict("the VM has no virtual disk to export")
	case 1:
	default:
		return nil, 0, unsupported("the VM has %d disks; a single-stream export carries exactly one", len(vdis))
	}
	vdi := vdis[0]
	cleanup := func() error { return nil }
	if xapiPowerState(rec.field("power_state").text()) != psHalted {
		name := fmt.Sprintf("unihv-export-%d", time.Now().UTC().UnixNano())
		snap, err := b.refCall(ctx, "VM.snapshot", xmlrpcString(vm), xmlrpcString(name))
		if err != nil {
			return nil, 0, fmt.Errorf("export: snapshot of the running VM failed: %w", err)
		}
		cleanup = func() error {
			cctx, cancel := cleanupCtx(ctx)
			defer cancel()
			return b.deleteSnapshot(cctx, vm, snap)
		}
		srec, err := b.record(ctx, "VM", snap)
		if err == nil {
			vdis, err = b.vmDiskVDIs(ctx, srec)
		}
		if err == nil && len(vdis) != 1 {
			err = fmt.Errorf("xen: export snapshot has %d disks, expected 1", len(vdis))
		}
		if err != nil {
			return nil, 0, withCleanup(err, cleanup)
		}
		vdi = vdis[0]
	}
	vrec, err := b.record(ctx, "VDI", vdi)
	if err != nil {
		return nil, 0, withCleanup(err, cleanup)
	}
	q := url.Values{}
	q.Set("vdi", vrec.field("uuid").text())
	q.Set("format", xapiFormat)
	resp, err := b.httpGet(ctx, "/export_raw_vdi", q)
	if err != nil {
		return nil, 0, withCleanup(err, cleanup)
	}
	size := resp.ContentLength
	if size < 0 {
		size = 0 // chunked stream: length unknown
	}
	return &exportStream{ReadCloser: resp.Body, cleanup: cleanup}, size, nil
}

// withCleanup runs cleanup and reports its failure alongside the original error.
func withCleanup(err error, cleanup func() error) error {
	if cerr := cleanup(); cerr != nil {
		return fmt.Errorf("%w (and the temporary export snapshot was not removed: %v)", err, cerr)
	}
	return err
}

// exportStream is the export body; closing it also removes the temporary snapshot.
type exportStream struct {
	io.ReadCloser
	cleanup func() error
	once    sync.Once
	err     error
}

func (s *exportStream) Close() error {
	s.once.Do(func() {
		s.err = s.ReadCloser.Close()
		if cerr := s.cleanup(); cerr != nil && s.err == nil {
			s.err = fmt.Errorf("xen: export finished but the temporary snapshot was not removed: %w", cerr)
		}
	})
	return s.err
}
