// live_backup.go: changed-block-tracking backup (IncrementalBackuper) on libvirt's
// backup API: DomainBackupBegin in PUSH mode with a checkpoint (qcow2 dirty
// bitmap). A FULL backup copies every disk and starts tracking; an INCREMENTAL
// one copies only the blocks written since a previous checkpoint.
package kvm

import (
	"context"
	"encoding/xml"
	"fmt"
	"sort"
	"strings"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func hasSerialConsole(raw string) bool {
	return strings.Contains(raw, "<serial ") || strings.Contains(raw, "<console ")
}

func timeAfterConsoleOpen() <-chan time.Time { return time.After(300 * time.Millisecond) }

// renderBackupXML builds the <domainbackup> (push mode) for the chosen disks.
// targets maps a disk target dev to the image file receiving its backup; every
// other disk of the domain is excluded explicitly.
func renderBackupXML(since string, allDisks []string, targets map[string]string) string {
	var sb strings.Builder
	sb.WriteString("<domainbackup mode='push'>\n")
	if since != "" {
		fmt.Fprintf(&sb, "  <incremental>%s</incremental>\n", xmlEscape(since))
	}
	sb.WriteString("  <disks>\n")
	for _, name := range allDisks {
		if path, ok := targets[name]; ok {
			fmt.Fprintf(&sb, "    <disk name='%s' backup='yes' type='file'>\n      <driver type='qcow2'/>\n      <target file='%s'/>\n    </disk>\n", xmlEscape(name), xmlEscape(path))
		} else {
			fmt.Fprintf(&sb, "    <disk name='%s' backup='no'/>\n", xmlEscape(name))
		}
	}
	sb.WriteString("  </disks>\n</domainbackup>\n")
	return sb.String()
}

// renderCheckpointXML builds the <domaincheckpoint> created with a backup.
func renderCheckpointXML(name string, allDisks []string, tracked map[string]string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "<domaincheckpoint>\n  <name>%s</name>\n  <disks>\n", xmlEscape(name))
	for _, d := range allDisks {
		if _, ok := tracked[d]; ok {
			fmt.Fprintf(&sb, "    <disk name='%s' checkpoint='bitmap'/>\n", xmlEscape(d))
		} else {
			fmt.Fprintf(&sb, "    <disk name='%s' checkpoint='no'/>\n", xmlEscape(d))
		}
	}
	sb.WriteString("  </disks>\n</domaincheckpoint>\n")
	return sb.String()
}

// allDiskTargets lists every <disk> target dev of a domain XML (CD-ROMs included:
// the backup XML must mention them to exclude them).
func allDiskTargets(raw string) []string {
	var dx domainXML
	var out []string
	if err := xml.Unmarshal([]byte(raw), &dx); err == nil {
		for _, dk := range dx.Devices.Disks {
			if dk.Target.Dev != "" {
				out = append(out, dk.Target.Dev)
			}
		}
	}
	return out
}

