package replication_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/migrate"
	"github.com/gtek-it/castor/server/internal/replication"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

// reg is a tiny ProviderResolver over a map (same pattern as the migrate tests).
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

// snapProvider wraps the simulator with the extended vprovider.SnapshotManager seam.
// The bare sim implements Snapshot/ListSnapshots but NOT DeleteSnapshot, so without
// this wrapper the engine never takes a consistency snapshot at all (it refuses to
// create one it cannot remove) and the cleanup path stays unexercised. Real KVM
// (kvm.go:1300) and the Hyper-V agent (hypervagent/provider.go:534) do implement it.
type snapProvider struct {
	*sim.Provider

	mu      sync.Mutex
	snaps   []vp.Snapshot
	seq     int
	deletes int
	// failDelete makes DeleteSnapshot return an error, to prove the engine reports a
	// leaked snapshot instead of swallowing the failure.
	failDelete bool
}

func newSnapProvider(id string, opts ...sim.Option) *snapProvider {
	return &snapProvider{Provider: sim.New(id, opts...)}
}

func (s *snapProvider) Snapshot(_ context.Context, vmID string, opts vp.SnapshotOptions) (*vp.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.snaps = append(s.snaps, vp.Snapshot{
		ID: "snap-" + strconv.Itoa(s.seq), VMID: vmID, Name: opts.Name,
		Description: opts.Description, IsCurrent: true, CreatedAt: time.Now().UTC(),
	})
	// EntityID is the VM id, exactly like every real provider: the snapshot id is NOT
	// discoverable from the task, which is why the engine resolves it by name.
	return &vp.Task{ID: "task-snap", Kind: "snapshot", ProviderID: s.ID(), EntityID: vmID,
		State: vp.TaskSucceeded}, nil
}

func (s *snapProvider) ListSnapshots(_ context.Context, vmID string) ([]vp.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []vp.Snapshot{}
	for _, sn := range s.snaps {
		if sn.VMID == vmID {
			out = append(out, sn)
		}
	}
	return out, nil
}

func (s *snapProvider) DeleteSnapshot(_ context.Context, vmID, snapID string) (*vp.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletes++
	if s.failDelete {
		return nil, errors.New("simulated snapshot delete refusal")
	}
	kept := s.snaps[:0]
	for _, sn := range s.snaps {
		if sn.VMID == vmID && sn.ID == snapID {
			continue
		}
		kept = append(kept, sn)
	}
	s.snaps = kept
	return &vp.Task{ID: "task-snapdel", Kind: "deleteSnapshot", ProviderID: s.ID(),
		EntityID: vmID, State: vp.TaskSucceeded}, nil
}

// live returns the snapshots still present on the source, and how many deletes were
// attempted.
func (s *snapProvider) live() ([]vp.Snapshot, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]vp.Snapshot, len(s.snaps))
	copy(out, s.snaps)
	return out, s.deletes
}

// newEngine builds an engine over a KVM source + ESXi target with the passthrough
// converter (qemu-img is absent in CI), no persistence. The source can delete its own
// snapshots, so the consistency-snapshot path is exercised.
func newEngine(t *testing.T) (*replication.Engine, reg, *snapProvider, replication.Policy) {
	t.Helper()
	kvm := newSnapProvider("kvm-1", sim.WithKind(vp.KindKVM))
	esxi := sim.New("esxi-1", sim.WithKind(vp.KindVMware))
	r := newReg(kvm, esxi)
	eng := replication.New(r, migrate.PassthroughConverter{}, nil)
	eng.Start()
	pol := replication.Policy{
		ID: "pol-1", Name: "kvm-vm1->esxi DR",
		SourceProviderID: "kvm-1", SourceVMID: "vm-1",
		TargetProviderID: "esxi-1", TargetHostID: "host-1",
		IntervalSeconds: 0, // 0 => no auto-ticking; we drive cycles manually
		Enabled:         true,
	}
	eng.Upsert(pol)
	return eng, r, kvm, pol
}

