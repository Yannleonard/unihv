package kvm_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/conformance"
	"github.com/gtek-it/castor/server/internal/vprovider/kvm"
)

// These tests drive the REAL libvirt client code (liveBackend, over the libvirt
// RPC protocol) against libvirt's official TEST driver ("test:///default"): an
// in-memory hypervisor shipped with libvirt that implements the whole API
// (domains, storage, networks, snapshots) with no KVM and no side effect on the
// host. Every connection gets its own private state.
//
// Run with a reachable libvirtd, e.g.:
//
//	UNIHV_LIBVIRT_TEST_URI='tcp://127.0.0.1:16509#test:///default' go test ./server/internal/vprovider/kvm/
//
// They skip when the variable is unset (CI without libvirtd).

func testDriverProvider(t *testing.T) *kvm.Provider {
	t.Helper()
	uri := os.Getenv("UNIHV_LIBVIRT_TEST_URI")
	if uri == "" {
		t.Skip("set UNIHV_LIBVIRT_TEST_URI (e.g. tcp://127.0.0.1:16509#test:///default) to run the libvirt test-driver tests")
	}
	p, err := kvm.NewLiveWithID("kvm-testdriver", uri)
	if err != nil {
		t.Fatalf("connect %s: %v", uri, err)
	}
	return p
}

// TestTestDriver_Conformance runs the provider conformance suite against the LIVE
// backend (the suite otherwise only ever sees the in-memory simulators).
func TestTestDriver_Conformance(t *testing.T) {
	if os.Getenv("UNIHV_LIBVIRT_TEST_URI") == "" {
		t.Skip("set UNIHV_LIBVIRT_TEST_URI to run the libvirt test-driver tests")
	}
	conformance.RunConformance(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p := testDriverProvider(t)
		return noExport{p}, func() { _ = p.Close() }
	})
}

// noExport masks CapExport and CapClone for the generic suite. The suite acts on
// the driver's SEEDED domain, whose disk ("/guest/diskimage1") is not a storage
// volume and has no bytes behind it, so it can be neither exported nor cloned.
// Export is proven against real libvirt (TestRealExportDisk) and clone by
// TestTestDriver_VMLifecycle on a VM with a real volume. The suite then checks
// that both are properly refused.
type noExport struct{ *kvm.Provider }

func (n noExport) Capabilities() vp.CapabilityMatrix {
	return n.Provider.Capabilities() &^ (vp.CapExport | vp.CapClone)
}

func (n noExport) Clone(context.Context, string, vp.CloneSpec) (*vp.Task, error) {
	return nil, vp.ErrUnsupported
}

func (n noExport) ExportVM(context.Context, string, vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	return nil, nil, vp.ErrUnsupported
}

