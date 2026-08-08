// modeled on server/internal/vprovider/esxi/live_vsphere_test.go
//
// These tests lock the two behaviours the 2026-08-08 capability audit found the ESXi
// provider faking: a migration that never left the process, and a "reset" that was
// really a power-on. They drive the Provider through the SAME seams the live govmomi
// backend satisfies (migrateBackend / resetBackend), so they prove the wiring without
// needing a vCenter or vcsim.
package esxi

import (
	"context"
	"errors"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// seamBackend is the in-memory sim model PLUS the migrate/reset transports, i.e. the
// shape of a live backend. Provider.MigrateVM / PowerOp(PowerReset) must therefore
// take the transport path rather than mutating the model. It records what it was
// asked to do, and can be told to fail — which is how we prove a failed transport
// can never surface as a succeeded task.
type seamBackend struct {
	*simBackend
	migrateCalls int
	resetCalls   int
	powerCalls   int
	lastPower    powerState
	lastTarget   string
	lastOpts     vp.MigrateOptions
	err          error
}

func (b *seamBackend) migrateVM(_ context.Context, _, targetHost string, opts vp.MigrateOptions) error {
	b.migrateCalls++
	b.lastTarget, b.lastOpts = targetHost, opts
	return b.err
}

func (b *seamBackend) resetVM(_ context.Context, _ string) error {
	b.resetCalls++
	return b.err
}

// powerVM stands in for PowerOnVM_Task / PowerOffVM_Task / SuspendVM_Task. Crucially it
// does NOT touch the model, so a test can prove the provider reported the transport's
// answer rather than the model's new state.
func (b *seamBackend) powerVM(_ context.Context, _ string, s powerState) error {
	b.powerCalls++
	b.lastPower = s
	return b.err
}

var (
	_ migrateBackend = (*seamBackend)(nil)
	_ resetBackend   = (*seamBackend)(nil)
	_ powerBackend   = (*seamBackend)(nil)
)

// TestMigrateVM_GoesThroughRelocateTransport proves MigrateVM calls the RelocateVM_Task
// transport (with the caller's target host and target datastore) instead of assigning
// the host onto a struct the live backend rebuilds on the next read.
func TestMigrateVM_GoesThroughRelocateTransport(t *testing.T) {
	be := &seamBackend{simBackend: newSimBackend()}
	p := New("esxi-seam", WithBackend(be))
	ctx := context.Background()

	task, err := p.MigrateVM(ctx, "vm-101", "host-12",
		vp.MigrateOptions{Live: true, TargetStorage: "datastore-1"})
	if err != nil {
		t.Fatalf("MigrateVM: %v", err)
	}
	if task == nil || task.State != vp.TaskSucceeded {
		t.Fatalf("MigrateVM task = %+v, want a succeeded task", task)
	}
	if be.migrateCalls != 1 {
		t.Fatalf("relocate transport called %d times, want exactly 1 — MigrateVM must not fake the move",
			be.migrateCalls)
	}
	if be.lastTarget != "host-12" {
		t.Errorf("relocate target = %q, want host-12", be.lastTarget)
	}
	if be.lastOpts.TargetStorage != "datastore-1" {
		t.Errorf("relocate TargetStorage = %q, want datastore-1 (storage vMotion must reach the transport)",
			be.lastOpts.TargetStorage)
	}
}

// TestMigrateVM_TransportFailureIsNeverSuccess is the anti-fake-success guard: when
// RelocateVM_Task fails, MigrateVM must return the mapped error and must NOT re-place
// the VM in the model, because the VM did not move.
func TestMigrateVM_TransportFailureIsNeverSuccess(t *testing.T) {
	be := &seamBackend{simBackend: newSimBackend(), err: vp.ErrConflict}
	p := New("esxi-seam-fail", WithBackend(be))
	ctx := context.Background()

	task, err := p.MigrateVM(ctx, "vm-101", "host-12", vp.MigrateOptions{Live: true})
	if !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("MigrateVM error = %v, want ErrConflict from the failed relocate", err)
	}
	if task != nil {
		t.Fatalf("failed relocate returned task %+v, want no task at all", task)
	}
	d, err := p.GetVM(ctx, "vm-101")
	if err != nil {
		t.Fatalf("GetVM: %v", err)
	}
	if d.HostID != "host-11" {
		t.Errorf("VM host = %q after a FAILED relocate, want it still on host-11", d.HostID)
	}
}

