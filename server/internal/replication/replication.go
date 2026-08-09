// Package replication implements UniHV CROSS-HYPERVISOR VM REPLICATION for disaster
// recovery (DR/Replication Engineer): it periodically replicates a VM from one
// hypervisor to a DIFFERENT one (e.g. KVM -> ESXi), tracks the achieved RPO, and
// offers a one-click failover that powers on the replica on the target.
//
// # READ THIS BEFORE TRUSTING A POLICY THAT LOOKS HEALTHY
//
// A cycle CANNOT move guest data today, so NO cycle succeeds. This package is a thin
// DR layer on top of the V2V engine (server/internal/migrate), and that engine has no
// disk-import seam for any provider, so it REFUSES every migration outright
// (migrate.ErrNoImportSeam) rather than creating a VM whose disks would be empty.
// Until that seam exists, every cycle ends in StatusError, LastSyncAt is NOT advanced,
// no replica id is adopted, and Failover refuses. That is deliberate. A fresh RPO on an
// empty replica is a lie the operator only discovers during the disaster it was bought
// to survive, so this engine reports the refusal every cycle instead of a green
// dashboard.
//
// What one cycle actually does:
//
//  0. asks migrate.Engine.Preflight — read-only — whether the V2V pass could run at all,
//     and returns immediately if it could not. This ordering is load-bearing: the
//     snapshot in step 1 is a WRITE to the customer's live VM, and taking it 288 times a
//     day for a cycle that is structurally incapable of succeeding is pure churn,
//  1. takes a consistency snapshot on the SOURCE — but only when the source provider
//     can also delete it (vprovider.SnapshotManager) — and removes it again before
//     returning, on every path including failure and panic,
//  2. runs the V2V pass (migrate.Engine.Run), which today refuses at pre-flight and
//     therefore exports nothing, converts nothing and creates nothing on the target,
//  3. requires that pass to account for MORE THAN ZERO transferred bytes before it
//     records a successful cycle, adopts a replica id, or stamps a fresh RPO. Today
//     step 0 already returned, so steps 2 and 3 are unreachable in practice; they stay
//     because they are the guard that must hold once the import seam lands.
//
// # FAILOVER AFTER A RESTART OR AN UPGRADE
//
// Failover also refuses for a policy whose durable row looks perfectly healthy, when the
// server has been restarted or upgraded since that row was written. The replica ID is
// restored (Engine.AdoptPersistedReplica, called by api.LoadReplicationPolicies) but the
// byte accounting the decision is made on is per-process and is deliberately NOT
// restored — see failoverRefusal and replicaUnvouchedRefusal for the full reasoning.
// The refusal names the upgrade as the cause and says what to run, because an operator
// meeting it for the first time is, by definition, already in an outage.
//
// The engine is concurrency-safe; the scheduler runs one goroutine per enabled
// policy. Policies are durable (store.ReplicationPolicy); per-cycle history is
// in-memory and survives as long as the engine runs.
package replication

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gtek-it/castor/server/internal/migrate"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// ErrNoDataTransferred is the refusal returned by a cycle whose V2V pass reported a
// completed migration while accounting for zero bytes of guest data reaching the
// replica. The replica is then an empty disk of roughly the right size, which is
// worse than no replica at all because it is indistinguishable from a good one at
// failover time.
var ErrNoDataTransferred = errors.New("replication: no data reached the replica")

// Status is a policy's coarse runtime DR state.
type Status string

const (
	StatusIdle       Status = "idle"        // scheduled, between cycles, healthy
	StatusSyncing    Status = "syncing"     // a cycle is in progress
	StatusError      Status = "error"       // last cycle failed
	StatusDegraded   Status = "degraded"    // succeeding but missing the RPO target
	StatusFailedOver Status = "failed_over" // operator triggered failover; replica is live
)

// Policy is the replication configuration the engine schedules. It mirrors
// store.ReplicationPolicy's behavioural fields (the store row is the durable form).
//
// It used to carry a Retain count. That field is GONE from here, from the API and from
// the store: it was validated, persisted with a default of 5 and displayed by the UI,
// while nothing in this package ever pruned a replica — a retention guarantee the
// product implied and could not keep. Replica pruning is plan wave V4; the knob comes
// back with the code that honours it, not before.
type Policy struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	SourceProviderID string `json:"sourceProviderId"`
	SourceVMID       string `json:"sourceVmId"`
	TargetProviderID string `json:"targetProviderId"`
	TargetHostID     string `json:"targetHostId,omitempty"`
	// IntervalSeconds is the RPO TARGET: the engine runs a cycle every interval and
	// flags the policy degraded when the measured RPO exceeds it.
	IntervalSeconds int  `json:"intervalSeconds"`
	Enabled         bool `json:"enabled"`
}

