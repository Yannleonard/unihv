package kvm

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// chainDepth returns the number of backing layers under the VM's first disk.
func chainDepth(t *testing.T, pr *proof, id string) int {
	t.Helper()
	l, dom, _ := pr.live.domainHandle(id)
	chains, _, err := pr.live.diskChains(l, dom)
	if err != nil {
		t.Fatalf("diskChains: %v", err)
	}
	max := 0
	for _, files := range chains {
		if len(files) > max {
			max = len(files)
		}
	}
	return max
}

// sameContent exports the VM's first disk as raw and compares it, guest-visible
// byte for byte, with the reference raw image.
func sameContent(t *testing.T, pr *proof, id, refRaw string) {
	t.Helper()
	d := getVM(t, pr.p, id)
	rc, _, err := pr.p.ExportDisk(pr.ctx, id, d.Disks[0].ID, vp.DiskRaw)
	if err != nil {
		t.Fatalf("ExportDisk: %v", err)
	}
	got := drain(t, rc, "content.raw")
	if out, err := exec.Command(qemuImgPath(t), "compare", "-f", "raw", "-F", "raw", refRaw, got).CombinedOutput(); err != nil {
		t.Fatalf("disk content differs from the reference image: %v: %s", err, out)
	}
}

func proofVolumes(t *testing.T, pr *proof) []string {
	t.Helper()
	vols, err := pr.p.ListVolumes(pr.ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, v := range vols {
		if strings.HasPrefix(v.Name, pr.prefix) {
			out = append(out, v.Name)
		}
	}
	return out
}

// TestReal_Snapshots proves the snapshot semantics on a RUNNING qemu VM:
// a quiesced snapshot is refused when the guest cannot be frozen (and nothing is
// snapshotted), best effort says what it did, memory snapshots revert to a running
// VM, external (disk-only) snapshots build an overlay chain, and consolidation
// merges that chain back (through snapshot deletion AND through an active block
// commit) without changing the disk's content.
func TestReal_Snapshots(t *testing.T) {
	pr := realProof(t, "snap")
	id, refRaw := pr.bootVM("vm", true, nil)
	defer pr.deleteVM(id)
	list := func() []vp.Snapshot {
		t.Helper()
		s, err := pr.p.ListSnapshots(pr.ctx, id)
		if err != nil {
			t.Fatalf("ListSnapshots: %v", err)
		}
		return s
	}

	// --- quiesce: the truth, never a silent downgrade ---
	_, err := pr.p.Snapshot(pr.ctx, id, vp.SnapshotOptions{Name: "q-strict", Quiesce: true})
	if !errors.Is(err, vp.ErrConflict) || !strings.Contains(err.Error(), "quiesced") {
		t.Fatalf("a quiesced snapshot of a VM with no guest agent must be refused (ErrConflict), got %v", err)
	}
	if n := len(list()); n != 0 {
		t.Fatalf("the refused quiesced snapshot left %d snapshot(s) behind", n)
	}
	for _, diskOnly := range []bool{false, true} {
		if _, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "q-strict2", Quiesce: true, DiskOnly: diskOnly}); !errors.Is(err, vp.ErrConflict) {
			t.Fatalf("SnapshotEx quiesce (diskOnly=%v) without agent must be ErrConflict, got %v", diskOnly, err)
		}
	}
	if n := len(list()); n != 0 || chainDepth(t, pr, id) != 0 {
		t.Fatalf("refused quiesced snapshots left state behind: %d snapshots, chain depth %d", n, chainDepth(t, pr, id))
	}
	res, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "q-best", Quiesce: true, QuiesceBestEffort: true})
	if err != nil {
		t.Fatalf("best-effort quiesced snapshot: %v", err)
	}
	if res.Quiesced || !strings.Contains(res.Note, "not quiesced") || res.Snapshot.Name != "q-best" {
		t.Fatalf("best effort must report it did NOT quiesce: %+v", res)
	}

	// --- memory snapshot: full system checkpoint, revert resumes a running VM ---
	if !res.Snapshot.HasMemory || res.Snapshot.DiskOnly || res.Snapshot.External {
		t.Fatalf("a default snapshot of a running VM is an internal checkpoint with memory: %+v", res.Snapshot)
	}
	if _, err := pr.p.Snapshot(pr.ctx, id, vp.SnapshotOptions{Name: "mem", Memory: true, Description: "with <memory>"}); err != nil {
		t.Fatalf("memory snapshot: %v", err)
	}
	var mem vp.Snapshot
	for _, s := range list() {
		if s.Name == "mem" {
			mem = s
		}
	}
	if !mem.HasMemory || mem.ParentID != "q-best" || mem.Description != "with <memory>" || !mem.IsCurrent {
		t.Fatalf("memory snapshot read back: %+v", mem)
	}
	if _, err := pr.p.RevertSnapshot(pr.ctx, id, "q-best"); err != nil {
		t.Fatalf("RevertSnapshot: %v", err)
	}
	if st := getVM(t, pr.p, id).State; st != vp.StateRunning {
		t.Fatalf("reverting to a memory snapshot must leave the VM running, got %s", st)
	}
	for _, s := range []string{"mem", "q-best"} {
		if _, err := pr.p.DeleteSnapshot(pr.ctx, id, s); err != nil {
			t.Fatalf("DeleteSnapshot %s: %v", s, err)
		}
	}
	if _, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "bad", Memory: true, External: true}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("memory + external must be ErrInvalidSpec, got %v", err)
	}

	// --- external disk-only snapshots: an overlay chain ---
	base := getVM(t, pr.p, id).Disks[0].Path
	volsBefore := len(proofVolumes(t, pr))
	ext1, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "ext1", External: true})
	if err != nil {
		t.Fatalf("external snapshot: %v", err)
	}
	if !ext1.Snapshot.External || !ext1.Snapshot.DiskOnly || ext1.Snapshot.HasMemory {
		t.Fatalf("external snapshot read back: %+v", ext1.Snapshot)
	}
	ext2, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "ext2", DiskOnly: true})
	if err != nil {
		t.Fatalf("disk-only snapshot of a running VM: %v", err)
	}
	if !ext2.Snapshot.External || !ext2.Snapshot.DiskOnly || ext2.Snapshot.ParentID != "ext1" {
		t.Fatalf("a disk-only snapshot of a running qemu VM is external: %+v", ext2.Snapshot)
	}
	if depth := chainDepth(t, pr, id); depth != 2 {
		t.Fatalf("two external snapshots must leave a 2-layer backing chain, got %d", depth)
	}
	if now := getVM(t, pr.p, id).Disks[0].Path; now == base {
		t.Fatalf("after an external snapshot the VM must run on an overlay, still on %s", now)
	}
	if n := len(proofVolumes(t, pr)); n != volsBefore+2 {
		t.Fatalf("expected 2 overlay volumes, the pool went from %d to %d proof volumes", volsBefore, n)
	}
	// Exporting from the overlay still yields the full disk (chain flattened).
	sameContent(t, pr, id, refRaw)

	// --- consolidate #1: libvirt merges each external snapshot ---
	if _, err := pr.p.ConsolidateDisks(pr.ctx, id); err != nil {
		t.Fatalf("ConsolidateDisks: %v", err)
	}
	if n := len(list()); n != 0 {
		t.Fatalf("consolidation left %d snapshot(s): %+v", n, list())
	}
	if depth := chainDepth(t, pr, id); depth != 0 {
		t.Fatalf("consolidation left a backing chain of %d layer(s)", depth)
	}
	if vols := proofVolumes(t, pr); len(vols) != volsBefore {
		t.Fatalf("consolidation left overlay volumes behind (%d before, now %v)", volsBefore, vols)
	}
	sameContent(t, pr, id, refRaw)

	// --- consolidate #2: an overlay no snapshot accounts for -> active block commit ---
	if _, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "orphan", External: true}); err != nil {
		t.Fatalf("external snapshot: %v", err)
	}
	l, dom, _ := pr.live.domainHandle(id)
	pr.own(dom.Name)
	if err := l.DomainSnapshotDelete(libvirt.DomainSnapshot{Name: "orphan", Dom: dom}, libvirt.DomainSnapshotDeleteMetadataOnly); err != nil {
		t.Fatalf("drop snapshot metadata: %v", err)
	}
	if depth := chainDepth(t, pr, id); depth != 1 || len(list()) != 0 {
		t.Fatalf("setup: want a 1-layer chain with no snapshot, got depth %d / %d snapshots", depth, len(list()))
	}
	if _, err := pr.p.ConsolidateDisks(pr.ctx, id); err != nil {
		t.Fatalf("ConsolidateDisks (block commit): %v", err)
	}
	if depth := chainDepth(t, pr, id); depth != 0 {
		t.Fatalf("active block commit left a backing chain of %d layer(s)", depth)
	}
	if vols := proofVolumes(t, pr); len(vols) != volsBefore {
		t.Fatalf("the block commit left the merged overlay behind (%d before, now %v)", volsBefore, vols)
	}
	sameContent(t, pr, id, refRaw)
	// A consolidated VM is a no-op to consolidate again.
	if _, err := pr.p.ConsolidateDisks(pr.ctx, id); err != nil {
		t.Fatalf("ConsolidateDisks on a flat VM: %v", err)
	}

	// --- stopped VM ---
	pr.own(dom.Name)
	if err := l.DomainDestroy(dom); err != nil {
		t.Fatal(err)
	}
	if _, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "nomem", Memory: true}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("a memory snapshot of a stopped VM must be ErrConflict, got %v", err)
	}
	if _, err := pr.p.Snapshot(pr.ctx, id, vp.SnapshotOptions{Name: "q-off", Quiesce: true}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("a quiesced snapshot of a stopped VM must be ErrConflict, got %v", err)
	}
	off, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "off-ext", External: true})
	if err != nil {
		t.Fatalf("external snapshot of a stopped VM: %v", err)
	}
	if !off.Snapshot.External || off.Snapshot.HasMemory {
		t.Fatalf("stopped external snapshot: %+v", off.Snapshot)
	}
	if n := len(proofVolumes(t, pr)); n != volsBefore+1 {
		t.Fatalf("expected one overlay volume for the stopped VM, got %d (was %d)", n, volsBefore)
	}
	// Deleting the VM with its disks removes the WHOLE chain, not just the top layer.
	if _, err := pr.p.DeleteVM(pr.ctx, id, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	if vols := proofVolumes(t, pr); len(vols) != 0 {
		t.Fatalf("DeleteVM(DeleteDisks) left parts of the snapshot chain: %v", vols)
	}
}

