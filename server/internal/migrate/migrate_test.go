package migrate_test

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/gtek-it/castor/server/internal/migrate"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

// reg is a tiny ProviderResolver over a map.
type reg struct {
	m map[string]vp.HypervisorProvider
}

func (r reg) Get(id string) (vp.HypervisorProvider, bool) { p, ok := r.m[id]; return p, ok }

func newReg(ps ...vp.HypervisorProvider) reg {
	m := map[string]vp.HypervisorProvider{}
	for _, p := range ps {
		m[p.ID()] = p
	}
	return reg{m: m}
}

// TestV2V_TwoDirections validates the engine in two cross-hypervisor directions
// (the prompt DoD: "≥2 directions"), exercising the full preflight→export→convert
// →import pipeline against the simulators. The PassthroughConverter stands in for
// qemu-img (which isn't present in the unit-test container); the conversion STEP is
// still driven end-to-end (formats differ, the converter is invoked, bytes flow).
func TestV2V_TwoDirections(t *testing.T) {
	esxi := sim.New("esxi-1", sim.WithKind(vp.KindVMware))
	kvm := sim.New("kvm-1", sim.WithKind(vp.KindKVM))
	hyperv := sim.New("hv-1", sim.WithKind(vp.KindHyperV))
	r := newReg(esxi, kvm, hyperv)
	eng := migrate.New(r, migrate.PassthroughConverter{})

	cases := []struct {
		name      string
		srcID, vm string
		tgtID     string
	}{
		{"ESXi->KVM (vmdk->qcow2)", "esxi-1", "vm-1", "kvm-1"},
		{"KVM->HyperV (qcow2->vhdx)", "kvm-1", "vm-2", "hv-1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := migrate.Request{
				SourceProviderID: c.srcID, SourceVMID: c.vm,
				TargetProviderID: c.tgtID, PowerOnAfter: true,
			}
			// Preflight must pass.
			pf, err := eng.Preflight(context.Background(), req)
			if err != nil {
				t.Fatalf("preflight error: %v", err)
			}
			if !pf.OK {
				t.Fatalf("preflight not OK: %v", pf.Issues)
			}
			if pf.SourceFormat == pf.TargetFormat {
				t.Errorf("expected differing disk formats for a cross-hypervisor migrate, got %s==%s", pf.SourceFormat, pf.TargetFormat)
			}
			// Run.
			prog, err := eng.Run(context.Background(), req)
			if err != nil {
				t.Fatalf("run error: %v", err)
			}
			if prog.Phase != migrate.PhaseDone {
				t.Fatalf("phase=%s err=%s, want done", prog.Phase, prog.Error)
			}
			if prog.Percent != 100 {
				t.Errorf("percent=%d, want 100", prog.Percent)
			}
			if prog.TargetVMID == "" {
				t.Fatal("no target VM id produced")
			}
			// The migrated VM must now exist on the target and be powered on.
			d, err := mustProvider(t, r, c.tgtID).GetVM(context.Background(), prog.TargetVMID)
			if err != nil {
				t.Fatalf("migrated VM not found on target: %v", err)
			}
			if d.State != vp.StateRunning {
				t.Errorf("migrated VM state=%s, want running (PowerOnAfter)", d.State)
			}
			// The migrated VM must boot the IMPORTED image: its disk points at a volume
			// the engine uploaded, and that volume holds every exported byte. (This is
			// the regression test for V2V creating a VM with blank disks.)
			if len(d.Disks) != 1 || d.Disks[0].Path == "" {
				t.Fatalf("migrated VM has no imported disk: %+v", d.Disks)
			}
			tgt := mustProvider(t, r, c.tgtID).(*sim.Provider)
			got, ok := tgt.ImportedBytes(d.Disks[0].Path)
			want := int64(len("SIMDISK:" + c.srcID + ":" + c.vm + ":" + string(pf.SourceFormat) + "\n"))
			if !ok || got != want {
				t.Fatalf("imported disk bytes = %d (found=%v), want %d", got, ok, want)
			}
			// Hardware is carried over from the source VM, not hard-coded.
			srcVM, _ := mustProvider(t, r, c.srcID).GetVM(context.Background(), c.vm)
			if d.VCPUs != srcVM.VCPUs || d.MemoryMB != srcVM.MemoryMB {
				t.Errorf("hardware not mapped: got %d vCPU / %d MB, source has %d / %d", d.VCPUs, d.MemoryMB, srcVM.VCPUs, srcVM.MemoryMB)
			}
		})
	}
}

// TestV2V_PreflightRejectsSameProvider ensures same-provider is rejected (that's
// intra-hypervisor migrate, not V2V).
func TestV2V_PreflightRejectsSameProvider(t *testing.T) {
	kvm := sim.New("kvm-1", sim.WithKind(vp.KindKVM))
	eng := migrate.New(newReg(kvm), migrate.PassthroughConverter{})
	pf, err := eng.Preflight(context.Background(), migrate.Request{
		SourceProviderID: "kvm-1", SourceVMID: "vm-1", TargetProviderID: "kvm-1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pf.OK {
		t.Error("preflight should reject same source==target provider")
	}
}

// TestV2V_RefusesTargetWithoutDiskImport: a target that cannot receive a disk image
// must fail pre-flight and the run, and NO VM may be created on it. Before this
// the engine created a VM with blank disks and reported "migration complete".
func TestV2V_RefusesTargetWithoutDiskImport(t *testing.T) {
	esxi := sim.New("esxi-1", sim.WithKind(vp.KindVMware))
	kvm := sim.New("kvm-1", sim.WithKind(vp.KindKVM), sim.WithCaps(sim.FullCaps&^vp.CapDiskImport))
	eng := migrate.New(newReg(esxi, kvm), migrate.PassthroughConverter{})
	req := migrate.Request{SourceProviderID: "esxi-1", SourceVMID: "vm-1", TargetProviderID: "kvm-1"}

	pf, err := eng.Preflight(context.Background(), req)
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if pf.OK {
		t.Fatal("preflight must fail when the target cannot import disks")
	}
	before, _ := kvm.ListVMs(context.Background(), vp.ListOptions{})
	prog, err := eng.Run(context.Background(), req)
	if err == nil || prog == nil || prog.Phase != migrate.PhaseFailed {
		t.Fatalf("run must fail, got prog=%+v err=%v", prog, err)
	}
	after, _ := kvm.ListVMs(context.Background(), vp.ListOptions{})
	if len(after) != len(before) {
		t.Fatalf("a VM was created on a target that received no disk (%d -> %d VMs)", len(before), len(after))
	}
}

// TestConvert_NoSilentPassthrough: when the formats differ and qemu-img is missing,
// the converter must fail. It used to copy the bytes through, producing an image in
// the wrong format labelled as the right one.
func TestConvert_NoSilentPassthrough(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err == nil {
		t.Skip("qemu-img is installed; the missing-converter path cannot be exercised")
	}
	var out bytes.Buffer
	n, err := migrate.QemuImgConverter{}.Convert(context.Background(), strings.NewReader("not-a-disk"), &out, vp.DiskVMDK, vp.DiskQcow2)
	if err == nil {
		t.Fatalf("expected an error without qemu-img, got %d bytes passed through", n)
	}
	if out.Len() != 0 {
		t.Fatalf("converter wrote %d bytes despite failing", out.Len())
	}
}

func mustProvider(t *testing.T, r reg, id string) vp.HypervisorProvider {
	t.Helper()
	p, ok := r.Get(id)
	if !ok {
		t.Fatalf("provider %s missing", id)
	}
	return p
}