// backup runs a full or incremental backup and waits for it to finish.
func (b *liveBackend) backup(ctx context.Context, uuid string, req vp.BackupRequest) (*vp.BackupResult, error) {
	if !nameRe.MatchString(req.Checkpoint) {
		return nil, invalid("a backup needs a checkpoint name (letters, digits, . _ -), got %q", req.Checkpoint)
	}
	if req.Since != "" && !nameRe.MatchString(req.Since) {
		return nil, invalid("bad checkpoint name %q", req.Since)
	}
	if req.Since == req.Checkpoint {
		return nil, invalid("the new checkpoint must have a different name than the one it is incremental to")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return nil, errNoConn
		}
		return nil, vp.ErrNotFound
	}
	if !isRunning(l, dom) {
		return nil, fmt.Errorf("%w: checkpoint-based backup needs a running VM (changed blocks are tracked by the running qemu); export the disks of a stopped VM instead", vp.ErrConflict)
	}
	model, raw, err := b.domainModel(l, dom, 0)
	if err != nil {
		return nil, err
	}
	// Existing checkpoints: the new name must be free, Since must exist.
	cps, err := b.listCheckpoints(uuid)
	if err != nil {
		return nil, err
	}
	sinceFound := req.Since == ""
	for _, cp := range cps {
		if cp.Name == req.Checkpoint {
			return nil, fmt.Errorf("%w: checkpoint %q already exists", vp.ErrConflict, req.Checkpoint)
		}
		if cp.Name == req.Since {
			sinceFound = true
		}
	}
	if !sinceFound {
		return nil, fmt.Errorf("%w: checkpoint %q does not exist on this VM; take a full backup first", vp.ErrNotFound, req.Since)
	}
	// Choose the disks.
	want := map[string]bool{}
	for _, id := range req.DiskIDs {
		want[id] = true
	}
	var chosen []libvirtDisk
	for _, dk := range model.Disks {
		if len(want) > 0 && !want[uuid+"-"+dk.Target] && !want[dk.Target] {
			continue
		}
		if dk.Driver != "qcow2" {
			return nil, fmt.Errorf("%w: disk %s is %s; changed-block tracking needs a qcow2 disk", vp.ErrUnsupported, dk.Target, firstNonEmpty(dk.Driver, "raw"))
		}
		chosen = append(chosen, dk)
	}
	if len(chosen) == 0 {
		return nil, invalid("no disk to back up")
	}
	if len(want) > 0 && len(chosen) != len(want) {
		return nil, fmt.Errorf("%w: some of the requested disks do not exist on this VM", vp.ErrNotFound)
	}
	// Pre-create one target volume per disk, so the backup lands in a pool (and is
	// owned/labelled like any other volume) instead of an arbitrary host path.
	poolName := req.StorageID
	if poolName == "" {
		poolName = "default"
	}
	pool, err := b.poolHandle(poolName)
	if err != nil {
		return nil, err
	}
	if t := b.poolType(l, pool); !isFilePoolType(t) {
		return nil, invalid("backups are written as qcow2 images: pool %q (%s) is not file-backed", poolName, t)
	}
	targets := map[string]string{}
	res := &vp.BackupResult{Checkpoint: req.Checkpoint, Since: req.Since, Incremental: req.Since != ""}
	cleanup := func() {
		for _, p := range targets {
			_ = b.deleteVolumeByPath(p)
		}
	}
	for _, dk := range chosen {
		capBytes := dk.CapBytes
		if capBytes <= 0 {
			if vol, verr := l.StorageVolLookupByPath(dk.Source); verr == nil {
				if _, c, _, ierr := l.StorageVolGetInfo(vol); ierr == nil {
					capBytes = int64(c)
				}
			}
		}
		if capBytes <= 0 {
			cleanup()
			return nil, fmt.Errorf("backup: cannot determine the size of disk %s", dk.Target)
		}
		volName := fmt.Sprintf("%s-%s-%s.backup.qcow2", safeVolBase(dom.Name), dk.Target, safeVolBase(req.Checkpoint))
		path, perr := b.provisionVolumeProv(poolName, volName, capBytes, "qcow2", false)
		if perr != nil {
			cleanup()
			return nil, perr
		}
		targets[dk.Target] = path
	}
	all := allDiskTargets(raw)
	backupXML := renderBackupXML(req.Since, all, targets)
	cpXML := renderCheckpointXML(req.Checkpoint, all, targets)
	if err := l.DomainBackupBegin(dom, backupXML, libvirt.OptString{cpXML}, libvirt.DomainBackupBeginReuseExternal); err != nil {
		b.fail(err)
		cleanup()
		return nil, fmt.Errorf("backup: %w", mapLibvirtErr(err))
	}
	// Wait for the job.
	if err := b.waitBackupJob(ctx, l, dom); err != nil {
		// The checkpoint was created with the job: drop it, the backup is void.
		_ = l.DomainCheckpointDelete(libvirt.DomainCheckpoint{Name: req.Checkpoint, Dom: dom}, 0)
		cleanup()
		return nil, err
	}
	_ = l.StoragePoolRefresh(pool, 0)
	keys := make([]string, 0, len(targets))
	for k := range targets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, target := range keys {
		bd := vp.BackupDisk{DiskID: uuid + "-" + target, Path: targets[target]}
		if vol, verr := l.StorageVolLookupByPath(targets[target]); verr == nil {
			if _, _, phys, ierr := l.StorageVolGetInfoFlags(vol, uint32(libvirt.StorageVolGetPhysical)); ierr == nil {
				bd.SizeBytes = int64(phys)
			}
		}
		res.Disks = append(res.Disks, bd)
	}
	return res, nil
}

