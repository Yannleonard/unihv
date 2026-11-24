package kvm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// TestRealExportDisk verifies the REAL qemu-img disk export against a live
// libvirt: ExportVM on a single-disk VM yields a real, non-placeholder disk
// image. It exports a VM the test creates itself (never a pre-existing domain).
// Skipped unless UNIHV_LIBVIRT_URI is set and qemu-img is present.
func TestRealExportDisk(t *testing.T) {
	pr := realProof(t, "exportvm")
	q := qemuImgPath(t)
	id, refRaw := pr.bootVM("vm", false, nil)
	defer pr.deleteVM(id)

	rc, info, err := pr.p.ExportVM(pr.ctx, id, vp.DiskVMDK)
	if err != nil {
		t.Fatalf("ExportVM: %v", err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(rc, head); err != nil {
		t.Fatalf("read export stream: %v", err)
	}
	if strings.HasPrefix(string(head), "KVME") {
		t.Fatal("got placeholder KVMEXPORT instead of real disk")
	}
	if !bytes.Equal(head, []byte("KDMV")) {
		t.Fatalf("the export is not a VMDK image (magic % x)", head)
	}
	rest := drain(t, rc, "rest.bin")
	body, _ := os.ReadFile(rest)
	vmdk := rest + ".vmdk"
	if err := os.WriteFile(vmdk, append(head, body...), 0o600); err != nil {
		t.Fatal(err)
	}
	if info.DiskCount != 1 || info.Format != vp.DiskVMDK || info.SizeBytes != int64(len(body)+4) {
		t.Fatalf("export info %+v does not describe the %d-byte stream", info, len(body)+4)
	}
	run(t, q, "compare", "-f", "vmdk", "-F", "raw", vmdk, refRaw)
	t.Logf("REAL export: format=%s size=%d bytes, content identical to the VM's disk", info.Format, info.SizeBytes)
}

// TestReal_ContextCancellation: the long operations of the live backend honour
// their context — a cancelled clone, disk import or storage migration returns the
// cancellation, changes nothing and leaves no volume behind.
func TestReal_ContextCancellation(t *testing.T) {
	pr := realProof(t, "ctx")
	id, _ := pr.bootVM("vm", false, nil)
	defer pr.deleteVM(id)
	cancelled, cancel := context.WithCancel(pr.ctx)
	cancel()
	settled := func(what string, want int) {
		t.Helper()
		// The copy libvirt could not interrupt is removed when it completes.
		waitFor(t, what+" to leave no volume behind", 30*time.Second, func() bool { return len(proofVolumes(t, pr)) == want })
	}
	base := len(proofVolumes(t, pr))

	if _, err := pr.p.Clone(cancelled, id, vp.CloneSpec{Name: pr.name("clone")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Clone with a cancelled context: %v", err)
	}
	settled("the cancelled clone", base)
	for _, v := range mustListVMs(t, pr) {
		if v.Name == pr.name("clone") {
			t.Fatal("the cancelled clone was defined")
		}
	}
	// A deadline that expires DURING the copy.
	short, cancel2 := context.WithTimeout(pr.ctx, time.Millisecond)
	defer cancel2()
	time.Sleep(5 * time.Millisecond)
	if _, err := pr.p.Clone(short, id, vp.CloneSpec{Name: pr.name("clone2")}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Clone past its deadline: %v", err)
	}
	settled("the timed-out clone", base)

	data := bytes.Repeat([]byte{0x42}, 4<<20)
	if _, err := pr.p.ImportDisk(cancelled, vp.DiskImportSpec{Name: pr.name("imp"), Format: vp.DiskRaw, SizeBytes: int64(len(data))}, bytes.NewReader(data)); !errors.Is(err, context.Canceled) {
		t.Fatalf("ImportDisk with a cancelled context: %v", err)
	}
	settled("the cancelled import", base)

	if _, _, err := pr.p.ExportVM(cancelled, id, vp.DiskVMDK); err == nil {
		t.Fatal("ExportVM with a cancelled context succeeded")
	}

	// Live storage migration.
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatal(err)
	}
	d := getVM(t, pr.p, id)
	before := d.Disks[0].Path
	if _, err := pr.p.MigrateStorage(cancelled, id, d.Disks[0].ID, "default"); !errors.Is(err, context.Canceled) {
		t.Fatalf("MigrateStorage with a cancelled context: %v", err)
	}
	if now := getVM(t, pr.p, id).Disks[0].Path; now != before {
		t.Fatalf("the cancelled storage migration moved the disk: %s -> %s", before, now)
	}
	l, dom, _ := pr.live.domainHandle(id)
	if found, _, _, _, _, err := l.DomainGetBlockJobInfo(dom, d.Disks[0].Label, 0); err != nil || found != 0 {
		t.Fatalf("the cancelled storage migration left a block job running (found=%d, err=%v)", found, err)
	}
	settled("the cancelled storage migration", base)
	// And it still works afterwards.
	if _, err := pr.p.MigrateStorage(pr.ctx, id, d.Disks[0].ID, "default"); err != nil {
		t.Fatalf("MigrateStorage after a cancelled attempt: %v", err)
	}
	if now := getVM(t, pr.p, id).Disks[0].Path; now == before || !volExists(pr.live, now) {
		t.Fatalf("storage migration did not move the disk (%s)", now)
	}
	pr.own(strings.TrimPrefix(before, "/var/lib/libvirt/images/"))
	_ = pr.live.deleteVolumeByPath(before)
}

func mustListVMs(t *testing.T, pr *proof) []vp.VM {
	t.Helper()
	vms, err := pr.p.ListVMs(pr.ctx, vp.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return vms
}