// Cycle is one replication pass's outcome (ring-buffer history entry).
type Cycle struct {
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	DurationMs int64     `json:"durationMs"`
	// BytesTransferred is the number of guest-data bytes this cycle wrote into the
	// replica, as accounted for by the V2V engine. It is NOT a provisioned capacity:
	// a cycle that cannot account for a single byte is recorded as failed.
	BytesTransferred int64  `json:"bytesTransferred"`
	ReplicaVMID      string `json:"replicaVmId,omitempty"`
	OK               bool   `json:"ok"`
	Error            string `json:"error,omitempty"`
	// Warning carries non-fatal conditions the operator must know about (a skipped
	// consistency snapshot, a snapshot that could not be cleaned up). It is set on
	// successful and failed cycles alike.
	Warning string `json:"warning,omitempty"`
	// FirstCycle is true when the policy had no replica when this pass started.
	FirstCycle bool `json:"firstCycle"`
}

// State is the live, observable DR state of a policy (status + RPO + history).
type State struct {
	Policy           Policy    `json:"policy"`
	Status           Status    `json:"status"`
	LastSyncAt       time.Time `json:"lastSyncAt,omitempty"`
	LastDurationMs   int64     `json:"lastDurationMs"`
	BytesTransferred int64     `json:"bytesTransferred"` // cumulative across cycles
	ReplicaVMID      string    `json:"replicaVmId,omitempty"`
	// ReplicaDataBytes is what the LAST successful cycle of THIS PROCESS actually wrote
	// into the current replica. Failover is decided on this figure and never on
	// ReplicaVMID, which proves only that a VM exists on the target.
	//
	// Zero does NOT mean "a cycle measured zero": it means no cycle of this process has
	// ever proven this replica's contents, which also covers the case where the server
	// was restarted or upgraded since the last cycle. Nothing but recordCycle writes it,
	// and recordCycle only writes a value it measured, so a consumer must read 0 as
	// UNKNOWN. FailoverBlockedReason below says which of those situations applies in
	// words, and is what an operator should be shown instead of this number.
	ReplicaDataBytes int64  `json:"replicaDataBytes"`
	LastError        string `json:"lastError,omitempty"`
	// MeasuredRPOSeconds is the age (now - lastSyncAt) of the replica: the real
	// recovery-point objective being achieved. Zero until the first cycle succeeds.
	MeasuredRPOSeconds int64 `json:"measuredRpoSeconds"`
	// RPOTargetSeconds echoes the policy interval for easy UI comparison.
	RPOTargetSeconds int64 `json:"rpoTargetSeconds"`
	CycleCount       int64 `json:"cycleCount"`
	// FailoverBlockedReason is the sentence explaining why a failover of this policy
	// would be refused right now, and is empty exactly when one would be attempted. It
	// is DERIVED on every read (snapshotState), never stored, and it is the single
	// definition of that decision: Engine.Failover returns this text, the API answers
	// 409 with it and the UI can attach it to the greyed button. A greyed button with
	// no reason is how an operator discovers a DR gap during the outage.
	FailoverBlockedReason string `json:"failoverBlockedReason,omitempty"`
	// Warnings are policy-level truths that are not cycle failures, for the UI's warning
	// banner. See policyWarnings for what qualifies.
	Warnings []string `json:"warnings,omitempty"`
	History  []Cycle  `json:"history"`
}

// ProviderResolver resolves a provider id (satisfied by *vprovider.Registry and by
// migrate's resolver — it is the same contract).
type ProviderResolver interface {
	Get(id string) (vp.HypervisorProvider, bool)
}

// Persister persists the durable per-policy summary after a cycle/failover. The
// store satisfies it; tests pass nil (no persistence) freely.
type Persister interface {
	UpdateReplicationPolicyState(ctx context.Context, id, status, lastErr, replicaVMID string, lastSyncAt int64) error
}

// maxHistory caps the per-policy in-memory cycle ring buffer.
const maxHistory = 50