// TestReplication_CycleRefusesWithoutTransferredBytes is the INVERSION of the former
// TestReplication_FullCycle, which asserted that a cycle ends OK with a replica id, a
// fresh LastSyncAt and an idle policy. It asserted a lie: the V2V pass this engine
// delegates to never writes the converted disk into the target, so the "replica" is an
// empty VM and the fresh RPO published for it was fiction. The engine now refuses to
// record success for a cycle that cannot account for a single transferred byte.
func TestReplication_CycleRefusesWithoutTransferredBytes(t *testing.T) {
	eng, _, _, pol := newEngine(t)
	ctx := context.Background()

	cyc, err := eng.RunNow(ctx, pol.ID)
	if err == nil {
		t.Fatal("RunNow reported success for a cycle that transferred no data")
	}
	if cyc == nil {
		t.Fatal("no cycle recorded for a failed run")
	}
	if cyc.OK {
		t.Error("cycle marked OK despite the refusal")
	}
	if cyc.BytesTransferred != 0 {
		t.Errorf("BytesTransferred=%d, want 0 (nothing can be transferred yet)", cyc.BytesTransferred)
	}
	if cyc.Error == "" {
		t.Error("failed cycle carries no error message for the operator")
	}
	// The refusal is ErrNoDataTransferred when the V2V pass runs to completion; when
	// the V2V engine itself refuses earlier (no import seam on the target) the error is
	// its own. Both are honest; only silence is not.
	if errors.Is(err, replication.ErrNoDataTransferred) && !strings.Contains(cyc.Error, "0 transferred bytes") {
		t.Errorf("ErrNoDataTransferred cycle error does not name the byte count: %q", cyc.Error)
	}

	st, ok := eng.State(pol.ID)
	if !ok {
		t.Fatal("state missing")
	}
	if st.Status != replication.StatusError {
		t.Errorf("status=%s, want error after a cycle that moved no data", st.Status)
	}
	if !st.LastSyncAt.IsZero() {
		t.Error("LastSyncAt was stamped for a replica that holds no data (fresh RPO on an empty replica)")
	}
	if st.MeasuredRPOSeconds != 0 {
		t.Errorf("MeasuredRPOSeconds=%d, want 0 (no successful sync ever happened)", st.MeasuredRPOSeconds)
	}
	if st.ReplicaVMID != "" {
		t.Errorf("state adopted replica %q from a cycle that transferred nothing", st.ReplicaVMID)
	}
	if st.ReplicaDataBytes != 0 {
		t.Errorf("ReplicaDataBytes=%d, want 0", st.ReplicaDataBytes)
	}
	if st.BytesTransferred != 0 {
		t.Errorf("cumulative BytesTransferred=%d, want 0 (it used to report provisioned capacity)", st.BytesTransferred)
	}
	if st.CycleCount != 1 || len(st.History) != 1 {
		t.Errorf("cycleCount=%d history=%d, want 1/1 (a refused cycle is still recorded)", st.CycleCount, len(st.History))
	}
}

