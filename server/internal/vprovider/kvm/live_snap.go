// live_snap.go: snapshots with explicit control (memory / disk-only / external /
// quiesced) and disk-chain consolidation. A quiesced snapshot is either REALLY
// quiesced (guest filesystems frozen through qemu-guest-agent) or refused — it
// never silently degrades unless the caller asked for best effort, and then the
// result says so.
package kvm

import (
	"context"
	"encoding/xml"
	"fmt"
	"strings"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// snapshotDetailXML is the part of a <domainsnapshot> describing its disks and
// the domain definition captured with it.
type snapshotDetailXML struct {
	Name   string `xml:"name"`
	State  string `xml:"state"`
	Memory struct {
		Snapshot string `xml:"snapshot,attr"`
		File     string `xml:"file,attr"`
	} `xml:"memory"`
	Disks []struct {
		Name     string `xml:"name,attr"`
		Snapshot string `xml:"snapshot,attr"`
		Source   struct {
			File string `xml:"file,attr"`
		} `xml:"source"`
	} `xml:"disks>disk"`
	Domain struct {
		Devices struct {
			Disks []struct {
				Device string `xml:"device,attr"`
				Source struct {
					File string `xml:"file,attr"`
				} `xml:"source"`
			} `xml:"disk"`
		} `xml:"devices"`
	} `xml:"domain"`
}

func (s snapshotDetailXML) external() bool {
	for _, d := range s.Disks {
		if d.Snapshot == "external" {
			return true
		}
	}
	return false
}

// applySnapshotDetail sets the DiskOnly / External flags of a Snapshot.
func applySnapshotDetail(s *vp.Snapshot, raw string) {
	var sx snapshotDetailXML
	if err := xml.Unmarshal([]byte(raw), &sx); err != nil {
		return
	}
	s.External = sx.external()
	if strings.EqualFold(sx.State, "disk-snapshot") {
		s.DiskOnly = true
		s.HasMemory = false
	}
}

func (b *liveBackend) createSnapshot(uuid string, snap vp.Snapshot, opts vp.SnapshotOptions) error {
	_, err := b.snapshotEx(uuid, vp.SnapshotRequest{
		Name: opts.Name, Description: opts.Description, Memory: opts.Memory, Quiesce: opts.Quiesce,
	})
	return err
}

// snapshotEx creates a snapshot exactly as requested, or fails.
//
//   - default            : libvirt's full-system snapshot (internal). On a running
//     VM it includes the memory; on a stopped one there is none to capture.
//   - DiskOnly / External: disks only. On a running qemu VM a disk-only snapshot is
//     necessarily EXTERNAL (overlay files); External forces overlays when stopped.
//   - Quiesce            : guest filesystems frozen first (qemu-guest-agent). When
//     that is impossible the call fails, unless QuiesceBestEffort is set.
func (b *liveBackend) snapshotEx(uuid string, req vp.SnapshotRequest) (*vp.SnapshotResult, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return nil, errNoConn
		}
		return nil, vp.ErrNotFound
	}
	diskOnly := req.DiskOnly || req.External
	if req.Memory && diskOnly {
		return nil, invalid("a disk-only / external snapshot cannot include the memory")
	}
	st, _, err := l.DomainGetState(dom, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	active := libvirtState(st) == domRunning || libvirtState(st) == domBlocked || libvirtState(st) == domPaused
	running := libvirtState(st) == domRunning || libvirtState(st) == domBlocked
	if req.Memory && !active {
		return nil, fmt.Errorf("%w: the VM is not running, there is no memory state to capture", vp.ErrConflict)
	}
	res := &vp.SnapshotResult{}

	var sb strings.Builder
	sb.WriteString("<domainsnapshot>\n")
	if req.Name != "" {
		fmt.Fprintf(&sb, "  <name>%s</name>\n", xmlEscape(req.Name))
	}
	if req.Description != "" {
		fmt.Fprintf(&sb, "  <description>%s</description>\n", xmlEscape(req.Description))
	}
	var flags libvirt.DomainSnapshotCreateFlags
	if diskOnly {
		flags |= libvirt.DomainSnapshotCreateDiskOnly
		if active {
			flags |= libvirt.DomainSnapshotCreateAtomic
		}
		if req.External {
			model, _, merr := b.domainModel(l, dom, 0)
			if merr != nil {
				return nil, merr
			}
			sb.WriteString("  <disks>\n")
			n := 0
			for _, dk := range model.Disks {
				if dk.SrcType != "" && dk.SrcType != "file" {
					return nil, fmt.Errorf("%w: an external snapshot needs file-backed disks; disk %s is a %s disk", vp.ErrUnsupported, dk.Target, dk.SrcType)
				}
				fmt.Fprintf(&sb, "    <disk name='%s' snapshot='external'/>\n", xmlEscape(dk.Target))
				n++
			}
			sb.WriteString("  </disks>\n")
			if n == 0 {
				return nil, invalid("the VM has no disk to snapshot")
			}
		}
	}
	sb.WriteString("</domainsnapshot>\n")
	xmlDesc := sb.String()

	// Quiescing.
	frozen := false
	if req.Quiesce {
		reason := ""
		switch {
		case !running:
			reason = "the VM is not running"
		case diskOnly:
			// libvirt freezes and thaws around the disk snapshot itself.
			flags |= libvirt.DomainSnapshotCreateQuiesce
		default:
			if _, ferr := l.DomainFsfreeze(dom, nil, 0); ferr != nil {
				reason = friendlyAgentErr(ferr)
			} else {
				frozen = true
			}
		}
		if reason != "" {
			if !req.QuiesceBestEffort {
				return nil, fmt.Errorf("%w: cannot take a quiesced snapshot (%s); no snapshot was taken", vp.ErrConflict, reason)
			}
			res.Note = "not quiesced: " + reason
		}
	}
	thaw := func() error {
		if !frozen {
			return nil
		}
		frozen = false
		_, terr := l.DomainFsthaw(dom, nil, 0)
		return terr
	}

	snap, err := l.DomainSnapshotCreateXML(dom, xmlDesc, uint32(flags))
	if err != nil && flags&libvirt.DomainSnapshotCreateQuiesce != 0 && req.QuiesceBestEffort {
		// The agent did not freeze the guest: best effort allows a crash-consistent one.
		res.Note = "not quiesced: " + friendlyAgentErr(err)
		flags &^= libvirt.DomainSnapshotCreateQuiesce
		snap, err = l.DomainSnapshotCreateXML(dom, xmlDesc, uint32(flags))
	} else if err == nil && (flags&libvirt.DomainSnapshotCreateQuiesce != 0 || frozen) {
		res.Quiesced = true
	}
	if terr := thaw(); terr != nil {
		b.fail(terr)
		return nil, fmt.Errorf("snapshot taken, but the guest filesystems could NOT be thawed (guest I/O is still frozen): %w", mapLibvirtErr(terr))
	}
	if err != nil {
		b.fail(err)
		var le libvirt.Error
		if req.Quiesce && errorAs(err, &le) && (libvirt.ErrorNumber(le.Code) == libvirt.ErrAgentUnresponsive || strings.Contains(strings.ToLower(le.Message), "agent")) {
			return nil, fmt.Errorf("%w: cannot take a quiesced snapshot (%s); no snapshot was taken", vp.ErrConflict, le.Message)
		}
		return nil, mapLibvirtErr(err)
	}
	res.Snapshot = vp.Snapshot{ID: snap.Name, VMID: uuid, Name: snap.Name, Description: req.Description}
	if raw, xerr := l.DomainSnapshotGetXMLDesc(snap, 0); xerr == nil {
		applySnapshotXML(&res.Snapshot, raw)
		applySnapshotDetail(&res.Snapshot, raw)
	}
	if res.Snapshot.External || diskOnly {
		// libvirt created overlay files next to the disks: make them pool volumes.
		b.refreshDiskPools(l, dom)
	}
	if cur, cerr := l.DomainSnapshotIsCurrent(snap, 0); cerr == nil {
		res.Snapshot.IsCurrent = cur != 0
	}
	return res, nil
}