// job is the live per-policy runtime state guarded by the engine mutex.
type job struct {
	policy State
	cancel context.CancelFunc // stops the policy's scheduler goroutine
	runMu  sync.Mutex         // serializes cycles for ONE policy (manual run vs. tick)
	// noSnapshotReason latches the first snapshot-cleanup failure for this policy.
	// Implementing vprovider.SnapshotManager is a compile-time property: a provider
	// can expose DeleteSnapshot and still refuse at runtime (an agent without the
	// vm.snapshot scope, a backend that is not live). Once cleanup has failed the
	// engine stops taking snapshots for this policy, so the leak is bounded at ONE
	// instead of one per cycle. Recreating the policy (Remove + Upsert) clears it.
	noSnapshotReason string
}

// Engine schedules and runs replication cycles across a provider registry, reusing
// the V2V migrate engine for the export->convert->import work.
type Engine struct {
	reg   ProviderResolver
	mig   *migrate.Engine
	store Persister
	now   func() time.Time

	mu      sync.RWMutex
	jobs    map[string]*job
	running bool
}

// New builds an Engine. conv is the disk converter handed to the internal V2V engine
// (nil -> qemu-img with passthrough fallback, matching migrate.New). store may be nil
// (in-memory only, used by tests).
func New(reg ProviderResolver, conv migrate.Converter, store Persister) *Engine {
	return &Engine{
		reg:   reg,
		mig:   migrate.New(reg, conv),
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
		jobs:  map[string]*job{},
	}
}

// Start marks the engine running. Cycles only fire for policies that are Upserted
// with Enabled=true (Upsert schedules them).
func (e *Engine) Start() {
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
}

// Stop halts all policy schedulers (in-memory state is retained).
func (e *Engine) Stop() {
	e.mu.Lock()
	e.running = false
	for _, j := range e.jobs {
		if j.cancel != nil {
			j.cancel()
			j.cancel = nil
		}
	}
	e.mu.Unlock()
}

// Upsert registers (or updates) a policy in the engine. If the policy is enabled and
// the engine is running, its scheduler goroutine is (re)started. Returns the current
// State snapshot.
func (e *Engine) Upsert(p Policy) State {
	e.mu.Lock()
	j, ok := e.jobs[p.ID]
	if !ok {
		j = &job{policy: State{Status: StatusIdle}}
		e.jobs[p.ID] = j
	}
	// Preserve runtime fields, refresh the policy definition.
	j.policy.Policy = p
	j.policy.RPOTargetSeconds = int64(p.IntervalSeconds)
	if j.policy.Status == "" {
		j.policy.Status = StatusIdle
	}
	// Restart the scheduler with the new interval.
	if j.cancel != nil {
		j.cancel()
		j.cancel = nil
	}
	if e.running && p.Enabled && j.policy.Status != StatusFailedOver {
		e.scheduleLocked(p.ID, j)
	}
	e.mu.Unlock()
	// Return the derived view, not the raw job state: Warnings and
	// FailoverBlockedReason are computed by snapshotState, and a caller that rendered
	// the raw struct would show a policy with no warnings and no failover reason.
	if st := e.snapshotState(p.ID); st != nil {
		return *st
	}
	return State{Policy: p, Status: StatusIdle}
}

// AdoptPersistedReplica re-attaches the durable replica reference
// (replication_policies.replica_vm_id) to a policy the engine has just been handed at
// startup, so a restarted server can NAME the replica it refuses to fail over to, and
// so the next cycle is not recorded as a first cycle.
//
// It restores an EXISTENCE fact and nothing else. Neither the RPO stamp (last_sync_at)
// nor any byte accounting is restored: both are claims about the replica's CONTENTS,
// and this engine accepts such a claim only from a cycle it ran itself. See
// replicaUnvouchedRefusal for why that asymmetry is deliberate rather than an omission.
//
// No-op for an unknown policy, an empty id, or a policy that has already proven a
// replica in this process — a live measurement always outranks a stored row.
func (e *Engine) AdoptPersistedReplica(id, replicaVMID string) {
	if replicaVMID == "" {
		return
	}
	e.mu.Lock()
	if j, ok := e.jobs[id]; ok && j.policy.ReplicaDataBytes <= 0 {
		j.policy.ReplicaVMID = replicaVMID
	}
	e.mu.Unlock()
}