// TestPowerReset_GoesThroughResetTransport proves PowerReset issues ResetVM_Task on a
// running VM rather than sharing the PowerOnVM_Task branch (which left a running VM
// untouched and reported success).
func TestPowerReset_GoesThroughResetTransport(t *testing.T) {
	be := &seamBackend{simBackend: newSimBackend()}
	p := New("esxi-seam-reset", WithBackend(be))
	ctx := context.Background()

	task, err := p.PowerOp(ctx, "vm-101", vp.PowerReset) // vm-101 is seeded poweredOn
	if err != nil {
		t.Fatalf("PowerOp(reset): %v", err)
	}
	if task == nil || task.State != vp.TaskSucceeded {
		t.Fatalf("reset task = %+v, want a succeeded task", task)
	}
	if be.resetCalls != 1 {
		t.Fatalf("reset transport called %d times, want exactly 1", be.resetCalls)
	}
}

// TestPowerOp_StartStopSuspendGoThroughPowerTransport proves start / stop / suspend
// reach the real vSphere power transport instead of the no-error setPower seam whose
// failures were parked in liveBackend.lastErr (a field read nowhere).
func TestPowerOp_StartStopSuspendGoThroughPowerTransport(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		op   vp.PowerOp
		vmID string
		want powerState
	}{
		{vp.PowerStart, "vm-103", powerOn}, // vm-103 is seeded poweredOff
		{vp.PowerStop, "vm-101", powerOff}, // vm-101 is seeded poweredOn
		{vp.PowerSuspend, "vm-101", powerSuspended},
	}
	for _, tc := range cases {
		be := &seamBackend{simBackend: newSimBackend()}
		p := New("esxi-seam-power", WithBackend(be))
		task, err := p.PowerOp(ctx, tc.vmID, tc.op)
		if err != nil {
			t.Fatalf("PowerOp(%s): %v", tc.op, err)
		}
		if task == nil || task.State != vp.TaskSucceeded {
			t.Fatalf("PowerOp(%s) task = %+v, want a succeeded task", tc.op, task)
		}
		if be.powerCalls != 1 {
			t.Fatalf("PowerOp(%s): power transport called %d times, want exactly 1", tc.op, be.powerCalls)
		}
		if be.lastPower != tc.want {
			t.Errorf("PowerOp(%s): transport asked for %q, want %q", tc.op, be.lastPower, tc.want)
		}
	}
}

// TestPowerOp_RefusedByHypervisorIsNeverSuccess is the anti-fake-success guard for
// item (a) of the 2026-08-09 wave: when vCenter REFUSES PowerOnVM_Task /
// PowerOffVM_Task / SuspendVM_Task, PowerOp must return that error and no task. Before
// the fix the refusal went into liveBackend.lastErr and the caller got TaskSucceeded.
func TestPowerOp_RefusedByHypervisorIsNeverSuccess(t *testing.T) {
	ctx := context.Background()
	for _, op := range []vp.PowerOp{vp.PowerStart, vp.PowerStop, vp.PowerSuspend, vp.PowerResume} {
		be := &seamBackend{simBackend: newSimBackend(), err: vp.ErrConflict}
		p := New("esxi-seam-power-fail", WithBackend(be))
		task, err := p.PowerOp(ctx, "vm-101", op)
		if !errors.Is(err, vp.ErrConflict) {
			t.Fatalf("PowerOp(%s) error = %v, want ErrConflict from the refused task", op, err)
		}
		if task != nil {
			t.Fatalf("PowerOp(%s) returned task %+v after a REFUSED power op, want no task at all", op, task)
		}
	}
}

// TestPowerReset_OnNonRunningVMIsRejected pins the precondition: vSphere faults
// ResetVM_Task with InvalidPowerState on a VM that is not powered on, so the provider
// returns ErrConflict — it must NOT quietly power the VM on instead, and must not
// bother the transport.
func TestPowerReset_OnNonRunningVMIsRejected(t *testing.T) {
	be := &seamBackend{simBackend: newSimBackend()}
	p := New("esxi-seam-reset-off", WithBackend(be))
	ctx := context.Background()

	if _, err := p.PowerOp(ctx, "vm-103", vp.PowerReset); !errors.Is(err, vp.ErrConflict) { // vm-103 is poweredOff
		t.Fatalf("PowerOp(reset) on a poweredOff VM = %v, want ErrConflict", err)
	}
	if be.resetCalls != 0 {
		t.Errorf("reset transport called %d times for a poweredOff VM, want 0", be.resetCalls)
	}
	d, err := p.GetVM(ctx, "vm-103")
	if err != nil {
		t.Fatalf("GetVM: %v", err)
	}
	if d.State != vp.StateStopped {
		t.Errorf("VM state = %q after a rejected reset, want it left stopped (reset must not become a start)", d.State)
	}
}