// refreshDiskPools refreshes the pools holding the domain's disks so files libvirt
// created next to them (snapshot overlays) become volumes.
func (b *liveBackend) refreshDiskPools(l *libvirt.Libvirt, dom libvirt.Domain) {
	pools, _, err := l.ConnectListAllStoragePools(1, libvirt.ConnectListStoragePoolsActive)
	if err != nil {
		return
	}
	for _, p := range pools {
		if isFilePoolType(b.poolType(l, p)) {
			_ = l.StoragePoolRefresh(p, 0)
		}
	}
}

// backingXML is the disk chain subset of a LIVE domain XML.
type backingXML struct {
	Devices struct {
		Disks []struct {
			Device string `xml:"device,attr"`
			Source struct {
				File string `xml:"file,attr"`
			} `xml:"source"`
			Target struct {
				Dev string `xml:"dev,attr"`
			} `xml:"target"`
			Backing *backingStoreXML `xml:"backingStore"`
		} `xml:"disk"`
	} `xml:"devices"`
}

type backingStoreXML struct {
	Source struct {
		File string `xml:"file,attr"`
	} `xml:"source"`
	Backing *backingStoreXML `xml:"backingStore"`
}

// diskChains returns, per disk target, the backing files below the active layer.
func (b *liveBackend) diskChains(l *libvirt.Libvirt, dom libvirt.Domain) (map[string][]string, map[string]string, error) {
	raw, err := l.DomainGetXMLDesc(dom, 0)
	if err != nil {
		b.fail(err)
		return nil, nil, mapLibvirtErr(err)
	}
	var bx backingXML
	if err := xml.Unmarshal([]byte(raw), &bx); err != nil {
		return nil, nil, fmt.Errorf("kvm: parse domain XML: %w", err)
	}
	chains, top := map[string][]string{}, map[string]string{}
	for _, dk := range bx.Devices.Disks {
		if dk.Device == "cdrom" || dk.Source.File == "" {
			continue
		}
		top[dk.Target.Dev] = dk.Source.File
		for bs := dk.Backing; bs != nil && bs.Source.File != ""; bs = bs.Backing {
			chains[dk.Target.Dev] = append(chains[dk.Target.Dev], bs.Source.File)
		}
	}
	return chains, top, nil
}

