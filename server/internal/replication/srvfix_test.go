package replication_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/replication"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// TestRestoreKeepsReplicaAcrossRestart: a policy re-registered from its durable
// summary (what happens at boot) still knows its replica and last sync, and the
// next cycle REPLACES that replica instead of leaking it.
func TestRestoreKeepsReplicaAcrossRestart(t *testing.T) {
	eng, r, pol := newEngine(t)
	ctx := context.Background()

	// First life: one cycle creates the replica.
	eng.Upsert(pol)
	c1, err := eng.RunNow(ctx, pol.ID)
	if err != nil {
		t.Fatalf("first cycle: %v", err)
	}
	st1, _ := eng.State(pol.ID)

	// "Restart": the engine forgets everything; only the durable summary remains.
	eng.Remove(pol.ID)
	if _, ok := eng.State(pol.ID); ok {
		t.Fatal("policy still known after Remove")
	}
	eng.Restore(pol, replication.Durable{
		Status: replication.StatusIdle, ReplicaVMID: c1.ReplicaVMID, LastSyncAt: st1.LastSyncAt,
	})
	st, ok := eng.State(pol.ID)
	if !ok {
		t.Fatal("policy unknown after Restore")
	}
	if st.ReplicaVMID != c1.ReplicaVMID || !st.LastSyncAt.Equal(st1.LastSyncAt) || st.Status != replication.StatusIdle {
		t.Fatalf("restored state = replica %q lastSync %v status %s", st.ReplicaVMID, st.LastSyncAt, st.Status)
	}

	// The next cycle supersedes the restored replica (no leak on the target).
	c2, err := eng.RunNow(ctx, pol.ID)
	if err != nil {
		t.Fatalf("second cycle: %v", err)
	}
	if c2.FirstCycle {
		t.Error("the cycle after a restart was treated as a first cycle")
	}
	tgt, _ := r.Get(pol.TargetProviderID)
	if _, err := tgt.GetVM(ctx, c1.ReplicaVMID); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("previous replica %s still on the target after restart+cycle (err=%v)", c1.ReplicaVMID, err)
	}

	// Restore never clobbers live state.
	eng.Restore(pol, replication.Durable{ReplicaVMID: "stale"})
	if st, _ := eng.State(pol.ID); st.ReplicaVMID != c2.ReplicaVMID {
		t.Errorf("Restore overwrote live state: replica = %q", st.ReplicaVMID)
	}
}

// TestRestoreFailedOverStaysPaused: a failed-over policy restored at boot keeps
// its replica visible and is not replicated again.
func TestRestoreFailedOverStaysPaused(t *testing.T) {
	eng, _, pol := newEngine(t)
	eng.Remove(pol.ID) // simulate the restart: the engine knows nothing
	defer eng.Stop()
	eng.Restore(pol, replication.Durable{Status: replication.StatusFailedOver, ReplicaVMID: "replica-1",
		LastSyncAt: time.Unix(1_700_000_000, 0).UTC()})
	st, _ := eng.State(pol.ID)
	if st.Status != replication.StatusFailedOver || st.ReplicaVMID != "replica-1" {
		t.Fatalf("state = %+v", st)
	}
	if _, err := eng.RunNow(context.Background(), pol.ID); err == nil || !strings.Contains(err.Error(), "failed-over") {
		t.Fatalf("RunNow on a restored failed-over policy: err = %v", err)
	}
}

// TestStateJSONOmitsZeroLastSync: no "0001-01-01" timestamp, history is [].
func TestStateJSONOmitsZeroLastSync(t *testing.T) {
	eng, _, pol := newEngine(t)
	eng.Upsert(pol)
	st, _ := eng.State(pol.ID)
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), "lastSyncAt") || strings.Contains(string(b), "0001-01-01") {
		t.Errorf("zero lastSyncAt serialized: %s", b)
	}
	if !strings.Contains(string(b), `"history":[]`) {
		t.Errorf("history must be [] : %s", b)
	}
}