// failoverRefusal reports why failing this policy over would be refused, or "" when it
// may be attempted. It is the ONLY place that decision is made: Engine.Failover returns
// this sentence and snapshotState publishes it as State.FailoverBlockedReason, which is
// what api.FailoverReplicationPolicy answers 409 with. Two copies of the rule is how an
// operator ends up with a greyed button and a different explanation from the API.
//
// The decision is made on ReplicaDataBytes — what the last proven cycle wrote into the
// current replica — and never on ReplicaVMID: a replica id proves a VM exists on the
// target, not that it contains anything.
func failoverRefusal(st *State) string {
	if st.ReplicaDataBytes > 0 {
		return ""
	}
	switch {
	case st.ReplicaVMID != "":
		return replicaUnvouchedRefusal(st)
	case st.CycleCount == 0:
		return "Failover refused: no replication cycle has run for this policy since this server started, " +
			"so no replica exists on the target and there is nothing to power on. Run one cycle first."
	default:
		msg := fmt.Sprintf("Failover refused: %d cycle(s) have run for this policy and none produced a replica "+
			"holding the source VM's data, so there is nothing to power on.", st.CycleCount)
		if st.LastError != "" {
			msg += " Last cycle error: " + st.LastError
		}
		return msg
	}
}

// replicaUnvouchedRefusal is the 3 a.m. sentence: the durable row names a replica VM on
// the target, and this process has no evidence that VM holds anything.
//
// It is reached in exactly one situation — the server was restarted or UPGRADED since
// the last cycle. AdoptPersistedReplica restores the replica id, so the policy looks
// healthy in the list, while ReplicaDataBytes starts at 0 because it is per-process.
//
// The obvious alternative — add a replica_data_bytes column, write it on every proven
// cycle and restore it here — was CONSIDERED AND REJECTED, twice over:
//
//   - A figure written by any earlier build is a fabrication. Those builds summed the
//     replica's PROVISIONED disk capacity and published it as bytes transferred ("so RPO
//     dashboards have a figure"), while the V2V pass they delegate to dropped the
//     converted disk stream into io.Discard. A replica they produced is an empty VM of
//     roughly the right size. Restoring that number would authorise a failover onto it —
//     the single most expensive lie this product can tell, told during the outage the
//     replica was bought for, which is precisely the scenario a greyed button prevents.
//   - Restoring only figures written by THIS build would be sound, but this build cannot
//     write a non-zero one either: transferredBytes returns 0 until a disk-import seam
//     exists (plan wave V4). The column would therefore persist nothing on its own and
//     would exist solely to resurrect the pre-upgrade value.
//
// So the refusal is kept and made explicit instead. When V4 lands and transferredBytes
// reports a real copier count, persisting it becomes both possible and honest, and this
// function is where that change belongs.
func replicaUnvouchedRefusal(st *State) string {
	msg := fmt.Sprintf(
		"Failover refused: this server has no evidence that replica %q on target %q holds the source VM's data. "+
			"UniHV was restarted or upgraded since this policy's last cycle, and the byte accounting a failover is "+
			"decided on is per-process: it is deliberately NOT restored from the database, because a replica written "+
			"by any earlier build of UniHV is an EMPTY VM of roughly the right size (the V2V pass discarded the "+
			"converted disk), and restoring its recorded figure would authorise powering that empty VM on as the "+
			"recovered workload. What to do: run one cycle (\"Run now\") and let it prove the transfer, then fail over. "+
			"Be aware that a cycle will itself refuse today — no hypervisor provider has a disk-import path yet — so "+
			"until that ships, treat this replica as empty and recover from a backup instead.",
		st.ReplicaVMID, st.Policy.TargetProviderID)
	if st.LastError != "" {
		msg += " Last cycle error: " + st.LastError
	}
	return msg
}

// policyWarnings reports policy-level truths that are not cycle failures, for the UI's
// warning banner. It carries exactly one today: the failover refusal a restart or an
// upgrade produces, which is the only one an operator would otherwise meet for the first
// time during an outage. A policy that has simply never run a cycle is NOT warned about
// — its status badge and its empty replica column already say so, and a permanent banner
// on every policy trains operators to ignore the banner.
//
// It used to carry "retain=N is NOT applied". That knob has been deleted from the API
// (api/replication.go) and the store (store/replication.go) instead of being warned
// about: a setting the product cannot honour should not be collectable in the first
// place.
func policyWarnings(st *State) []string {
	if st.ReplicaVMID != "" && st.ReplicaDataBytes <= 0 {
		return []string{st.FailoverBlockedReason}
	}
	return nil
}

// Remove stops and forgets a policy (durable deletion is the caller's job).
func (e *Engine) Remove(id string) {
	e.mu.Lock()
	if j, ok := e.jobs[id]; ok {
		if j.cancel != nil {
			j.cancel()
		}
		delete(e.jobs, id)
	}
	e.mu.Unlock()
}

