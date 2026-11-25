package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

type mapReg map[string]vp.HypervisorProvider

func (r mapReg) Get(id string) (vp.HypervisorProvider, bool) { p, ok := r[id]; return p, ok }

// withoutQemuImg makes the qemu-img lookup fail for the duration of a test.
func withoutQemuImg(t *testing.T) {
	t.Helper()
	prev := lookPath
	lookPath = func(string) (string, error) { return "", errors.New("executable file not found in $PATH") }
	t.Cleanup(func() { lookPath = prev })
}

// TestPreflightReportsMissingConverter: a format change on a server without
// qemu-img must fail the pre-flight (naming qemu-img and both formats) instead of
// passing and failing later at the convert phase.
func TestPreflightReportsMissingConverter(t *testing.T) {
	withoutQemuImg(t)
	r := mapReg{
		"kvm-1": sim.New("kvm-1", sim.WithKind(vp.KindKVM)),
		"kvm-2": sim.New("kvm-2", sim.WithKind(vp.KindKVM)),
		"hv-1":  sim.New("hv-1", sim.WithKind(vp.KindHyperV)),
	}
	eng := New(r, nil) // real qemu-img converter

	pf, err := eng.Preflight(context.Background(), Request{SourceProviderID: "kvm-1", SourceVMID: "vm-1", TargetProviderID: "hv-1"})
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if pf.OK || pf.ConverterAvailable || !pf.ConversionNeeded {
		t.Fatalf("ok=%v converterAvailable=%v conversionNeeded=%v, want false/false/true", pf.OK, pf.ConverterAvailable, pf.ConversionNeeded)
	}
	joined := strings.Join(pf.Issues, " | ")
	for _, want := range []string{"qemu-img", "qcow2", "vhdx"} {
		if !strings.Contains(joined, want) {
			t.Errorf("issues %q do not mention %q", joined, want)
		}
	}
	// Run must stop at the pre-flight: nothing is exported.
	prog, rerr := eng.Run(context.Background(), Request{SourceProviderID: "kvm-1", SourceVMID: "vm-1", TargetProviderID: "hv-1"})
	if rerr == nil || prog.Phase != PhaseFailed || !strings.Contains(prog.Error, "pre-flight failed") {
		t.Fatalf("run = %+v err=%v, want a pre-flight failure", prog, rerr)
	}

	// Same format on both sides: no converter needed, pre-flight passes.
	pf, err = eng.Preflight(context.Background(), Request{SourceProviderID: "kvm-1", SourceVMID: "vm-1", TargetProviderID: "kvm-2"})
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if !pf.OK || !pf.ConverterAvailable || pf.ConversionNeeded {
		t.Fatalf("same-format preflight ok=%v converterAvailable=%v conversionNeeded=%v issues=%v", pf.OK, pf.ConverterAvailable, pf.ConversionNeeded, pf.Issues)
	}
	// JSON hygiene: no issues -> [] (never null).
	b, _ := json.Marshal(pf)
	if !strings.Contains(string(b), `"issues":[]`) {
		t.Errorf("preflight JSON = %s, want \"issues\":[]", b)
	}
}

// streamGuard wraps a provider and fails the test when any read is issued while
// an export stream is open (the libvirt deadlock regression).
type streamGuard struct {
	vp.HypervisorProvider
	t         *testing.T
	open      atomic.Bool
	getVMSeen atomic.Int32
}

type guardedStream struct {
	io.ReadCloser
	g *streamGuard
}

func (s guardedStream) Close() error { s.g.open.Store(false); return s.ReadCloser.Close() }

func (g *streamGuard) ExportVM(ctx context.Context, id string, f vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	rc, info, err := g.HypervisorProvider.ExportVM(ctx, id, f)
	if err != nil {
		return nil, nil, err
	}
	g.open.Store(true)
	return guardedStream{ReadCloser: rc, g: g}, info, nil
}

func (g *streamGuard) GetVM(ctx context.Context, id string) (*vp.VMDetail, error) {
	if g.open.Load() {
		g.t.Errorf("GetVM(%s) called while the export stream is open", id)
	}
	g.getVMSeen.Add(1)
	return g.HypervisorProvider.GetVM(ctx, id)
}

func TestRunReadsSourceVMBeforeOpeningExport(t *testing.T) {
	src := &streamGuard{HypervisorProvider: sim.New("kvm-1", sim.WithKind(vp.KindKVM)), t: t}
	tgt := sim.New("hv-1", sim.WithKind(vp.KindHyperV))
	eng := New(mapReg{"kvm-1": src, "hv-1": tgt}, PassthroughConverter{})

	prog, err := eng.Run(context.Background(), Request{SourceProviderID: "kvm-1", SourceVMID: "vm-1", TargetProviderID: "hv-1"})
	if err != nil || prog.Phase != PhaseDone {
		t.Fatalf("run: %+v err=%v", prog, err)
	}
	if src.getVMSeen.Load() == 0 {
		t.Fatal("the source VM was never read (hardware sizing lost)")
	}
	// The target VM is still sized like the source.
	d, err := tgt.GetVM(context.Background(), prog.TargetVMID)
	if err != nil {
		t.Fatalf("target GetVM: %v", err)
	}
	if d.VCPUs != 2 || d.MemoryMB != 4096 {
		t.Errorf("target sizing = %d vCPU / %d MB", d.VCPUs, d.MemoryMB)
	}
}

func TestListNewestFirstWithProviderIDs(t *testing.T) {
	r := mapReg{
		"kvm-1": sim.New("kvm-1", sim.WithKind(vp.KindKVM)),
		"hv-1":  sim.New("hv-1", sim.WithKind(vp.KindHyperV)),
	}
	eng := New(r, PassthroughConverter{})
	clock := time.Unix(1_700_000_000, 0).UTC()
	eng.now = func() time.Time { clock = clock.Add(time.Second); return clock }

	if got := eng.List(); got == nil || len(got) != 0 {
		t.Fatalf("empty list = %#v, want non-nil empty slice", got)
	}
	var ids []string
	for _, vm := range []string{"vm-1", "vm-2", "vm-3"} {
		p, err := eng.Run(context.Background(), Request{SourceProviderID: "kvm-1", SourceVMID: vm, TargetProviderID: "hv-1"})
		if err != nil {
			t.Fatalf("run %s: %v", vm, err)
		}
		ids = append(ids, p.ID)
	}
	list := eng.List()
	if len(list) != 3 || list[0].ID != ids[2] || list[1].ID != ids[1] || list[2].ID != ids[0] {
		t.Fatalf("list order = %v, want newest first %v", []string{list[0].ID, list[1].ID, list[2].ID}, ids)
	}
	for _, j := range list {
		if j.SourceProviderID != "kvm-1" || j.TargetProviderID != "hv-1" || j.TargetVMID == "" {
			t.Errorf("job %s misses provider/target ids: %+v", j.ID, j)
		}
	}
	b, _ := json.Marshal(list[0])
	for _, k := range []string{`"sourceProviderId":"kvm-1"`, `"targetProviderId":"hv-1"`, `"targetVmId":"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("job JSON %s lacks %s", b, k)
		}
	}
}