// TestTestDriver_VMLifecycle exercises the VM-level operations end to end and
// asserts their REAL effect by reading the state back from libvirt.
func TestTestDriver_VMLifecycle(t *testing.T) {
	p := testDriverProvider(t)
	defer p.Close()
	ctx := context.Background()
	prefix := fmt.Sprintf("unihv-proof-%d", time.Now().Unix())

	spec := func(name string) vp.VMSpec {
		return vp.VMSpec{Name: name, VCPUs: 2, MemoryMB: 256, Firmware: vp.FirmwareBIOS,
			Disks: []vp.DiskSpec{{CapacityGB: 1, Format: vp.DiskQcow2}}}
	}
	get := func(id string) *vp.VMDetail {
		t.Helper()
		d, err := p.GetVM(ctx, id)
		if err != nil {
			t.Fatalf("GetVM %s: %v", id, err)
		}
		return d
	}
	diskOf := func(id string) string {
		t.Helper()
		d := get(id)
		if len(d.Disks) != 1 || d.Disks[0].Path == "" {
			t.Fatalf("VM %s: expected one disk with a path, got %+v", id, d.Disks)
		}
		return d.Disks[0].Path
	}
	volumePaths := func() map[string]bool {
		t.Helper()
		out := map[string]bool{}
		pools, err := p.ListStorage(ctx)
		if err != nil {
			t.Fatalf("ListStorage: %v", err)
		}
		for _, pool := range pools {
			vols, err := p.ListVolumes(ctx, pool.ID)
			if err != nil {
				t.Fatalf("ListVolumes %s: %v", pool.ID, err)
			}
			for _, v := range vols {
				out[v.Path] = true
			}
		}
		return out
	}
	power := func(id string, op vp.PowerOp, want vp.VMState) {
		t.Helper()
		if _, err := p.PowerOp(ctx, id, op); err != nil {
			t.Fatalf("PowerOp %s: %v", op, err)
		}
		if got := get(id).State; got != want {
			t.Fatalf("after %s: state=%s, want %s", op, got, want)
		}
	}

	// --- create: hardware is what was asked, and each VM has its own disk ---
	ta, err := p.CreateVM(ctx, spec(prefix+"-a"))
	if err != nil {
		t.Fatalf("CreateVM a: %v", err)
	}
	a := ta.EntityID
	if d := get(a); d.Name != prefix+"-a" || d.VCPUs != 2 || d.MemoryMB != 256 || d.State != vp.StateStopped {
		t.Fatalf("created VM mismatch: name=%q vcpus=%d mem=%d state=%s", d.Name, d.VCPUs, d.MemoryMB, d.State)
	}
	tb, err := p.CreateVM(ctx, spec(prefix+"-b"))
	if err != nil {
		t.Fatalf("CreateVM b: %v", err)
	}
	b := tb.EntityID
	diskA, diskB := diskOf(a), diskOf(b)
	if diskA == diskB {
		t.Fatalf("two VMs (names sharing their first 8 chars) share one disk image: %s", diskA)
	}
	if vols := volumePaths(); !vols[diskA] || !vols[diskB] {
		t.Fatalf("VM disks are not storage volumes: a=%v b=%v", vols[diskA], vols[diskB])
	}
	// A duplicate name is a conflict, and must not leave an orphan volume behind.
	before := len(volumePaths())
	if _, err := p.CreateVM(ctx, spec(prefix+"-a")); err == nil {
		t.Fatal("creating a second VM with the same name must fail")
	}
	if after := len(volumePaths()); after != before {
		t.Fatalf("failed CreateVM leaked a volume (%d -> %d)", before, after)
	}

	// --- power ---
	power(a, vp.PowerStart, vp.StateRunning)
	// Start on a running VM must be refused, not turned into a hard reset.
	if _, err := p.PowerOp(ctx, a, vp.PowerStart); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("PowerStart on a running VM must be ErrConflict, got %v", err)
	}
	power(a, vp.PowerSuspend, vp.StatePaused) // libvirt "suspend" pauses the vCPUs
	power(a, vp.PowerResume, vp.StateRunning)
	power(a, vp.PowerReset, vp.StateRunning)
	// Cloning a running VM would copy disks in use.
	if _, err := p.Clone(ctx, a, vp.CloneSpec{Name: prefix + "-hot"}); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("Clone of a running VM must be ErrConflict, got %v", err)
	}
	// Deleting a running VM without Force is a conflict.
	if _, err := p.DeleteVM(ctx, a, vp.DeleteOptions{}); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("DeleteVM of a running VM without Force must be ErrConflict, got %v", err)
	}
	power(a, vp.PowerStop, vp.StateStopped)

	// --- reconfigure ---
	vcpus, mem := 1, int64(128)
	if _, err := p.ReconfigureVM(ctx, a, vp.VMReconfigureSpec{VCPUs: &vcpus, MemoryMB: &mem}); err != nil {
		t.Fatalf("ReconfigureVM: %v", err)
	}
	if d := get(a); d.VCPUs != 1 || d.MemoryMB != 128 {
		t.Fatalf("reconfigure not applied: vcpus=%d mem=%d", d.VCPUs, d.MemoryMB)
	}

	// --- snapshots: create, list, revert, delete ---
	if _, err := p.Snapshot(ctx, a, vp.SnapshotOptions{Name: "s1"}); err != nil {
		t.Fatalf("Snapshot s1: %v", err)
	}
	if _, err := p.Snapshot(ctx, a, vp.SnapshotOptions{Name: "s2"}); err != nil {
		t.Fatalf("Snapshot s2: %v", err)
	}
	snaps, err := p.ListSnapshots(ctx, a)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("ListSnapshots: %d snapshots, err=%v", len(snaps), err)
	}
	var s1, s2 vp.Snapshot
	for _, s := range snaps {
		switch s.Name {
		case "s1":
			s1 = s
		case "s2":
			s2 = s
		}
	}
	if s1.ID == "" || s2.ID == "" {
		t.Fatalf("snapshots not found by name: %+v", snaps)
	}
	if s2.ParentID != s1.ID {
		t.Errorf("snapshot tree: s2.ParentID=%q, want s1 (%q)", s2.ParentID, s1.ID)
	}
	if _, err := p.RevertSnapshot(ctx, a, s1.ID); err != nil {
		t.Fatalf("RevertSnapshot s1: %v", err)
	}
	if _, err := p.RevertSnapshot(ctx, a, "no-such-snapshot"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("RevertSnapshot(missing) must be ErrNotFound, got %v", err)
	}
	if _, err := p.DeleteSnapshot(ctx, a, s2.ID); err != nil {
		t.Fatalf("DeleteSnapshot s2: %v", err)
	}
	if snaps, _ := p.ListSnapshots(ctx, a); len(snaps) != 1 || snaps[0].Name != "s1" {
		t.Fatalf("after DeleteSnapshot(s2): %+v", snaps)
	}
	if _, err := p.DeleteSnapshot(ctx, a, s1.ID); err != nil {
		t.Fatalf("DeleteSnapshot s1: %v", err)
	}

	// --- clone: the clone owns a separate disk volume ---
	tc, err := p.Clone(ctx, a, vp.CloneSpec{Name: prefix + "-clone"})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	c := tc.EntityID
	diskC := diskOf(c)
	if diskC == diskA {
		t.Fatalf("clone uses the source's disk image: %s", diskC)
	}
	if !volumePaths()[diskC] {
		t.Fatalf("clone disk %s is not a storage volume", diskC)
	}
	if d := get(c); d.Name != prefix+"-clone" || d.VCPUs != 1 || d.MemoryMB != 128 {
		t.Fatalf("clone hardware mismatch: %q %d vCPU %d MB", d.Name, d.VCPUs, d.MemoryMB)
	}
	power(c, vp.PowerStart, vp.StateRunning) // a clone must be startable on its own disk
	power(c, vp.PowerStop, vp.StateStopped)

	// --- templates ---
	if _, err := p.MarkTemplate(ctx, b, true); err != nil {
		t.Fatalf("MarkTemplate: %v", err)
	}
	if get(b).Labels["unihv.template"] != "true" {
		t.Fatal("MarkTemplate(true) not reflected")
	}
	if _, err := p.MarkTemplate(ctx, b, false); err != nil {
		t.Fatalf("MarkTemplate(false): %v", err)
	}

	// --- no fake migration on a single-host connection ---
	if p.Capabilities().Has(vp.CapMigrate) {
		t.Fatal("live KVM provider advertises CapMigrate")
	}
	if _, err := p.MigrateVM(ctx, a, "elsewhere", vp.MigrateOptions{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("MigrateVM must be ErrUnsupported, got %v", err)
	}

	// --- missing VM ---
	if _, err := p.GetVM(ctx, "00000000-0000-0000-0000-00000000dead"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM(missing) must be ErrNotFound, got %v", err)
	}
	if _, err := p.PowerOp(ctx, "00000000-0000-0000-0000-00000000dead", vp.PowerStart); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("PowerOp(missing) must be ErrNotFound, got %v", err)
	}

	// --- delete: DeleteDisks removes the images; without it they are kept ---
	if _, err := p.DeleteVM(ctx, c, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM clone: %v", err)
	}
	if _, err := p.GetVM(ctx, c); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("deleted VM still present (err=%v)", err)
	}
	vols := volumePaths()
	if vols[diskC] {
		t.Fatalf("DeleteVM(DeleteDisks) left the clone's disk %s", diskC)
	}
	if !vols[diskA] {
		t.Fatalf("deleting the clone removed the SOURCE's disk %s", diskA)
	}
	if _, err := p.DeleteVM(ctx, b, vp.DeleteOptions{}); err != nil {
		t.Fatalf("DeleteVM b: %v", err)
	}
	if !volumePaths()[diskB] {
		t.Fatalf("DeleteVM without DeleteDisks removed the disk %s", diskB)
	}
	// A new VM reusing a deleted VM's NAME must not inherit its leftover disk.
	tb2, err := p.CreateVM(ctx, spec(prefix+"-b"))
	if err != nil {
		t.Fatalf("CreateVM b (again): %v", err)
	}
	if again := diskOf(tb2.EntityID); again == diskB {
		t.Fatalf("a new VM inherited the deleted VM's disk %s", diskB)
	}
	for _, id := range []string{tb2.EntityID, a} {
		if _, err := p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
			t.Fatalf("DeleteVM %s: %v", id, err)
		}
	}
}