// scheduleLocked launches the per-policy ticker goroutine. Caller holds e.mu.
func (e *Engine) scheduleLocked(id string, j *job) {
	interval := time.Duration(j.policy.Policy.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				cctx, ccancel := context.WithTimeout(ctx, 30*time.Minute)
				_, _ = e.runCycle(cctx, id)
				ccancel()
			}
		}
	}()
}

// RunNow triggers an immediate replication cycle for a policy, bypassing the timer
// (the "Run now" action). Blocks until the cycle completes.
func (e *Engine) RunNow(ctx context.Context, id string) (*Cycle, error) {
	return e.runCycle(ctx, id)
}

// runCycle performs ONE replication pass: snapshot -> V2V (export/convert/import) ->
// verification -> record DR state. Concurrency-safe across timer ticks AND manual
// runs of the SAME policy (per-policy runMu serializes them).
//
// It records a SUCCESS only when the V2V pass accounts for transferred bytes. Any
// other outcome is an error with a message the operator can act on.
func (e *Engine) runCycle(ctx context.Context, id string) (*Cycle, error) {
	e.mu.RLock()
	j, ok := e.jobs[id]
	e.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("replication: unknown policy %q", id)
	}
	// Do not replicate a failed-over policy (the replica is now the live VM).
	e.mu.RLock()
	failedOver := j.policy.Status == StatusFailedOver
	pol := j.policy.Policy
	priorReplica := j.policy.ReplicaVMID
	noSnapshot := j.noSnapshotReason
	e.mu.RUnlock()
	if failedOver {
		return nil, fmt.Errorf("replication: policy %q is failed-over; replication is paused", id)
	}

	j.runMu.Lock()
	defer j.runMu.Unlock()

	start := e.now()
	e.setStatus(id, StatusSyncing, "")

	// Outcome accumulators, folded into the recorded cycle by the deferred recorder
	// below. The recorder is registered FIRST so Go's LIFO defer order runs it AFTER
	// the snapshot cleanup: a cleanup failure therefore reaches the cycle the operator
	// reads instead of happening after the record was already written.
	var (
		cyc      = Cycle{StartedAt: start, FirstCycle: priorReplica == ""}
		status   = StatusError
		lastErr  string
		adopted  string    // replica id folded into State — set only by a proven cycle
		syncAt   time.Time // fresh RPO stamp — set only by a proven cycle
		warnings []string
	)
	defer func() {
		fin := e.now()
		cyc.FinishedAt = fin
		cyc.DurationMs = fin.Sub(start).Milliseconds()
		cyc.Warning = strings.Join(warnings, "; ")
		e.recordCycle(id, cyc, status, lastErr, adopted, syncAt)
	}()

	// --- step 0: refuse BEFORE touching the production VM ---
	//
	// Steps 2-4 delegate to migrate.Engine.Run, which today ALWAYS refuses: no provider
	// has a disk-import seam, so a replica would be an empty VM (migrate.ErrNoImportSeam).
	// Discovering that after step 1 means every interval — 288 times a day at a 5-minute
	// RPO — creates and deletes a snapshot on the customer's LIVE VM for a cycle that
	// cannot succeed. The snapshot does not leak (the cleanup below is solid), but the
	// I/O and, on some stacks, the consolidation churn are real, and they buy nothing.
	//
	// Preflight is the read-only half of the same engine and returns the same reasons, so
	// asking it here costs one capability lookup and moves the refusal ahead of any write
	// to the source.
	// The cycle still RUNS and is still RECORDED with its real reason — only the write
	// to the production VM is skipped. Short-circuiting the whole cycle here would also
	// remove the recorded failure the operator reads.
	cycleCanSucceed := true
	if pf, pfErr := e.mig.Preflight(ctx, migrate.Request{
		SourceProviderID: pol.SourceProviderID,
		SourceVMID:       pol.SourceVMID,
		TargetProviderID: pol.TargetProviderID,
		TargetHostID:     pol.TargetHostID,
	}); pfErr != nil || !pf.OK {
		cycleCanSucceed = false
		why := "the V2V pre-flight refuses this pair"
		if pfErr != nil {
			why = pfErr.Error()
		} else if len(pf.Issues) > 0 {
			why = strings.Join(pf.Issues, "; ")
		}
		warnings = append(warnings,
			"no consistency snapshot was taken because this cycle cannot succeed ("+why+
				"): taking one would write to the production VM every interval for nothing")
	}

	// --- step 1: consistency snapshot on the source, ALWAYS removed again ---
	// A failed snapshot is non-fatal (a crash-consistent export still protects the
	// data), but it is recorded so the operator knows consistency was not guaranteed.
	//
	// The snapshot is taken ONLY when the source can also DELETE it (the extended
	// vprovider.SnapshotManager seam). A cycle runs every IntervalSeconds — 288 times
	// a day at a 5-minute RPO — so a snapshot nobody can remove is not a consistency
	// point, it is unbounded growth on the PRODUCTION VM's datastore. Refusing to take
	// it costs application consistency for one cycle; taking it fills the datastore
	// until the customer's live workload stops. For the same reason a policy whose
	// cleanup has already failed once (job.noSnapshotReason) takes no further ones.
	if src, found := e.reg.Get(pol.SourceProviderID); cycleCanSucceed && found && src.Capabilities().Has(vp.CapSnapshot) {
		_, canDelete := src.(vp.SnapshotManager)
		switch {
		case noSnapshot != "":
			warnings = append(warnings,
				"consistency snapshots are disabled for this policy after a cleanup failure ("+noSnapshot+
					"): this cycle is crash-consistent only, and no further snapshot will be created until the policy is recreated")
		case !canDelete:
			warnings = append(warnings, fmt.Sprintf(
				"source provider %q can create snapshots but not delete them (no vprovider.SnapshotManager): no consistency snapshot was taken, this cycle is crash-consistent only",
				pol.SourceProviderID))
		default:
			// UnixNano, not Unix: a manual "Run now" racing a tick would otherwise
			// generate the same name twice and the cleanup below, which resolves the
			// snapshot BY NAME, would delete the wrong one.
			snapName := fmt.Sprintf("unihv-repl-%d", start.UnixNano())
			if _, err := src.Snapshot(ctx, pol.SourceVMID, vp.SnapshotOptions{
				Name: snapName, Description: "UniHV replication consistency point", Quiesce: true,
			}); err != nil {
				warnings = append(warnings, "snapshot warning: "+err.Error())
			} else {
				// This defer is what stops a production datastore filling up: every
				// cycle used to leave its `unihv-repl-<ts>` behind for ever, and the
				// engine never called DeleteSnapshot once.
				defer func() {
					if derr := e.dropSnapshot(ctx, src, pol.SourceVMID, snapName); derr != nil {
						warnings = append(warnings,
							"consistency snapshot "+snapName+" is STILL on the source VM, delete it by hand: "+derr.Error())
						// Latch the failure so the next cycle does not add another
						// snapshot nobody can remove: one leak is an incident, one per
						// cycle is a full datastore.
						e.disableSnapshots(id, derr.Error())
					}
				}()
			}
		}
	}

	// --- steps 2-4: reuse the V2V engine ---
	// Unreachable while step 0 refuses; kept because it is the path that runs the day a
	// disk-import seam lands, and its transferred-bytes guard below is what stops an
	// empty replica from ever being adopted.
	targetName := fmt.Sprintf("%s-replica", pol.SourceVMID)
	prog, err := e.mig.Run(ctx, migrate.Request{
		SourceProviderID: pol.SourceProviderID,
		SourceVMID:       pol.SourceVMID,
		TargetProviderID: pol.TargetProviderID,
		TargetHostID:     pol.TargetHostID,
		TargetName:       targetName,
		PowerOnAfter:     false, // a DR replica stays OFF until failover
	})

	if err != nil || prog == nil || prog.Phase != migrate.PhaseDone {
		msg := "replication cycle failed"
		if err != nil {
			msg = err.Error()
		} else if prog != nil && prog.Error != "" {
			msg = prog.Error
		}
		cyc.OK, cyc.Error = false, msg
		status, lastErr = StatusError, msg
		return &cyc, fmt.Errorf("replication: %s", msg)
	}

	// --- step 5: the replica must PROVE it holds data before anything is certified ---
	// A completed V2V pass is not a completed replication cycle. Recording OK here —
	// which is what this engine used to do — publishes a fresh RPO for a VM that may
	// contain nothing, and Failover then powers that VM on during an outage.
	cyc.BytesTransferred = transferredBytes(prog)
	cyc.ReplicaVMID = prog.TargetVMID // recorded for cleanup; adopted only below
	if cyc.BytesTransferred <= 0 {
		msg := fmt.Sprintf("the V2V pass reported phase %q but accounted for 0 transferred bytes, so the replica does not contain the source VM's data", prog.Phase)
		if prog.TargetVMID != "" {
			msg += fmt.Sprintf("; an EMPTY VM %q was left on target %q and must be deleted by hand", prog.TargetVMID, pol.TargetProviderID)
		}
		cyc.OK, cyc.Error = false, msg
		status, lastErr = StatusError, msg
		return &cyc, fmt.Errorf("%w: %s", ErrNoDataTransferred, msg)
	}

	// --- proven cycle: adopt the replica and stamp the RPO ---
	okAt := e.now()
	cyc.OK = true
	adopted = prog.TargetVMID
	syncAt = okAt
	status = StatusIdle
	// Degraded if the pass itself already took longer than the RPO target.
	if elapsed := okAt.Sub(start); pol.IntervalSeconds > 0 && int64(elapsed.Seconds()) > int64(pol.IntervalSeconds) {
		status = StatusDegraded
	}
	return &cyc, nil
}

