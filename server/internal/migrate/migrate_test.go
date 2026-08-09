package migrate_test

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/migrate"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

// reg is a tiny ProviderResolver over a map.
type reg struct{ m map[string]vp.HypervisorProvider }

func (r reg) Get(id string) (vp.HypervisorProvider, bool) { p, ok := r.m[id]; return p, ok }

func newReg(ps ...vp.HypervisorProvider) reg {
	m := map[string]vp.HypervisorProvider{}
	for _, p := range ps {
		m[p.ID()] = p
	}
	return reg{m: m}
}

// TestV2V_RefusedAndTargetUntouched is the INVERSE of the test that used to live
// here (TestV2V_TwoDirections), which asserted that a cross-hypervisor migration
// reached PhaseDone and left a running VM on the target. That "success" was the
// bug: the engine discarded the converted disk, sized a fresh empty disk from the
// byte count and created that. The VM existed, the workload did not.
//
// The contract now under test, in the same two directions: the engine refuses,
// the refusal names the target provider, and the target inventory is BYTE-FOR-BYTE
// unchanged — no VM, no partial state. If the import seam ever lands, this test
// is the one to rewrite, and it must then assert the migrated disk's contents,
// not merely that a VM appeared.
func TestV2V_RefusedAndTargetUntouched(t *testing.T) {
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
			ctx := context.Background()
			tgt := mustProvider(t, r, c.tgtID)
			before := vmIDs(t, tgt)

			req := migrate.Request{
				SourceProviderID: c.srcID, SourceVMID: c.vm,
				TargetProviderID: c.tgtID, PowerOnAfter: true,
			}

			// Pre-flight must BLOCK, and say which provider cannot receive a disk, so
			// the UI can grey the button out with a reason instead of offering a
			// migration that cannot move data.
			pf, err := eng.Preflight(ctx, req)
			if err != nil {
				t.Fatalf("preflight error: %v", err)
			}
			if pf.OK {
				t.Fatal("preflight reported OK: no provider can import a disk, so a V2V must never be advertised as possible")
			}
			if !issuesMention(pf.Issues, c.tgtID) {
				t.Errorf("preflight issues do not name the refusing target %q: %v", c.tgtID, pf.Issues)
			}

			// Run must refuse with the machine-readable cause.
			prog, err := eng.Run(ctx, req)
			if err == nil {
				t.Fatal("Run returned no error: a migration that cannot import the disk must fail, not succeed")
			}
			if !errors.Is(err, migrate.ErrNoImportSeam) {
				t.Errorf("Run error does not wrap ErrNoImportSeam (callers branch on it): %v", err)
			}
			if prog == nil {
				t.Fatal("Run returned no Progress")
			}
			if prog.Phase != migrate.PhaseFailed {
				t.Errorf("phase=%s, want %s", prog.Phase, migrate.PhaseFailed)
			}
			if prog.TargetVMID != "" {
				t.Errorf("targetVmId=%q: a refused migration must not point at any VM", prog.TargetVMID)
			}
			if !strings.Contains(prog.Error, c.tgtID) {
				t.Errorf("job error %q does not name the target provider %q", prog.Error, c.tgtID)
			}

			// The acceptance criterion: NOTHING was created on the target.
			after := vmIDs(t, tgt)
			if len(after) != len(before) {
				t.Fatalf("target %s inventory changed: %d VMs before, %d after (%v -> %v)", c.tgtID, len(before), len(after), before, after)
			}
			for i := range before {
				if before[i] != after[i] {
					t.Fatalf("target %s inventory changed: %v -> %v", c.tgtID, before, after)
				}
			}
		})
	}
}