// TestReal_LinkedCloneSafety: a linked clone sits on its template's image.
// Consolidating the clone, or deleting it with its disks, must NEVER merge into
// or delete that shared image.
func TestReal_LinkedCloneSafety(t *testing.T) {
	pr := realProof(t, "linked")
	tplID, refRaw := pr.bootVM("tpl", false, nil)
	defer pr.deleteVM(tplID)
	if _, err := pr.p.MarkTemplate(pr.ctx, tplID, true); err != nil {
		t.Fatalf("MarkTemplate: %v", err)
	}
	tplDisk := getVM(t, pr.p, tplID).Disks[0].Path
	sum := func() [32]byte {
		t.Helper()
		data, err := os.ReadFile(pr.downloadVol(tplDisk))
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(data)
	}
	before := sum()

	task, err := pr.p.Clone(pr.ctx, tplID, vp.CloneSpec{Name: pr.name("clone"), Linked: true})
	if err != nil {
		t.Fatalf("linked Clone: %v", err)
	}
	id := task.EntityID
	defer pr.deleteVM(id)
	cloneDisk := getVM(t, pr.p, id).Disks[0].Path
	if cloneDisk == tplDisk {
		t.Fatal("the linked clone uses the template's own image")
	}
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatalf("start the linked clone: %v", err)
	}
	if depth := chainDepth(t, pr, id); depth != 1 {
		t.Fatalf("a linked clone has exactly one backing layer (the template), got %d", depth)
	}
	// The clone writes to ITS overlay, then gets an overlay no snapshot accounts for.
	pr.guestWriteSector(id)
	if _, err := pr.p.SnapshotEx(pr.ctx, id, vp.SnapshotRequest{Name: "s1", External: true}); err != nil {
		t.Fatalf("external snapshot: %v", err)
	}
	l, dom, _ := pr.live.domainHandle(id)
	pr.own(dom.Name)
	if err := l.DomainSnapshotDelete(libvirt.DomainSnapshot{Name: "s1", Dom: dom}, libvirt.DomainSnapshotDeleteMetadataOnly); err != nil {
		t.Fatal(err)
	}
	if depth := chainDepth(t, pr, id); depth != 2 {
		t.Fatalf("setup: want overlay -> clone image -> template, got depth %d", depth)
	}
	if _, err := pr.p.ConsolidateDisks(pr.ctx, id); err != nil {
		t.Fatalf("ConsolidateDisks: %v", err)
	}
	if depth := chainDepth(t, pr, id); depth != 1 {
		t.Fatalf("consolidation must merge the clone's own overlay and STOP at the template: depth %d", depth)
	}
	if now := getVM(t, pr.p, id).Disks[0].Path; now != cloneDisk {
		t.Fatalf("after consolidation the clone must run on its own image %s, not %s", cloneDisk, now)
	}
	if sum() != before {
		t.Fatal("consolidating a linked clone MODIFIED the template's image")
	}
	// The clone still holds what its guest wrote; the template does not.
	rc, _, err := pr.p.ExportDisk(pr.ctx, id, getVM(t, pr.p, id).Disks[0].ID, vp.DiskRaw)
	if err != nil {
		t.Fatalf("ExportDisk: %v", err)
	}
	raw, err := os.ReadFile(drain(t, rc, "clone.raw"))
	if err != nil {
		t.Fatal(err)
	}
	off := guestWriteLBA * 512
	if raw[off] != guestWritePattern || raw[off+511] != guestWritePattern {
		t.Fatal("the clone lost the data its guest wrote")
	}
	ref, _ := os.ReadFile(refRaw)
	if !bytes.Equal(raw[:off], ref[:off]) {
		t.Fatal("the clone no longer reads the template's content below its own writes")
	}
	// Deleting the clone with its disks leaves the template untouched.
	if _, err := pr.p.DeleteVM(pr.ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM clone: %v", err)
	}
	if volExists(pr.live, cloneDisk) {
		t.Error("the clone's own image survived DeleteVM(DeleteDisks)")
	}
	if !volExists(pr.live, tplDisk) || sum() != before {
		t.Fatal("deleting a linked clone removed or changed the template's image")
	}
}
