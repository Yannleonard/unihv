// modeled on server/internal/vprovider/xen/live_xapi_test.go
//
// These tests lock the two behaviours the 2026-08-08 capability audit found the Xen
// provider faking: a migration that never left the process, and a "reset" that was
// really a VM.start. They drive the Provider through the SAME seams the live XAPI
// backend satisfies (migrateBackend / resetBackend), so they prove the wiring without
// needing a XenServer / XCP-ng pool.
package xen

import (
	"context"
	"errors"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

const (
	simRunningVM = "OpaqueRef:vm-seed-1" // seeded Running, resident on OpaqueRef:host-1
	simHaltedVM  = "OpaqueRef:vm-seed-3" // seeded Halted, resident on OpaqueRef:host-2
	simHost1     = "OpaqueRef:host-1"
	simHost2     = "OpaqueRef:host-2"
)

// seamBackend is the in-memory XAPI model PLUS the migrate/reset transports, i.e. the
// shape of a live backend. Provider.MigrateVM / PowerOp(PowerReset) must therefore
// take the transport path rather than mutating the model. It records what it was
// asked to do, and can be told to fail — which is how we prove a failed transport can
// never surface as a succeeded task.
type seamBackend struct {
	*simBackend
	migrateCalls int
	resetCalls   int
	powerCalls   int
	lastPower    xapiPowerState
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

// powerVM stands in for VM.start / VM.resume / VM.clean_shutdown / VM.suspend.
// Crucially it does NOT touch the model, so a test can prove the provider reported the
// transport's answer rather than the model's new power_state.
func (b *seamBackend) powerVM(_ context.Context, _ string, s xapiPowerState) error {
	b.powerCalls++
	b.lastPower = s
	return b.err
}

var (
	_ migrateBackend = (*seamBackend)(nil)
	_ resetBackend   = (*seamBackend)(nil)
	_ powerBackend   = (*seamBackend)(nil)
)

// TestMigrateVM_GoesThroughPoolMigrateTransport proves MigrateVM calls the
// VM.pool_migrate transport with the caller's target host and Live flag instead of
// assigning the resident host onto a record the live backend rebuilds on the next
// VM.get_all_records.
func TestMigrateVM_GoesThroughPoolMigrateTransport(t *testing.T) {
	be := &seamBackend{simBackend: newSimBackend()}
	p := New("xen-seam", WithBackend(be))
	ctx := context.Background()

	task, err := p.MigrateVM(ctx, simRunningVM, simHost2, vp.MigrateOptions{Live: true})
	if err != nil {
		t.Fatalf("MigrateVM: %v", err)
	}
	if task == nil || task.State != vp.TaskSucceeded {
		t.Fatalf("MigrateVM task = %+v, want a succeeded task", task)
	}
	if be.migrateCalls != 1 {
		t.Fatalf("pool_migrate transport called %d times, want exactly 1 — MigrateVM must not fake the move",
			be.migrateCalls)
	}
	if be.lastTarget != simHost2 {
		t.Errorf("pool_migrate target = %q, want %q", be.lastTarget, simHost2)
	}
	if !be.lastOpts.Live {
		t.Error("pool_migrate lost the caller's Live flag (it maps onto XAPI's own \"live\" option key)")
	}
}

// TestMigrateVM_TransportFailureIsNeverSuccess is the anti-fake-success guard: when
// VM.pool_migrate faults, MigrateVM must return the mapped error and must NOT re-place
// the VM in the model, because the VM did not move.
func TestMigrateVM_TransportFailureIsNeverSuccess(t *testing.T) {
	be := &seamBackend{simBackend: newSimBackend(), err: vp.ErrConflict}
	p := New("xen-seam-fail", WithBackend(be))
	ctx := context.Background()

	task, err := p.MigrateVM(ctx, simRunningVM, simHost2, vp.MigrateOptions{Live: true})
	if !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("MigrateVM error = %v, want ErrConflict from the failed pool_migrate", err)
	}
	if task != nil {
		t.Fatalf("failed pool_migrate returned task %+v, want no task at all", task)
	}
	d, err := p.GetVM(ctx, simRunningVM)
	if err != nil {
		t.Fatalf("GetVM: %v", err)
	}
	if d.HostID != simHost1 {
		t.Errorf("VM host = %q after a FAILED pool_migrate, want it still on %s", d.HostID, simHost1)
	}
}

// TestPowerReset_GoesThroughHardRebootTransport proves PowerReset issues
// VM.hard_reboot on a Running VM rather than sharing the VM.start branch (which left a
// Running VM untouched and reported success).
func TestPowerReset_GoesThroughHardRebootTransport(t *testing.T) {
	be := &seamBackend{simBackend: newSimBackend()}
	p := New("xen-seam-reset", WithBackend(be))
	ctx := context.Background()

	task, err := p.PowerOp(ctx, simRunningVM, vp.PowerReset)
	if err != nil {
		t.Fatalf("PowerOp(reset): %v", err)
	}
	if task == nil || task.State != vp.TaskSucceeded {
		t.Fatalf("reset task = %+v, want a succeeded task", task)
	}
	if be.resetCalls != 1 {
		t.Fatalf("hard_reboot transport called %d times, want exactly 1", be.resetCalls)
	}
}

// TestPowerOp_StartStopSuspendGoThroughPowerTransport proves start / stop / suspend
// reach the real XAPI power transport instead of the no-error setPowerState seam whose
// failures were parked in liveBackend.lastErr (a field read nowhere).
func TestPowerOp_StartStopSuspendGoThroughPowerTransport(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		op   vp.PowerOp
		vmID string
		want xapiPowerState
	}{
		{vp.PowerStart, simHaltedVM, psRunning},
		{vp.PowerStop, simRunningVM, psHalted},
		{vp.PowerSuspend, simRunningVM, psSuspended},
	}
	for _, tc := range cases {
		be := &seamBackend{simBackend: newSimBackend()}
		p := New("xen-seam-power", WithBackend(be))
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

// TestPowerOp_RefusedByPoolIsNeverSuccess is the anti-fake-success guard for item (a)
// of the 2026-08-09 wave: when XAPI REFUSES VM.start / VM.clean_shutdown / VM.suspend
// (VM_BAD_POWER_STATE, HOST_NOT_ENOUGH_FREE_MEMORY...), PowerOp must return that error
// and no task. Before the fix the refusal went into liveBackend.lastErr and the caller
// got TaskSucceeded.
func TestPowerOp_RefusedByPoolIsNeverSuccess(t *testing.T) {
	ctx := context.Background()
	for _, op := range []vp.PowerOp{vp.PowerStart, vp.PowerStop, vp.PowerSuspend, vp.PowerResume} {
		be := &seamBackend{simBackend: newSimBackend(), err: vp.ErrConflict}
		p := New("xen-seam-power-fail", WithBackend(be))
		task, err := p.PowerOp(ctx, simRunningVM, op)
		if !errors.Is(err, vp.ErrConflict) {
			t.Fatalf("PowerOp(%s) error = %v, want ErrConflict from the refused call", op, err)
		}
		if task != nil {
			t.Fatalf("PowerOp(%s) returned task %+v after a REFUSED power op, want no task at all", op, task)
		}
	}
}

// TestPowerReset_OnNonRunningVMIsRejected pins the precondition: XAPI answers
// VM_BAD_POWER_STATE for hard_reboot on a Halted VM, so the provider returns
// ErrConflict — it must NOT quietly start the VM instead, and must not bother the
// transport.
func TestPowerReset_OnNonRunningVMIsRejected(t *testing.T) {
	be := &seamBackend{simBackend: newSimBackend()}
	p := New("xen-seam-reset-halted", WithBackend(be))
	ctx := context.Background()

	if _, err := p.PowerOp(ctx, simHaltedVM, vp.PowerReset); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("PowerOp(reset) on a Halted VM = %v, want ErrConflict", err)
	}
	if be.resetCalls != 0 {
		t.Errorf("hard_reboot transport called %d times for a Halted VM, want 0", be.resetCalls)
	}
	d, err := p.GetVM(ctx, simHaltedVM)
	if err != nil {
		t.Fatalf("GetVM: %v", err)
	}
	if d.State != vp.StateStopped {
		t.Errorf("VM state = %q after a rejected reset, want it left stopped (reset must not become a start)", d.State)
	}
}

// TestLiveXAPI_MigrateVM_RefusesStorageMigration pins the honest refusal: VM.pool_migrate
// cannot move VDIs between SRs (that is VM.migrate_send), so a caller asking for a target
// SR must get ErrUnsupported instead of a VM that moves while its disks stay put. No
// session is needed: the refusal happens before any XML-RPC call.
func TestLiveXAPI_MigrateVM_RefusesStorageMigration(t *testing.T) {
	be := &liveBackend{}
	err := be.migrateVM(context.Background(), simRunningVM, simHost2,
		vp.MigrateOptions{Live: true, TargetStorage: "OpaqueRef:sr-2"})
	if !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("migrateVM with TargetStorage = %v, want ErrUnsupported (storage XenMotion is not implemented)", err)
	}
}