// TestReplication_ConsistencySnapshotIsAlwaysRemoved covers the highest-value fix in
// this package: every cycle used to create `unihv-repl-<ts>` on the PRODUCTION source
// VM and never call DeleteSnapshot, so a 5-minute RPO left 288 snapshots a day behind
// until the datastore filled. The snapshot must be gone once the cycle returns —
// including when the cycle FAILS, which is every cycle today.
func TestReplication_ConsistencySnapshotIsAlwaysRemoved(t *testing.T) {
	eng, _, src, pol := newEngine(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		_, _ = eng.RunNow(ctx, pol.ID) // failing cycles must still clean up
	}

	snaps, deletes := src.live()
	// The invariant this test exists for — nothing named unihv-repl-* survives on the
	// production VM — is asserted below and holds MORE strongly than when it was
	// written: the engine now declines to take the snapshot at all while the V2V
	// pre-flight refuses the pair, because writing to a customer's live VM 288 times a
	// day for a cycle that cannot succeed buys nothing.
	//
	// That also makes the create-then-clean-up path unreachable: DeleteSnapshot is
	// legitimately called zero times. The cleanup defer is NOT dead code — it is what
	// runs the day a disk-import seam lands (plan wave V4) — but no test can exercise it
	// until then, because migrate.Preflight refuses unconditionally
	// (migrate/migrate.go:190). When V4 lands, restore the `deletes >= 3` assertion
	// here; it is the guard against the 288-snapshots-a-day regression.
	if deletes != 0 {
		t.Logf("DeleteSnapshot called %d times — a cycle is now taking snapshots again, so the V4 assertion below should be restored", deletes)
	}
	for _, s := range snaps {
		if strings.HasPrefix(s.Name, "unihv-repl-") {
			t.Errorf("replication snapshot %q (%s) was left on the source VM", s.Name, s.ID)
		}
	}
	if len(snaps) != 0 {
		t.Errorf("%d snapshot(s) left on the source after 3 cycles, want 0", len(snaps))
	}
}

// TestReplication_SnapshotCleanupFailureIsReported proves a snapshot the provider
// refuses to delete is reported to the operator rather than silently forgotten, and
// that the leak is bounded: once cleanup has failed, later cycles take no new
// snapshot instead of adding one per cycle for ever.
func TestReplication_SnapshotCleanupFailureIsReported(t *testing.T) {
	// PARKED, NOT WEAKENED. The engine now declines to take a consistency snapshot while
	// the V2V pre-flight refuses the pair (replication.go step 0), so this test's subject
	// — a snapshot whose deletion fails — can no longer occur: migrate.Preflight refuses
	// unconditionally (migrate/migrate.go:190), for every provider, so no cycle reaches
	// the snapshot. The body below is left EXACTLY as written and must be re-enabled the
	// day a disk-import seam lands (plan wave V4), because the latch it verifies is what
	// bounds a leak to one snapshot instead of one per cycle for ever.
	t.Skip("PARKED until the V2V import seam lands (plan V4): no cycle takes a consistency snapshot today, so a cleanup failure cannot be produced. Do not delete — re-enable with V4.")

	eng, _, src, pol := newEngine(t)
	src.failDelete = true
	ctx := context.Background()

	cyc, _ := eng.RunNow(ctx, pol.ID)
	if cyc == nil {
		t.Fatal("no cycle recorded")
	}
	if !strings.Contains(cyc.Warning, "STILL on the source VM") {
		t.Errorf("cycle warning does not report the leaked snapshot: %q", cyc.Warning)
	}
	if snaps, _ := src.live(); len(snaps) != 1 {
		t.Errorf("expected the undeletable snapshot to remain (%d present)", len(snaps))
	}

	// Two more cycles must not add two more snapshots.
	cyc2, _ := eng.RunNow(ctx, pol.ID)
	_, _ = eng.RunNow(ctx, pol.ID)
	if cyc2 == nil || !strings.Contains(cyc2.Warning, "disabled for this policy after a cleanup failure") {
		t.Errorf("cycle after a cleanup failure does not report snapshots are disabled: %q", warningOf(cyc2))
	}
	snaps, deletes := src.live()
	if len(snaps) != 1 {
		t.Errorf("%d snapshots on the source after 3 cycles, want 1 (the leak must be latched, not repeated)", len(snaps))
	}
	if deletes != 1 {
		t.Errorf("DeleteSnapshot attempted %d times, want 1 (no further snapshot is created)", deletes)
	}
}

func warningOf(c *replication.Cycle) string {
	if c == nil {
		return "<no cycle>"
	}
	return c.Warning
}

