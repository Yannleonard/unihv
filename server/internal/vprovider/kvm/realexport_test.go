package kvm

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/conformance"
)

// TestRealExportDisk proves ExportVM streams a REAL converted disk image from a
// live libvirt domain via qemu-img.
//
// The gate is LOUD (audit V0.6). This is the ONLY test in the repository that proves the
// V2V source stage moves real bytes, and until 2026-08-09 it skipped on a bare
// `t.Skip("set UNIHV_LIBVIRT_URI ...")`: every CI run was green while the assertion never
// executed once. RequireLiveEnv turns that skip into a FAILURE in any job that declares
// it provides the harness (UNIHV_REQUIRE_LIVE), and the remaining preconditions below —
// qemu-img, a seeded VM, a VM with a disk — fail rather than skip once the harness has
// been declared, because at that point they are harness bugs, not absent hardware.
func TestRealExportDisk(t *testing.T) {
	uri := conformance.RequireLiveEnv(t, "UNIHV_LIBVIRT_URI",
		"a libvirt socket path (/var/run/libvirt/libvirt-sock) or host:port for the TCP transport",
		"that ExportVM streams a REAL qemu-img-converted disk from a live domain — the source stage of every V2V, backup and replication job")
	declared := os.Getenv("UNIHV_REQUIRE_LIVE") != ""
	// bail reports a missing precondition: a hard failure once a job has declared the
	// harness, a skip otherwise.
	bail := func(msg string) {
		t.Helper()
		if declared {
			t.Fatalf("UNIHV_REQUIRE_LIVE is set, so this job declares the harness complete: %s", msg)
		}
		t.Skipf("NOT VERIFIED — %s", msg)
	}
	if _, err := exec.LookPath("qemu-img"); err != nil {
		bail(fmt.Sprintf("qemu-img is not on PATH, so the real conversion cannot run: %v", err))
	}
	ctx := context.Background()
	p, err := NewLiveWithID("kvm-live", uri)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer p.Close()
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs against the live libvirtd at %q: %v", uri, err)
	}
	if len(vms) == 0 {
		bail(fmt.Sprintf("the libvirtd at %q has no domains to export", uri))
	}
	var id string
	for _, v := range vms {
		if len(v.Disks) > 0 {
			id = v.ID
			break
		}
	}
	if id == "" {
		bail(fmt.Sprintf("none of the %d domain(s) on %q has a disk, so there is nothing to export", len(vms), uri))
	}
	rc, info, err := p.ExportVM(ctx, id, vp.DiskVMDK)
	if err != nil {
		t.Fatalf("ExportVM: %v", err)
	}
	defer rc.Close()
	tmp, _ := os.CreateTemp("", "exp-*.vmdk")
	defer os.Remove(tmp.Name())
	n, _ := io.Copy(tmp, rc)
	tmp.Close()
	if n < 1024 {
		t.Fatalf("export too small (%d bytes) - not a real disk", n)
	}
	out, err := exec.Command("qemu-img", "info", tmp.Name()).CombinedOutput()
	if err != nil {
		t.Fatalf("qemu-img info: %v: %s", err, out)
	}
	if !strings.Contains(string(out), "file format: vmdk") {
		t.Fatalf("exported image is not vmdk:\n%s", out)
	}
	t.Logf("ExportVM streamed a REAL %d-byte VMDK (info.SizeBytes=%d); qemu-img confirms vmdk", n, info.SizeBytes)
}