// snapshotFiles returns the image files recorded in the domain's EXTERNAL snapshot
// metadata (each overlay, and the disk the VM was running on when the snapshot was
// taken), so deleting a VM with its disks removes its whole snapshot chain and not
// just the active layer. A backing image the VM merely sits on (the template of a
// linked clone) is never part of it: only files this VM's own snapshots name.
func (b *liveBackend) snapshotFiles(uuid string) []string {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	snaps, _, err := l.DomainListAllSnapshots(dom, 1, 0)
	if err != nil {
		return out
	}
	for _, s := range snaps {
		raw, err := l.DomainSnapshotGetXMLDesc(s, 0)
		if err != nil {
			continue
		}
		var sx snapshotDetailXML
		if xml.Unmarshal([]byte(raw), &sx) != nil || !sx.external() {
			continue
		}
		for _, d := range sx.Disks {
			if d.Snapshot == "external" {
				add(d.Source.File)
			}
		}
		for _, d := range sx.Domain.Devices.Disks {
			if d.Device != "cdrom" {
				add(d.Source.File)
			}
		}
	}
	return out
}

// consolidate merges the overlay chains left by external snapshots back into each
// disk's base image:
//
//  1. every EXTERNAL snapshot is deleted through libvirt, leaf first (libvirt
//     block-commits its overlay into the layer below);
//  2. a chain that remains on a running VM (overlays no snapshot accounts for) is
//     merged with an active DomainBlockCommit + pivot.
//
// It returns the number of layers merged.
func (b *liveBackend) consolidate(ctx context.Context, uuid string) (int, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return 0, errNoConn
		}
		return 0, vp.ErrNotFound
	}
	merged := 0
	before := b.snapshotFiles(uuid)
	// 1. external snapshots, children before parents.
	for pass := 0; pass < 64; pass++ {
		snaps, _, err := l.DomainListAllSnapshots(dom, 1, 0)
		if err != nil {
			b.fail(err)
			return merged, mapLibvirtErr(err)
		}
		parents := map[string]bool{}
		type ext struct {
			s      libvirt.DomainSnapshot
			parent string
		}
		var exts []ext
		for _, s := range snaps {
			raw, err := l.DomainSnapshotGetXMLDesc(s, 0)
			if err != nil {
				continue
			}
			var sx snapshotDetailXML
			var px snapshotXML
			_ = xml.Unmarshal([]byte(raw), &sx)
			_ = xml.Unmarshal([]byte(raw), &px)
			if px.Parent.Name != "" {
				parents[px.Parent.Name] = true
			}
			if sx.external() {
				exts = append(exts, ext{s, px.Parent.Name})
			}
		}
		if len(exts) == 0 {
			break
		}
		progressed := false
		for _, e := range exts {
			if parents[e.s.Name] {
				continue // has children: delete them first
			}
			if err := ctx.Err(); err != nil {
				return merged, err
			}
			if err := l.DomainSnapshotDelete(e.s, 0); err != nil {
				b.fail(err)
				return merged, fmt.Errorf("consolidate: merging snapshot %q failed: %w", e.s.Name, mapLibvirtErr(err))
			}
			merged++
			progressed = true
		}
		if !progressed {
			return merged, fmt.Errorf("%w: external snapshots have internal snapshots as children; delete those first", vp.ErrConflict)
		}
	}
	// 2. leftover chains on a running VM: active block commit + pivot.
	if isRunning(l, dom) {
		chains, tops, err := b.diskChains(l, dom)
		if err != nil {
			return merged, err
		}
		var shared map[string]bool
		for target, files := range chains {
			if len(files) == 0 {
				continue
			}
			// NEVER merge into an image something else depends on (the template of a
			// linked clone, a base shared with another VM): stop just above it.
			if shared == nil {
				if shared, err = b.sharedImages(l, uuid, chains); err != nil {
					return merged, err
				}
			}
			own := 0
			for own < len(files) && !shared[files[own]] {
				own++
			}
			if own == 0 {
				continue // the layer right below the active one is not ours to modify
			}
			base := libvirt.OptString{files[own-1]}
			if err := l.DomainBlockCommit(dom, target, base, nil, 0, libvirt.DomainBlockCommitActive|libvirt.DomainBlockCommitDelete); err != nil {
				// Older libvirt has no DELETE flag: retry without it.
				if err = l.DomainBlockCommit(dom, target, base, nil, 0, libvirt.DomainBlockCommitActive); err != nil {
					b.fail(err)
					return merged, fmt.Errorf("consolidate: block commit of %s failed: %w", target, mapLibvirtErr(err))
				}
			}
			files = files[:own]
			// The old active layer and the layers above the commit base are merged:
			// they are this VM's own overlays and are removed once the pivot is done.
			before = append(before, tops[target])
			before = append(before, files[:own-1]...)
			if err := b.waitBlockJobReadyCtx(ctx, l, dom, target); err != nil {
				_ = l.DomainBlockJobAbort(dom, target, 0)
				return merged, err
			}
			if err := l.DomainBlockJobAbort(dom, target, libvirt.DomainBlockJobAbortPivot); err != nil {
				b.fail(err)
				return merged, mapLibvirtErr(err)
			}
			merged += len(files)
		}
	}
	// Remove the overlay files that are no longer part of any chain.
	b.refreshDiskPools(l, dom)
	inUse := map[string]bool{}
	if chains, top, err := b.diskChains(l, dom); err == nil {
		for _, f := range top {
			inUse[f] = true
		}
		for _, files := range chains {
			for _, f := range files {
				inUse[f] = true
			}
		}
	}
	for _, f := range b.snapshotFiles(uuid) {
		inUse[f] = true
	}
	for _, f := range before {
		if !inUse[f] {
			if _, lerr := l.StorageVolLookupByPath(f); lerr == nil {
				_ = b.deleteVolumeByPath(f)
			}
		}
	}
	return merged, nil
}