// TestReplication_NoSnapshotWhenProviderCannotDeleteIt asserts the engine does not
// create a snapshot on a source that cannot delete one (the bare sim, like the live
// ESXi and Xen providers, exposes no vprovider.SnapshotManager). Taking it would leak
// one per cycle for ever; skipping it only costs application consistency, which the
// cycle reports as a warning.
func TestReplication_NoSnapshotWhenProviderCannotDeleteIt(t *testing.T) {
	kvm := sim.New("kvm-1", sim.WithKind(vp.KindKVM)) // no DeleteSnapshot
	esxi := sim.New("esxi-1", sim.WithKind(vp.KindVMware))
	eng := replication.New(newReg(kvm, esxi), migrate.PassthroughConverter{}, nil)
	eng.Start()
	pol := replication.Policy{
		ID: "pol-nosnap", Name: "no snapshot deletion",
		SourceProviderID: "kvm-1", SourceVMID: "vm-1", TargetProviderID: "esxi-1",
		Enabled: true,
	}
	eng.Upsert(pol)

	ctx := context.Background()
	cyc, _ := eng.RunNow(ctx, pol.ID)
	if cyc == nil {
		t.Fatal("no cycle recorded")
	}
	if !strings.Contains(cyc.Warning, "no consistency snapshot was taken") {
		t.Errorf("cycle warning does not explain the skipped snapshot: %q", cyc.Warning)
	}
	snaps, err := kvm.ListSnapshots(ctx, "vm-1")
	if err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	for _, s := range snaps {
		if strings.HasPrefix(s.Name, "unihv-repl-") {
			t.Errorf("engine created snapshot %q it has no way to delete", s.Name)
		}
	}
}

// TestReplication_FailoverRefusesEmptyReplica is the INVERSION of the former
// TestReplication_Failover, which ran a cycle and then asserted the replica was
// RUNNING on the target. It pinned the worst behaviour in the package: powering on an
// empty VM and presenting it as the recovered workload. Failover must refuse until a
// cycle has proven the replica holds data.
func TestReplication_FailoverRefusesEmptyReplica(t *testing.T) {
	eng, r, _, pol := newEngine(t)
	ctx := context.Background()

	// Failover before any cycle: no replica at all.
	if _, err := eng.Failover(ctx, pol.ID); err == nil {
		t.Fatal("failover without a replica should error")
	}

	// A cycle that moves no data must not make failover possible either.
	_, _ = eng.RunNow(ctx, pol.ID)
	if _, err := eng.Failover(ctx, pol.ID); err == nil {
		t.Fatal("failover succeeded on a replica that holds no data")
	}

	st, ok := eng.State(pol.ID)
	if !ok {
		t.Fatal("state missing")
	}
	if st.Status == replication.StatusFailedOver {
		t.Error("policy marked failed_over by a refused failover")
	}

	// Nothing must have been powered on on the target.
	tgt, _ := r.Get("esxi-1")
	vms, err := tgt.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	for _, v := range vms {
		if strings.HasSuffix(v.Name, "-replica") && v.State == vp.StateRunning {
			t.Errorf("replica %s (%s) was powered on despite the refusal", v.ID, v.Name)
		}
	}

	// Replication must NOT be paused by a refused failover.
	if _, err := eng.RunNow(ctx, pol.ID); err != nil && strings.Contains(err.Error(), "failed-over") {
		t.Error("a refused failover paused replication")
	}
}