// transferredBytes reports how many bytes of GUEST DATA the V2V engine wrote into the
// replica during this pass.
//
// It returns 0 for every cycle, and that is the truth rather than a placeholder: the
// V2V engine has no disk-import seam for any provider, so the converted stream never
// reaches the target, and migrate.Progress carries no byte counter to read even if it
// did. The previous implementation summed the replica's PROVISIONED disk capacity
// instead ("so RPO dashboards have a figure"), which reported 500 GB transferred for a
// VM that had received nothing.
//
// The parameter is deliberately unread: nothing in a migrate.Progress today describes
// bytes that reached the target. When the import seam lands and migrate reports its
// copier's count, this function returns it and the refusal in runCycle stops firing on
// its own — no other change in this package. Note that a count of CONVERTED bytes
// would not do: only bytes written into the replica may be reported here.
func transferredBytes(_ *migrate.Progress) int64 {
	return 0
}

// disableSnapshots latches the reason a policy stops taking consistency snapshots
// after a cleanup failure. Subsequent cycles run crash-consistent and say so.
func (e *Engine) disableSnapshots(id, reason string) {
	e.mu.Lock()
	if j, ok := e.jobs[id]; ok && j.noSnapshotReason == "" {
		j.noSnapshotReason = reason
	}
	e.mu.Unlock()
}