// TestV2V_StartSurfacesRefusal covers the async surface the API uses
// (POST /v2v/migrate -> Engine.Start): the queued job must reach PhaseFailed
// carrying the reason, so the Migration view shows a refusal rather than a job
// that sits at "preflight" forever.
func TestV2V_StartSurfacesRefusal(t *testing.T) {
	r := newReg(
		sim.New("esxi-1", sim.WithKind(vp.KindVMware)),
		sim.New("kvm-1", sim.WithKind(vp.KindKVM)),
	)
	eng := migrate.New(r, migrate.PassthroughConverter{})
	id := eng.Start(migrate.Request{
		SourceProviderID: "esxi-1", SourceVMID: "vm-1", TargetProviderID: "kvm-1",
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		p, found := eng.Get(id)
		if !found {
			t.Fatalf("job %s disappeared", id)
		}
		if p.Phase == migrate.PhaseFailed {
			if !strings.Contains(p.Error, "kvm-1") {
				t.Errorf("job error %q does not name the refusing target", p.Error)
			}
			return
		}
		if p.Phase == migrate.PhaseDone {
			t.Fatalf("job reported %s: no migration can complete while no provider can import a disk", p.Phase)
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s never reached a terminal phase (stuck at %s)", id, p.Phase)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestV2V_PreflightRejectsSameProvider ensures same-provider is rejected (that's
// intra-hypervisor migrate, not V2V) and that this reason is reported ALONGSIDE
// the import-seam blocker: an operator who fixes one issue must see the other.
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
	if !issuesMention(pf.Issues, "identical") {
		t.Errorf("same-provider issue missing from %v", pf.Issues)
	}
	if !issuesMention(pf.Issues, "disk-import path") {
		t.Errorf("import-seam issue missing from %v", pf.Issues)
	}
}

// TestConverter_NoSilentPassthrough proves QemuImgConverter never reports success
// after copying a foreign-format stream through unchanged. Renaming a VMDK to
// qcow2 does not produce a bootable disk, so a passthrough fallback would hand
// the caller an unusable image while returning nil.
//
// This test replaces TestV2V_QemuImgStrictNoPassthrough, which drove the same
// assertion through Engine.Run — a path that now refuses before ever reaching the
// converter, so it could no longer prove anything about conversion. It also drops
// that test's `t.Skip` when qemu-img IS installed: BOTH worlds must uphold the
// property (no qemu-img -> explicit error; qemu-img present -> it rejects the
// input as not-a-VMDK), so there is no configuration in which this test is silent.
func TestConverter_NoSilentPassthrough(t *testing.T) {
	in := []byte("this is not a VMDK, and must never be handed back as a qcow2\n")
	var out bytes.Buffer
	n, err := migrate.QemuImgConverter{}.Convert(
		context.Background(), bytes.NewReader(in), &out, vp.DiskVMDK, vp.DiskQcow2)
	if err == nil {
		t.Fatalf("Convert(vmdk->qcow2) returned nil error for %d bytes of non-VMDK input; a foreign format must never be accepted", n)
	}
	if bytes.Equal(out.Bytes(), in) {
		t.Fatalf("Convert(vmdk->qcow2) copied the input through unchanged (%d bytes): silent passthrough regression", out.Len())
	}
	t.Logf("converter refused as expected: %v", err)
}

// TestPackageCannotDiscardOrCreate is a source-level guard on the two regressions
// this package is one commit away from at all times, and is the standing
// acceptance criterion for the V2V pipeline:
//
//   - io.Discard: the converted disk stream used to be drained into it, which is
//     how a migration destroyed the data it claimed to move.
//   - CreateVM: no code path here may create anything on the target while the
//     disk cannot be imported, or a refused migration leaves an empty VM behind.
//
// It parses the package's own non-test sources and inspects selector expressions
// rather than grepping, so it fires on real code (io.Discard, x.CreateVM(...))
// and stays quiet when a comment merely names them — the package doc has to be
// able to explain what was removed without tripping its own guard.
func TestPackageCannotDiscardOrCreate(t *testing.T) {
	// Selector name -> why it is banned here.
	banned := map[string]string{
		"Discard":  "the converted disk stream must never be thrown away (that is the empty-VM bug)",
		"CreateVM": "nothing may be created on the target while no provider can import a disk",
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	scanned := 0
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		scanned++
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if why, isBanned := banned[sel.Sel.Name]; isBanned {
				t.Errorf("%s: %s is reachable code again: %s",
					fset.Position(sel.Pos()), sel.Sel.Name, why)
			}
			return true
		})
	}
	if scanned == 0 {
		t.Fatal("scanned no source files; the guard would pass vacuously")
	}
}

// vmIDs returns the provider's VM ids, sorted, for before/after comparison. The
// sort matters: the sim keeps VMs in a map, so ListVMs' order is not stable.
func vmIDs(t *testing.T, p vp.HypervisorProvider) []string {
	t.Helper()
	vms, err := p.ListVMs(context.Background(), vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs on %s: %v", p.ID(), err)
	}
	out := make([]string, 0, len(vms))
	for _, v := range vms {
		out = append(out, v.ID)
	}
	sort.Strings(out)
	return out
}

// issuesMention reports whether any pre-flight issue contains sub.
func issuesMention(issues []string, sub string) bool {
	for _, is := range issues {
		if strings.Contains(is, sub) {
			return true
		}
	}
	return false
}

func mustProvider(t *testing.T, r reg, id string) vp.HypervisorProvider {
	t.Helper()
	p, ok := r.Get(id)
	if !ok {
		t.Fatalf("provider %s missing", id)
	}
	return p
}