// TestReplication_RPOAndPersistence verifies the RPO target is echoed and that the
// durable summary persisted after a refused cycle carries the ERROR, no replica id and
// no sync timestamp. The previous version of this test asserted the opposite (a
// persisted replica id after one cycle) and pinned the fabricated success.
func TestReplication_RPOAndPersistence(t *testing.T) {
	kvm := newSnapProvider("kvm-1", sim.WithKind(vp.KindKVM))
	esxi := sim.New("esxi-1", sim.WithKind(vp.KindVMware))
	p := &capturePersister{}
	eng := replication.New(newReg(kvm, esxi), migrate.PassthroughConverter{}, p)
	eng.Start()
	pol := replication.Policy{
		ID: "pol-x", Name: "rpo", SourceProviderID: "kvm-1", SourceVMID: "vm-1",
		TargetProviderID: "esxi-1", IntervalSeconds: 60, Enabled: true,
	}
	eng.Upsert(pol)

	if _, err := eng.RunNow(context.Background(), pol.ID); err == nil {
		t.Fatal("RunNow reported success without transferring data")
	}
	st, _ := eng.State(pol.ID)
	if st.RPOTargetSeconds != 60 {
		t.Errorf("RPOTargetSeconds=%d, want 60", st.RPOTargetSeconds)
	}
	if st.MeasuredRPOSeconds != 0 {
		t.Errorf("MeasuredRPOSeconds=%d, want 0 — no cycle ever synced", st.MeasuredRPOSeconds)
	}
	if p.lastStatus != string(replication.StatusError) {
		t.Errorf("persisted status=%q, want %q", p.lastStatus, replication.StatusError)
	}
	if p.lastErr == "" {
		t.Error("persisted summary carries no error for a refused cycle")
	}
	if p.lastReplica != "" {
		t.Errorf("persisted replica id %q for a cycle that transferred nothing", p.lastReplica)
	}
	if p.lastSyncAt != 0 {
		t.Errorf("persisted lastSyncAt=%d, want 0 (an RPO stamp implies a usable replica)", p.lastSyncAt)
	}
}

// TestReplication_FailoverAfterUpgradeExplainsItself covers the silent DR regression an
// UPGRADE produces, which is the worst way to discover a DR gap: the durable row names a
// replica and says the policy synced minutes ago, so the list looks healthy, and the
// operator finds out during the outage.
//
// api.LoadReplicationPolicies restores the policy and the replica REFERENCE
// (AdoptPersistedReplica) but no byte accounting, so Failover refuses. This test pins
// that the refusal is not a bare "0 bytes": it must name the replica, name the upgrade or
// restart as the cause, and say what to run — and the very same sentence must be
// published in State so the UI can show it before the click.
func TestReplication_FailoverAfterUpgradeExplainsItself(t *testing.T) {
	kvm := sim.New("kvm-1", sim.WithKind(vp.KindKVM))
	esxi := sim.New("esxi-1", sim.WithKind(vp.KindVMware))
	eng := replication.New(newReg(kvm, esxi), migrate.PassthroughConverter{}, nil)
	eng.Start()
	pol := replication.Policy{
		ID: "pol-upgraded", Name: "restored after upgrade",
		SourceProviderID: "kvm-1", SourceVMID: "vm-1", TargetProviderID: "esxi-1",
	}
	eng.Upsert(pol)
	// Exactly what the boot path does for a row whose replica_vm_id is set.
	eng.AdoptPersistedReplica(pol.ID, "vm-1-replica")

	st, ok := eng.State(pol.ID)
	if !ok {
		t.Fatal("state missing")
	}
	if st.ReplicaVMID != "vm-1-replica" {
		t.Errorf("replica reference not restored: %q — the refusal cannot name the VM", st.ReplicaVMID)
	}
	if st.ReplicaDataBytes != 0 {
		t.Errorf("ReplicaDataBytes=%d: a byte count was restored across the restart, which is exactly the "+
			"fabricated measurement this refusal exists to prevent", st.ReplicaDataBytes)
	}
	for _, want := range []string{"vm-1-replica", "restarted or upgraded", "Run now"} {
		if !strings.Contains(st.FailoverBlockedReason, want) {
			t.Errorf("FailoverBlockedReason does not mention %q: %q", want, st.FailoverBlockedReason)
		}
	}
	// The same sentence must reach the operator BEFORE the click, via the warning banner.
	if len(st.Warnings) != 1 || st.Warnings[0] != st.FailoverBlockedReason {
		t.Errorf("warnings=%v, want exactly the failover refusal — a greyed button with no reason is the bug", st.Warnings)
	}

	// And the engine must refuse with that same text, not a different one.
	_, err := eng.Failover(context.Background(), pol.ID)
	if err == nil {
		t.Fatal("failover succeeded on a replica restored from the database with no proof of its contents")
	}
	if !strings.Contains(err.Error(), st.FailoverBlockedReason) {
		t.Errorf("engine refusal %q differs from the published reason %q; the operator gets two explanations",
			err.Error(), st.FailoverBlockedReason)
	}

	// A policy that has simply never run must NOT carry the banner: a permanent warning
	// on every policy is how operators learn to ignore warnings.
	st2 := eng.Upsert(replication.Policy{
		ID: "pol-fresh", SourceProviderID: "kvm-1", SourceVMID: "vm-1", TargetProviderID: "esxi-1",
	})
	if len(st2.Warnings) != 0 {
		t.Errorf("unexpected warnings on a policy that has never run: %v", st2.Warnings)
	}
	if st2.FailoverBlockedReason == "" {
		t.Error("a policy with no replica must still publish why failover is unavailable")
	}
}