// dropSnapshot removes the cycle's consistency snapshot from the SOURCE VM.
//
// vprovider.Task.EntityID returned by Snapshot() carries the VM id, not the snapshot
// id, so the snapshot is resolved by the unique name this cycle generated — the same
// resolve-by-name the backup engine uses (backup/backup.go:388-394).
func (e *Engine) dropSnapshot(ctx context.Context, src vp.HypervisorProvider, vmID, snapName string) error {
	sm, ok := src.(vp.SnapshotManager)
	if !ok {
		// Unreachable: runCycle only takes a snapshot when this assertion holds.
		return fmt.Errorf("provider %q cannot delete snapshots", src.ID())
	}
	// Cleanup must outlive a cancelled or timed-out cycle context: the whole point is
	// that the snapshot never outlives the cycle that created it.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()

	snaps, err := src.ListSnapshots(cctx, vmID)
	if err != nil {
		return fmt.Errorf("list snapshots of %s: %w", vmID, err)
	}
	found := false
	for _, s := range snaps {
		if s.Name != snapName {
			continue
		}
		found = true
		if _, derr := sm.DeleteSnapshot(cctx, vmID, s.ID); derr != nil {
			return fmt.Errorf("delete snapshot %s (%s) on %s: %w", s.ID, snapName, vmID, derr)
		}
	}
	if !found {
		return fmt.Errorf("snapshot %q was created on %s but is not listed, so it could not be deleted", snapName, vmID)
	}
	return nil
}

// Failover powers on the replica on the target and marks the policy failed-over,
// pausing further replication (the replica becomes the live VM).
//
// It REFUSES whenever no cycle of this process has proven the replica holds the source's
// data: powering on an empty VM during an outage destroys the operator's last chance to
// notice that DR never worked, and it does it while presenting the failover as
// successful. The refusal text comes from failoverRefusal via State.FailoverBlockedReason
// so this error and the API's 409 are the same sentence, word for word.
func (e *Engine) Failover(ctx context.Context, id string) (*State, error) {
	st := e.snapshotState(id)
	if st == nil {
		return nil, fmt.Errorf("replication: unknown policy %q", id)
	}
	if why := st.FailoverBlockedReason; why != "" {
		return nil, fmt.Errorf("replication: %s", why)
	}
	pol := st.Policy
	replica := st.ReplicaVMID
	tgt, found := e.reg.Get(pol.TargetProviderID)
	if !found {
		return nil, fmt.Errorf("replication: target provider %q not found", pol.TargetProviderID)
	}
	if tgt.Capabilities().Has(vp.CapPowerStart) {
		if _, err := tgt.PowerOp(ctx, replica, vp.PowerStart); err != nil {
			e.setStatus(id, StatusError, "failover power-on failed: "+err.Error())
			return e.snapshotState(id), fmt.Errorf("replication: failover power-on failed: %w", err)
		}
	}
	// Stop the scheduler for this policy: it is now failed-over.
	e.mu.Lock()
	if jj, ok := e.jobs[id]; ok {
		if jj.cancel != nil {
			jj.cancel()
			jj.cancel = nil
		}
		jj.policy.Status = StatusFailedOver
		jj.policy.LastError = ""
	}
	e.mu.Unlock()
	e.persist(ctx, id, StatusFailedOver, "", replica, 0)
	return e.snapshotState(id), nil
}