// waitBackupJob polls the domain job until the backup ends, then reads its result.
// ctx cancellation aborts the job.
func (b *liveBackend) waitBackupJob(ctx context.Context, l *libvirt.Libvirt, dom libvirt.Domain) error {
	for {
		typ, _, err := l.DomainGetJobStats(dom, 0)
		if err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
		if libvirt.DomainJobType(typ) == libvirt.DomainJobNone {
			break
		}
		select {
		case <-ctx.Done():
			_ = l.DomainAbortJob(dom)
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	typ, params, err := l.DomainGetJobStats(dom, libvirt.DomainJobStatsCompleted)
	if err != nil {
		b.fail(err)
		return fmt.Errorf("backup: cannot read the job result: %w", mapLibvirtErr(err))
	}
	success, known, errmsg := false, false, ""
	for _, p := range params {
		switch p.Field {
		case libvirt.DomainJobSuccess:
			known = true
			switch v := p.Value.I.(type) {
			case int32:
				success = v != 0
			case bool:
				success = v
			case uint32:
				success = v != 0
			default:
				success = fmt.Sprintf("%v", v) == "1" || fmt.Sprintf("%v", v) == "true"
			}
		case libvirt.DomainJobErrmsg:
			errmsg = typedParamString(p.Value)
		}
	}
	switch {
	case libvirt.DomainJobType(typ) == libvirt.DomainJobCompleted && (!known || success):
		return nil
	case errmsg != "":
		return fmt.Errorf("backup failed: %s", errmsg)
	default:
		return fmt.Errorf("backup did not complete (job state %d)", typ)
	}
}

// checkpointXML is the subset of <domaincheckpoint> read back.
type checkpointXML struct {
	Name         string `xml:"name"`
	CreationTime int64  `xml:"creationTime"`
	Parent       struct {
		Name string `xml:"name"`
	} `xml:"parent"`
}

func (b *liveBackend) listCheckpoints(uuid string) ([]vp.BackupCheckpoint, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return nil, errNoConn
		}
		return nil, vp.ErrNotFound
	}
	cps, _, err := l.DomainListAllCheckpoints(dom, 1, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	out := make([]vp.BackupCheckpoint, 0, len(cps))
	for _, cp := range cps {
		bc := vp.BackupCheckpoint{Name: cp.Name}
		if raw, xerr := l.DomainCheckpointGetXMLDesc(cp, uint32(libvirt.DomainCheckpointXMLNoDomain)); xerr == nil {
			var cx checkpointXML
			if xml.Unmarshal([]byte(raw), &cx) == nil {
				bc.ParentID = cx.Parent.Name
				if cx.CreationTime > 0 {
					bc.CreatedAt = time.Unix(cx.CreationTime, 0).UTC()
				}
			}
		}
		out = append(out, bc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (b *liveBackend) deleteCheckpoint(uuid, name string) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	if err := l.DomainCheckpointDelete(libvirt.DomainCheckpoint{Name: name, Dom: dom}, 0); err != nil {
		var le libvirt.Error
		if errorAs(err, &le) && libvirt.ErrorNumber(le.Code) == libvirt.ErrNoDomainCheckpoint {
			return vp.ErrNotFound
		}
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}
