package kvm

import (
	"context"
	"errors"
	"strings"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// recordingBackend embeds the seeded sim backend and records which lifecycle seam
// method the provider called. It exists to pin down the ROUTING, which is the whole
// point of the fix: a Start must never reach resetDomain (virDomainReset), because on
// a real libvirt host that is a hard power-cycle of a live guest — no ACPI event, no
// filesystem flush — which used to be reported back as a successful start.
type recordingBackend struct {
	*simBackend
	states []libvirtState
	resets int
}

func (b *recordingBackend) setDomainState(uuid string, s libvirtState) error {
	b.states = append(b.states, s)
	return b.simBackend.setDomainState(uuid, s)
}

func (b *recordingBackend) resetDomain(uuid string) error {
	b.resets++
	return b.simBackend.resetDomain(uuid)
}

// TestPowerStartOnRunningDomainNeverResets proves the audit finding is fixed: PowerStart
// against an already-RUNNING domain takes the setDomainState(domRunning) path (a no-op
// success on the live backend) and does NOT call the destructive reset path.
func TestPowerStartOnRunningDomainNeverResets(t *testing.T) {
	be := &recordingBackend{simBackend: newSimBackend()}
	p := New("kvm-start-noreset", WithBackend(be))
	ctx := context.Background()

	// dom-seed-1 is seeded RUNNING (libvirt state 1).
	if d, ok := be.getDomain("dom-seed-1"); !ok || d.State != domRunning {
		t.Fatalf("precondition: dom-seed-1 must be seeded running, got %+v", d)
	}

	if _, err := p.PowerOp(ctx, "dom-seed-1", vp.PowerStart); err != nil {
		t.Fatalf("PowerStart on a running domain must succeed (already in the requested state): %v", err)
	}
	if be.resets != 0 {
		t.Fatalf("PowerStart called the reset path %d time(s); a start must NEVER reset a running guest", be.resets)
	}
	if len(be.states) != 1 || be.states[0] != domRunning {
		t.Fatalf("PowerStart drove states %v, want exactly [domRunning]", be.states)
	}
	if d, _ := be.getDomain("dom-seed-1"); d.State != domRunning {
		t.Fatalf("domain state after PowerStart = %q, want running", d.State.raw())
	}
}

// TestPowerResetUsesRealResetPath proves (b): PowerReset still performs a REAL reset —
// it routes to resetDomain (DomainReset on the live backend), not to setDomainState.
func TestPowerResetUsesRealResetPath(t *testing.T) {
	be := &recordingBackend{simBackend: newSimBackend()}
	p := New("kvm-reset", WithBackend(be))

	if _, err := p.PowerOp(context.Background(), "dom-seed-1", vp.PowerReset); err != nil {
		t.Fatalf("PowerReset on a running domain: %v", err)
	}
	if be.resets != 1 {
		t.Fatalf("PowerReset called the reset path %d time(s), want 1", be.resets)
	}
	if len(be.states) != 0 {
		t.Fatalf("PowerReset must not drive setDomainState, got %v", be.states)
	}
}

// TestPowerResetOnStoppedDomainIsAConflict proves reset carries a real precondition:
// resetting a shut-off domain is refused (ErrConflict) instead of being silently
// turned into a start, which would be a different operation than the one requested.
func TestPowerResetOnStoppedDomainIsAConflict(t *testing.T) {
	p := New("kvm-reset-stopped")
	ctx := context.Background()

	// dom-seed-3 is seeded SHUTOFF (libvirt state 5).
	if _, err := p.PowerOp(ctx, "dom-seed-3", vp.PowerReset); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("PowerReset on a stopped domain = %v, want vp.ErrConflict", err)
	}
}

// migratorBackend embeds the sim backend and additionally satisfies hostMigrator,
// which is how MigrateVM recognizes "a REAL hypervisor is behind this backend". A
// provider wired with it therefore takes exactly the branch a live libvirt connection
// takes.
type migratorBackend struct {
	*simBackend
}

func (b *migratorBackend) migrate(uuid, destURI string, live bool) error {
	return vp.ErrUnsupported
}

// TestMigrateVMOnRealBackendRefusesCrossHost proves MigrateVM no longer fabricates: with
// a real (hostMigrator) backend it returns a hard error for a cross-host move instead of
// re-pointing the in-memory HostID and reporting success.
func TestMigrateVMOnRealBackendRefusesCrossHost(t *testing.T) {
	be := &migratorBackend{simBackend: newSimBackend()}
	p := New("kvm-migrate-real", WithBackend(be))

	before, _ := be.getDomain("dom-seed-1") // seeded on node-1
	if before.HostID != "node-1" {
		t.Fatalf("precondition: dom-seed-1 must start on node-1, got %q", before.HostID)
	}
	task, err := p.MigrateVM(context.Background(), "dom-seed-1", "node-2", vp.MigrateOptions{Live: true})
	if err == nil {
		t.Fatalf("cross-host MigrateVM on a real backend must error, got task %+v", task)
	}
	if !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("MigrateVM error = %v, want vp.ErrUnsupported", err)
	}
	if after, _ := be.getDomain("dom-seed-1"); after.HostID != "node-1" {
		t.Fatalf("a refused migration must not move the model: HostID = %q, want node-1", after.HostID)
	}
}

// TestMigrateVMSameHostIsAnHonestNoOp: migrating to the host the domain already sits on
// is the ONLY target a real libvirt connection can resolve (one connection == one host).
// It succeeds, and the task says plainly that nothing moved.
func TestMigrateVMSameHostIsAnHonestNoOp(t *testing.T) {
	p := New("kvm-migrate-same", WithBackend(&migratorBackend{simBackend: newSimBackend()}))
	task, err := p.MigrateVM(context.Background(), "dom-seed-1", "node-1", vp.MigrateOptions{Live: true})
	if err != nil {
		t.Fatalf("same-host MigrateVM: %v", err)
	}
	if !strings.Contains(task.Message, "no migration performed") {
		t.Fatalf("task message = %q, want it to state that no migration was performed", task.Message)
	}
}

// TestEvacuationReportsFailuresHonestly proves the maintenance note no longer claims an
// evacuation that did not happen: when every MigrateVM fails, the note must say the
// evacuation was INCOMPLETE and that the VMs are still on the host — not "evacuated 0".
func TestEvacuationReportsFailuresHonestly(t *testing.T) {
	be := &migratorBackend{simBackend: newSimBackend()}
	p := New("kvm-evac-honest", WithBackend(be))

	task, err := p.EnterMaintenance(context.Background(), "node-1", true)
	if err != nil {
		t.Fatalf("EnterMaintenance: %v", err)
	}
	if !strings.Contains(task.Message, "INCOMPLETE") {
		t.Fatalf("note = %q, want it to report an INCOMPLETE evacuation", task.Message)
	}
	if !strings.Contains(task.Message, "still on node-1") {
		t.Fatalf("note = %q, want it to say the VMs are still on the host", task.Message)
	}
	// And the model must match the note: the running VMs really are still there.
	for _, d := range be.listDomains() {
		if d.UUID == "dom-seed-1" && d.HostID != "node-1" {
			t.Fatalf("failed migration moved the model anyway: %s is on %s", d.UUID, d.HostID)
		}
	}
	// The host is still marked maintenance (that part did succeed).
	if got := findHostState(t, p, "node-1"); got != vp.NodeMaintenance {
		t.Fatalf("node-1 state = %q, want maintenance", got)
	}
}