// State returns a snapshot of a policy's live DR state.
func (e *Engine) State(id string) (*State, bool) {
	e.mu.RLock()
	_, ok := e.jobs[id]
	e.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return e.snapshotState(id), true
}

// List returns snapshots of every known policy's state.
func (e *Engine) List() []State {
	e.mu.RLock()
	ids := make([]string, 0, len(e.jobs))
	for id := range e.jobs {
		ids = append(ids, id)
	}
	e.mu.RUnlock()
	out := make([]State, 0, len(ids))
	for _, id := range ids {
		if st := e.snapshotState(id); st != nil {
			out = append(out, *st)
		}
	}
	return out
}

// --- internal state mutation ---

func (e *Engine) setStatus(id string, s Status, lastErr string) {
	e.mu.Lock()
	if j, ok := e.jobs[id]; ok {
		j.policy.Status = s
		if lastErr != "" {
			j.policy.LastError = lastErr
		}
	}
	e.mu.Unlock()
}

// recordCycle appends a cycle to the ring buffer and folds it into the live State,
// then persists the durable summary. Only a cycle with c.OK advances the replica id,
// the RPO stamp and the byte counters.
func (e *Engine) recordCycle(id string, c Cycle, status Status, lastErr, replicaVMID string, syncAt time.Time) {
	e.mu.Lock()
	j, ok := e.jobs[id]
	if !ok {
		e.mu.Unlock()
		return
	}
	j.policy.Status = status
	j.policy.LastError = lastErr
	j.policy.LastDurationMs = c.DurationMs
	j.policy.CycleCount++
	if c.OK {
		j.policy.BytesTransferred += c.BytesTransferred
		j.policy.ReplicaDataBytes = c.BytesTransferred
		if replicaVMID != "" {
			j.policy.ReplicaVMID = replicaVMID
		}
		if !syncAt.IsZero() {
			j.policy.LastSyncAt = syncAt
			j.policy.MeasuredRPOSeconds = 0
		}
	}
	j.policy.History = append(j.policy.History, c)
	if len(j.policy.History) > maxHistory {
		j.policy.History = j.policy.History[len(j.policy.History)-maxHistory:]
	}
	pid := j.policy.Policy.ID
	e.mu.Unlock()

	var syncUnix int64
	if !syncAt.IsZero() {
		syncUnix = syncAt.Unix()
	}
	e.persist(context.Background(), pid, status, lastErr, replicaVMID, syncUnix)
}

// snapshotState returns a deep-ish copy of a policy's State with the derived fields —
// measured RPO, failover refusal, warnings — recomputed against now.
//
// They are recomputed rather than cached in the job on purpose: each is an answer about
// the policy AS IT STANDS, and a stale copy of FailoverBlockedReason would keep saying a
// failover is possible after the state that allowed it changed.
func (e *Engine) snapshotState(id string) *State {
	e.mu.RLock()
	defer e.mu.RUnlock()
	j, ok := e.jobs[id]
	if !ok {
		return nil
	}
	st := j.policy
	if !st.LastSyncAt.IsZero() && st.Status != StatusFailedOver {
		st.MeasuredRPOSeconds = int64(e.now().Sub(st.LastSyncAt).Seconds())
	}
	hist := make([]Cycle, len(st.History))
	copy(hist, st.History)
	st.History = hist
	st.FailoverBlockedReason = failoverRefusal(&st)
	st.Warnings = policyWarnings(&st)
	return &st
}

// persist writes the durable summary (best-effort; nil store = no-op).
func (e *Engine) persist(ctx context.Context, id string, status Status, lastErr, replicaVMID string, syncAt int64) {
	if e.store == nil || id == "" {
		return
	}
	_ = e.store.UpdateReplicationPolicyState(ctx, id, string(status), lastErr, replicaVMID, syncAt)
}