// waitBlockJobReadyCtx waits for a mirror/commit block job to reach its ready
// phase, honouring ctx (the caller aborts the job on error).
func (b *liveBackend) waitBlockJobReadyCtx(ctx context.Context, l *libvirt.Libvirt, dom libvirt.Domain, dev string) error {
	deadline := time.Now().Add(30 * time.Minute)
	for {
		found, _, _, cur, end, err := l.DomainGetBlockJobInfo(dom, dev, 0)
		if err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
		if found == 0 || (end > 0 && cur >= end) {
			// No job (it finished instantly), or everything is copied: ready to pivot.
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: block job on %s did not reach ready in time", vp.ErrConflict, dev)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// sharedImages returns the image files of the given chains that something ELSE
// depends on: a disk of another domain, or the backing image of a volume that is
// not part of these chains. Such a file must never be merged into nor deleted.
func (b *liveBackend) sharedImages(l *libvirt.Libvirt, uuid string, chains map[string][]string) (map[string]bool, error) {
	mine := map[string]bool{}
	for _, files := range chains {
		for _, f := range files {
			mine[f] = true
		}
	}
	_, dom, _ := b.domainHandle(uuid)
	if _, top, err := b.diskChains(l, dom); err == nil {
		for _, f := range top {
			mine[f] = true
		}
	}
	shared := map[string]bool{}
	doms, err := b.listDomainsE()
	if err != nil {
		return nil, err
	}
	for _, d := range doms {
		if d.UUID == uuid {
			continue
		}
		for _, dk := range d.Disks {
			shared[dk.Source] = true
		}
	}
	pools, _, err := l.ConnectListAllStoragePools(1, libvirt.ConnectListStoragePoolsActive)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	for _, p := range pools {
		if !isFilePoolType(b.poolType(l, p)) {
			continue
		}
		_ = l.StoragePoolRefresh(p, 0)
		vols, _, err := l.StoragePoolListAllVolumes(p, 1, 0)
		if err != nil {
			continue
		}
		for _, v := range vols {
			raw, err := l.StorageVolGetXMLDesc(v, 0)
			if err != nil {
				continue
			}
			var vx struct {
				Target struct {
					Path string `xml:"path"`
				} `xml:"target"`
				Backing struct {
					Path string `xml:"path"`
				} `xml:"backingStore"`
			}
			if xml.Unmarshal([]byte(raw), &vx) != nil || vx.Backing.Path == "" {
				continue
			}
			if !mine[vx.Target.Path] {
				shared[vx.Backing.Path] = true // a foreign overlay sits on it
			}
		}
	}
	return shared, nil
}
