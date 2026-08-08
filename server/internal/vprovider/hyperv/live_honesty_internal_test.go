// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
package hyperv

import (
	"errors"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// These tests lock the two "no fake success" guarantees added alongside the ExportVM one
// (export_live_internal_test.go): a LIVE backend never gets fabricated metrics, and
// power_reset is never silently mapped onto start. Both use the in-memory WMI fake
// wrapped so it REPORTS isLive()==true, which is how the live code paths are exercised
// on Linux/CI without a Hyper-V host.

// resetRecorderBackend is a live-reporting backend that ALSO satisfies the optional
// resetBackend seam, so it exercises the real PowerReset delegation (and the propagation
// of a hypervisor refusal) without a host.
type resetRecorderBackend struct {
	*simBackend
	calls []string
	err   error
}

func (b *resetRecorderBackend) isLive() bool { return true }

func (b *resetRecorderBackend) resetVM(vmID string) error {
	b.calls = append(b.calls, vmID)
	return b.err
}

// firstVMID returns a VM id from the seeded inventory.
func firstVMID(t *testing.T, p *Provider) string {
	t.Helper()
	vms, err := p.ListVMs(t.Context(), vp.ListOptions{})
	if err != nil || len(vms) == 0 {
		t.Fatalf("ListVMs: err=%v n=%d", err, len(vms))
	}
	return vms[0].ID
}

// TestGetMetrics_LivePathNeverFabricated asserts that a LIVE backend that does not
// implement metricsBackend (today: the WinRM transport, whose provider runs on Linux)
// gets a CLEAR error instead of the deterministic sim fixture. The fixture used to be
// served for real hosts and fed the alarm engine with invented CPU/memory numbers.
func TestGetMetrics_LivePathNeverFabricated(t *testing.T) {
	p := New("hyperv-live-metrics", WithBackend(liveLikeBackend{newSimBackend()}))
	defer p.Close()

	series, err := p.GetMetrics(t.Context(), firstVMID(t, p), vp.MetricWindow{StepSecond: 10})
	if !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("live GetMetrics without a metrics backend must return ErrUnsupported, got series=%+v err=%v", series, err)
	}
	if series != nil {
		t.Fatalf("live GetMetrics must return no series at all, got %+v", series)
	}
	// The unknown-entity gate must still run BEFORE the live refusal, so a bad id stays
	// a 404 rather than becoming an "unsupported".
	if _, err := p.GetMetrics(t.Context(), "missing-entity", vp.MetricWindow{}); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("GetMetrics(missing) must return ErrNotFound, got %v", err)
	}
}

// TestGetMetrics_SimPathFixtureAllowed documents the converse: the non-live in-memory
// fake still serves its deterministic series, which is what the contract conformance
// suite exercises. It is test data by construction — isLive()==false.
func TestGetMetrics_SimPathFixtureAllowed(t *testing.T) {
	p := New("hyperv-sim-metrics")
	defer p.Close()

	series, err := p.GetMetrics(t.Context(), firstVMID(t, p), vp.MetricWindow{StepSecond: 10})
	if err != nil {
		t.Fatalf("sim GetMetrics: %v", err)
	}
	if series == nil || len(series.Samples) == 0 {
		t.Fatalf("sim GetMetrics must keep serving its fixture, got %+v", series)
	}
}

// TestPowerReset_LiveWithoutResetSeamErrors asserts that a live backend with no reset
// implementation refuses instead of falling back to "start" (which, on an already-running
// VM, changed nothing and reported success).
func TestPowerReset_LiveWithoutResetSeamErrors(t *testing.T) {
	p := New("hyperv-live-reset", WithBackend(liveLikeBackend{newSimBackend()}))
	defer p.Close()

	task, err := p.PowerOp(t.Context(), firstVMID(t, p), vp.PowerReset)
	if !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("live PowerReset without a reset backend must return ErrUnsupported, got task=%+v err=%v", task, err)
	}
	if task != nil {
		t.Fatalf("live PowerReset without a reset backend must not report a task, got %+v", task)
	}
	// Start / stop / suspend now refuse too. The void setState seam cannot report a
	// refusal, so a live backend lacking setStateErr would turn "Hyper-V refused to
	// start this VM" into a succeeded task — which is exactly what the COM backend did
	// until it grew setStateErr. Every real live backend (WinRM and COM) implements the
	// powerBackend seam today; this guard is what keeps the next one from regressing.
	if _, err := p.PowerOp(t.Context(), firstVMID(t, p), vp.PowerStart); err == nil {
		t.Fatal("PowerStart on a live backend without setStateErr must refuse, not report success")
	}
}

// TestPowerReset_DelegatesToResetBackend asserts PowerReset reaches the real reset
// implementation with the right VM id, and that a hypervisor refusal (e.g. WMI
// ReturnValue 32775 on a stopped VM) surfaces as a FAILED call, not a succeeded task.
func TestPowerReset_DelegatesToResetBackend(t *testing.T) {
	be := &resetRecorderBackend{simBackend: newSimBackend()}
	p := New("hyperv-reset-seam", WithBackend(be))
	defer p.Close()

	id := firstVMID(t, p)
	task, err := p.PowerOp(t.Context(), id, vp.PowerReset)
	if err != nil {
		t.Fatalf("PowerReset: %v", err)
	}
	if task == nil || !task.Done() || task.State != vp.TaskSucceeded {
		t.Fatalf("PowerReset task=%+v want succeeded", task)
	}
	if len(be.calls) != 1 || be.calls[0] != id {
		t.Fatalf("resetVM calls=%v want exactly [%s] — reset must not be routed through setState", be.calls, id)
	}

	// A refusal from the hypervisor must NOT become a successful task.
	be.err = errors.New("RequestStateChange(Reboot) ReturnValue=32775")
	task, err = p.PowerOp(t.Context(), id, vp.PowerReset)
	if err == nil {
		t.Fatalf("a refused reset must return an error, got task=%+v", task)
	}
	if task != nil {
		t.Fatalf("a refused reset must not report a task, got %+v", task)
	}
}
