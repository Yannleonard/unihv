package migrate_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/gtek-it/castor/server/internal/migrate"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

// requireQemuImg locates qemu-img, or ends the test.
//
// It SKIPS by default (the CGO-free unit-test container has no qemu-utils) but
// FAILS when UNIHV_REQUIRE_QEMU_IMG=1, which is how a CI job declares that it
// covers these tests. Without that switch a job can claim to run the real
// conversion suite while every test in it silently skips, which is how a
// converter regression reaches production green.
func requireQemuImg(t *testing.T) string {
	t.Helper()
	qemu, err := exec.LookPath("qemu-img")
	if err == nil {
		return qemu
	}
	if os.Getenv("UNIHV_REQUIRE_QEMU_IMG") == "1" {
		t.Fatalf("qemu-img not found but UNIHV_REQUIRE_QEMU_IMG=1: this job declares it covers the real V2V conversion tests, so a missing qemu-utils is a job configuration failure, not a reason to skip: %v", err)
	}
	t.Skip("qemu-img not installed; skipping real-conversion test (set UNIHV_REQUIRE_QEMU_IMG=1 to make this a failure)")
	return ""
}

// TestRealQemuImgConversionChain proves the V2V disk converter performs REAL
// format conversions with qemu-img across the full format set, validating each
// output is genuinely that format (qemu-img info). This is the conversion step of
// the V2V pipeline; it is live code even though the engine refuses to migrate,
// because the backup engine converts through the same migrate.Converter.
func TestRealQemuImgConversionChain(t *testing.T) {
	qemu := requireQemuImg(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src.qcow2")
	if out, err := exec.Command(qemu, "create", "-f", "qcow2", src, "10M").CombinedOutput(); err != nil {
		t.Fatalf("create source qcow2: %v: %s", err, out)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	conv := migrate.QemuImgConverter{}
	// Cross-hypervisor format hops: KVM(qcow2) -> VMware(vmdk) -> Hyper-V(vhdx) ->
	// raw -> back to qcow2. Each output must really be that format.
	chain := []struct{ from, to vp.DiskFormat }{
		{vp.DiskQcow2, vp.DiskVMDK},
		{vp.DiskVMDK, vp.DiskVHDX},
		{vp.DiskVHDX, vp.DiskRaw},
		{vp.DiskRaw, vp.DiskQcow2},
	}
	cur := data
	for _, step := range chain {
		var out bytes.Buffer
		n, err := conv.Convert(context.Background(), bytes.NewReader(cur), &out, step.from, step.to)
		if err != nil {
			t.Fatalf("convert %s->%s: %v", step.from, step.to, err)
		}
		if n == 0 || out.Len() == 0 {
			t.Fatalf("convert %s->%s produced empty output", step.from, step.to)
		}
		// Validate the real format with qemu-img info.
		tmp := filepath.Join(dir, "conv."+string(step.to))
		if err := os.WriteFile(tmp, out.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := exec.Command(qemu, "info", tmp).CombinedOutput()
		if err != nil {
			t.Fatalf("qemu-img info %s: %v: %s", tmp, err, info)
		}
		want := string(step.to)
		if !bytes.Contains(info, []byte("file format: "+want)) && !(want == "vhd" && bytes.Contains(info, []byte("vpc"))) {
			t.Errorf("convert %s->%s: qemu-img reports wrong format:\n%s", step.from, step.to, info)
		} else {
			t.Logf("convert %s->%s OK (%d bytes), qemu-img confirms format=%s", step.from, step.to, n, want)
		}
		cur = out.Bytes()
	}
}

// TestRealV2VEndToEnd_RefusedWithRealConverter runs the WHOLE engine with the
// production converter (real qemu-img present) and asserts it still refuses and
// still creates nothing on the target.
//
// This INVERTS the previous TestRealV2VEndToEnd, which asserted
// phase==done && percent==100 && targetVmId!="" and logged "V2V done". That
// assertion passed for the wrong reason: the engine reached "done" by discarding
// the converted disk and creating an empty VM, so having a real qemu-img changed
// nothing about the outcome. Installing qemu-utils must not silently re-enable a
// migration that still cannot write a disk to the target.
//
// When the import seam lands, this is the test to turn into a genuine end-to-end:
// it must then boot the target VM and read back data written on the source.
func TestRealV2VEndToEnd_RefusedWithRealConverter(t *testing.T) {
	requireQemuImg(t)
	kvm := sim.New("kvm-1", sim.WithKind(vp.KindKVM))
	reg := newReg(sim.New("esxi-1", sim.WithKind(vp.KindVMware)), kvm)
	before := vmIDs(t, kvm)

	eng := migrate.New(reg, migrate.QemuImgConverter{})
	prog, err := eng.Run(context.Background(), migrate.Request{
		SourceProviderID: "esxi-1", SourceVMID: "vm-1",
		TargetProviderID: "kvm-1", PowerOnAfter: true,
	})
	if err == nil {
		t.Fatal("V2V succeeded with a real qemu-img installed: conversion is not the missing piece, the disk import is")
	}
	if !errors.Is(err, migrate.ErrNoImportSeam) {
		t.Errorf("error does not wrap ErrNoImportSeam: %v", err)
	}
	if prog == nil || prog.Phase != migrate.PhaseFailed {
		t.Fatalf("expected a failed job, got %+v", prog)
	}
	if after := vmIDs(t, kvm); len(after) != len(before) {
		t.Fatalf("target inventory changed: %v -> %v", before, after)
	}
	t.Logf("V2V esxi(vmdk)->kvm(qcow2) refused as expected: %v", err)
}
