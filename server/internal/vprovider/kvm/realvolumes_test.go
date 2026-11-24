package kvm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// These tests prove, against a REAL libvirt, the fixes for the "false success"
// bugs in VM data handling. They only touch objects they create themselves
// (names prefixed unihv-proof-<timestamp>) and remove them at the end. They skip
// unless UNIHV_LIBVIRT_URI is set and qemu-img is present.

func liveForTest(t *testing.T) (*Provider, *liveBackend, string) {
	t.Helper()
	uri := os.Getenv("UNIHV_LIBVIRT_URI")
	if uri == "" {
		t.Skip("set UNIHV_LIBVIRT_URI to run the live volume tests")
	}
	qemu, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip("qemu-img not present")
	}
	p, err := NewLiveWithID("kvm-live", uri)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	live, ok := p.backend.(*liveBackend)
	if !ok {
		t.Fatal("not a live backend")
	}
	return p, live, qemu
}

func volExists(live *liveBackend, path string) bool {
	_, err := live.l.StorageVolLookupByPath(path)
	return err == nil
}

// download pulls a volume's bytes back over the libvirt stream API.
func download(t *testing.T, live *liveBackend, path string) []byte {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "dl.img")
	if err := live.downloadVolumeRPC(live.l, path, dst); err != nil {
		t.Fatalf("download %s: %v", path, err)
	}
	b, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestRealVolumeOwnership works at the storage level (no domain is defined, so it
// runs even where the host cannot start KVM guests):
//
//  1. the same wanted volume name twice yields two DIFFERENT volumes (a VM is
//     never handed an existing image);
//  2. an imported disk image arrives byte-identical (sha256) and is valid qcow2;
//  3. cloning a disk produces a separate volume with the same content;
//  4. MigrateVM is refused on a single-host connection instead of faking success;
//  5. deleteVolumeByPath really removes the images.
func TestRealVolumeOwnership(t *testing.T) {
	p, live, qemu := liveForTest(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("unihv-proof-%d", time.Now().Unix())
	var made []string
	t.Cleanup(func() {
		for _, path := range made {
			_ = live.deleteVolumeByPath(path)
		}
	})

	// 1. Unique naming.
	want := prefix + "-vda.qcow2"
	v1, err := live.provisionVolume("default", want, 16<<20, "qcow2")
	if err != nil {
		t.Fatalf("provision #1: %v", err)
	}
	made = append(made, v1)
	v2, err := live.provisionVolume("default", want, 16<<20, "qcow2")
	if err != nil {
		t.Fatalf("provision #2: %v", err)
	}
	made = append(made, v2)
	if v1 == v2 {
		t.Fatalf("the same volume was handed out twice: %s", v1)
	}
	t.Logf("same wanted name -> two volumes: %s | %s", filepath.Base(v1), filepath.Base(v2))

	// 2. Disk import is byte-identical.
	img := filepath.Join(t.TempDir(), "import.qcow2")
	if out, cerr := exec.Command(qemu, "create", "-f", "qcow2", img, "16M").CombinedOutput(); cerr != nil {
		t.Fatalf("qemu-img create: %v: %s", cerr, out)
	}
	// Put recognisable data inside the image so an all-zero volume cannot pass.
	if out, cerr := exec.Command("qemu-io", "-c", "write -P 0x5a 1M 2M", img).CombinedOutput(); cerr != nil {
		t.Logf("qemu-io not usable (%v: %s); importing the empty image", cerr, out)
	}
	data, err := os.ReadFile(img)
	if err != nil {
		t.Fatal(err)
	}
	vol, err := p.ImportDisk(ctx, vp.DiskImportSpec{Name: prefix + "-import", Format: vp.DiskQcow2, SizeBytes: int64(len(data))}, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ImportDisk: %v", err)
	}
	made = append(made, vol.Path)
	got := download(t, live, vol.Path)
	if len(got) != len(data) || sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatalf("imported volume differs from the source image (%d vs %d bytes)", len(got), len(data))
	}
	back := filepath.Join(t.TempDir(), "back.qcow2")
	if err := os.WriteFile(back, got, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, ierr := exec.Command(qemu, "info", back).CombinedOutput(); ierr != nil || !bytes.Contains(out, []byte("file format: qcow2")) {
		t.Fatalf("imported volume is not a valid qcow2: %v: %s", ierr, out)
	}
	t.Logf("import byte-identical: %d bytes, sha256 match, qemu-img confirms qcow2", len(data))

	// 3. Clone = a separate volume with the same guest-visible content.
	clonePath, err := live.cloneDiskVolume(vol.Path, prefix+"-clone-vda", "qcow2", false)
	if err != nil {
		t.Fatalf("cloneDiskVolume: %v", err)
	}
	made = append(made, clonePath)
	if clonePath == vol.Path {
		t.Fatalf("clone reuses the source volume: %s", clonePath)
	}
	cloneFile := filepath.Join(t.TempDir(), "clone.qcow2")
	if err := os.WriteFile(cloneFile, download(t, live, clonePath), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, cerr := exec.Command(qemu, "compare", back, cloneFile).CombinedOutput(); cerr != nil {
		t.Fatalf("clone content differs from the source: %v: %s", cerr, out)
	}
	t.Logf("clone is its own volume (%s) and qemu-img compare reports identical content", filepath.Base(clonePath))

	// 4. No fake migration on a single-host connection.
	if p.Capabilities().Has(vp.CapMigrate) {
		t.Fatal("live KVM provider still advertises CapMigrate")
	}
	if vms, _ := p.ListVMs(ctx, vp.ListOptions{}); len(vms) > 0 {
		if _, merr := p.MigrateVM(ctx, vms[0].ID, "anywhere", vp.MigrateOptions{}); !errors.Is(merr, vp.ErrUnsupported) {
			t.Fatalf("MigrateVM must be ErrUnsupported on a live single-host connection, got %v", merr)
		}
	}

	// 5. Deletion really removes the images.
	for _, path := range made {
		if err := live.deleteVolumeByPath(path); err != nil {
			t.Fatalf("delete %s: %v", path, err)
		}
		if volExists(live, path) {
			t.Fatalf("volume %s still exists after deletion", path)
		}
	}
	made = nil
	t.Log("all proof volumes removed")
}

// TestRealCloneAndDeleteVM is the VM-level proof: two VMs whose names share their
// first 8 characters get different disks, a clone gets its own disk, and
// DeleteVM(DeleteDisks) removes the images. It needs a host that can DEFINE KVM
// guests; where libvirt refuses the domain it skips (the storage-level test above
// still covers the volume logic).
func TestRealCloneAndDeleteVM(t *testing.T) {
	p, live, _ := liveForTest(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("unihv-proof-%d", time.Now().Unix())
	var vmIDs []string
	t.Cleanup(func() {
		for _, id := range vmIDs {
			_, _ = p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true})
		}
	})
	spec := func(name string) vp.VMSpec {
		return vp.VMSpec{Name: name, VCPUs: 1, MemoryMB: 128, Firmware: vp.FirmwareBIOS,
			Disks: []vp.DiskSpec{{CapacityGB: 0.0625, Format: vp.DiskQcow2}}}
	}
	diskOf := func(id string) string {
		t.Helper()
		d, err := p.GetVM(ctx, id)
		if err != nil {
			t.Fatalf("GetVM %s: %v", id, err)
		}
		if len(d.Disks) != 1 || d.Disks[0].Path == "" {
			t.Fatalf("VM %s: expected one disk with a path, got %+v", id, d.Disks)
		}
		return d.Disks[0].Path
	}

	ta, err := p.CreateVM(ctx, spec(prefix+"-a"))
	if err != nil {
		// The failed create must not leave its disk behind (rollback).
		vols, _ := p.ListVolumes(ctx, "default")
		for _, v := range vols {
			if len(v.Name) >= len(prefix) && v.Name[:len(prefix)] == prefix {
				t.Fatalf("failed CreateVM left an orphan volume: %s", v.Name)
			}
		}
		t.Skipf("this libvirt host cannot define a KVM guest (%v); no orphan volume was left", err)
	}
	vmIDs = append(vmIDs, ta.EntityID)
	tb, err := p.CreateVM(ctx, spec(prefix+"-b"))
	if err != nil {
		t.Fatalf("CreateVM b: %v", err)
	}
	vmIDs = append(vmIDs, tb.EntityID)
	diskA, diskB := diskOf(ta.EntityID), diskOf(tb.EntityID)
	if diskA == diskB {
		t.Fatalf("two VMs share one disk image: %s", diskA)
	}

	tc, err := p.Clone(ctx, ta.EntityID, vp.CloneSpec{Name: prefix + "-clone"})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	vmIDs = append(vmIDs, tc.EntityID)
	diskC := diskOf(tc.EntityID)
	if diskC == diskA || !volExists(live, diskC) {
		t.Fatalf("clone does not own a separate disk: clone=%s source=%s", diskC, diskA)
	}

	for _, c := range []struct{ id, disk string }{{tc.EntityID, diskC}, {tb.EntityID, diskB}, {ta.EntityID, diskA}} {
		if _, err := p.DeleteVM(ctx, c.id, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
			t.Fatalf("DeleteVM %s: %v", c.id, err)
		}
		if volExists(live, c.disk) {
			t.Fatalf("disk %s still exists after DeleteVM(DeleteDisks)", c.disk)
		}
	}
	vmIDs = nil
}