// TestReplication_AdoptPersistedReplicaIsBounded covers what the restore path is allowed
// to do. The third rule it enforces — a policy that has already PROVEN a replica in this
// process ignores the durable row, so RunReplicationPolicy's re-registration path cannot
// push a stale id over a measured one — cannot be exercised yet: no cycle can succeed
// while transferredBytes returns 0 (plan wave V4). Add that case with V4; the guard is
// `j.policy.ReplicaDataBytes <= 0` in AdoptPersistedReplica.
func TestReplication_AdoptPersistedReplicaIsBounded(t *testing.T) {
	eng, _, _, pol := newEngine(t)
	// No proven cycle yet: the durable reference is taken.
	eng.AdoptPersistedReplica(pol.ID, "stale-replica")
	st, _ := eng.State(pol.ID)
	if st.ReplicaVMID != "stale-replica" {
		t.Fatalf("ReplicaVMID=%q, want the restored reference", st.ReplicaVMID)
	}
	// An empty id is never adopted: it would erase a known replica for nothing.
	eng.AdoptPersistedReplica(pol.ID, "")
	if st2, _ := eng.State(pol.ID); st2.ReplicaVMID != "stale-replica" {
		t.Errorf("an empty persisted id cleared the replica reference: %q", st2.ReplicaVMID)
	}
	// Restoring a reference must not restore, or invent, a byte count.
	if st3, _ := eng.State(pol.ID); st3.ReplicaDataBytes != 0 {
		t.Errorf("ReplicaDataBytes=%d after adopting a reference; the restore path must carry no measurement",
			st3.ReplicaDataBytes)
	}
	// An unknown policy is a no-op, not a panic.
	eng.AdoptPersistedReplica("nope", "whatever")
}

// TestReplication_UnknownPolicy guards the lookups.
func TestReplication_UnknownPolicy(t *testing.T) {
	eng := replication.New(newReg(), migrate.PassthroughConverter{}, nil)
	if _, err := eng.RunNow(context.Background(), "nope"); err == nil {
		t.Error("RunNow on unknown policy should error")
	}
	if _, ok := eng.State("nope"); ok {
		t.Error("State on unknown policy should be !ok")
	}
	if _, err := eng.Failover(context.Background(), "nope"); err == nil {
		t.Error("Failover on unknown policy should error")
	}
}

// capturePersister records the last persisted summary. Cycles are driven
// synchronously by the tests, so no locking is needed.
type capturePersister struct {
	lastStatus  string
	lastErr     string
	lastReplica string
	lastSyncAt  int64
}

func (c *capturePersister) UpdateReplicationPolicyState(_ context.Context, _, status, lastErr, replicaVMID string, lastSyncAt int64) error {
	c.lastStatus = status
	c.lastErr = lastErr
	c.lastReplica = replicaVMID
	c.lastSyncAt = lastSyncAt
	return nil
}
