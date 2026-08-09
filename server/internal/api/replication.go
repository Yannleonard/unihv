package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/replication"
	"github.com/gtek-it/castor/server/internal/store"
)

// replPolicyInput is the create-policy request body.
type replPolicyInput struct {
	Name             string `json:"name"`
	SourceProviderID string `json:"sourceProviderId"`
	SourceVMID       string `json:"sourceVmId"`
	TargetProviderID string `json:"targetProviderId"`
	TargetHostID     string `json:"targetHostId"`
	IntervalSeconds  int    `json:"intervalSeconds"`
	// Retain is REMOVED from the contract: it is never stored, never reaches
	// replication.Policy, and never appears in a response. Nothing in
	// server/internal/replication prunes a replica, so collecting a retention count
	// implied a guarantee the product cannot keep (plan wave V1, item 3).
	//
	// The JSON key is still DECLARED, as a pointer, for one reason: decodeJSON calls
	// DisallowUnknownFields (server.go:149), and the shipped UI still sends
	// "retain": 0 (ui/src/views/Replication.tsx:528) because ReplicationPolicyInput in
	// ui/src/lib/types.ts declares the property as required. Deleting the field here
	// would turn every "Create policy" click from that build into a 422 about an unknown
	// field — a worse regression than the one being fixed. The pointer distinguishes
	// absent from 0, and validate() REFUSES any non-zero value by name instead of
	// swallowing it, so no caller can believe a retention was accepted.
	//
	// Delete this field (and the check in validate) once ui/src/lib/types.ts stops
	// declaring `retain`.
	Retain  *int `json:"retain,omitempty"`
	Enabled bool `json:"enabled"`
}

func (in replPolicyInput) validate() error {
	if strings.TrimSpace(in.Name) == "" {
		return authz.Errorf(authz.ErrValidation, "name is required")
	}
	if strings.TrimSpace(in.SourceProviderID) == "" || strings.TrimSpace(in.SourceVMID) == "" {
		return authz.Errorf(authz.ErrValidation, "sourceProviderId and sourceVmId are required")
	}
	if strings.TrimSpace(in.TargetProviderID) == "" {
		return authz.Errorf(authz.ErrValidation, "targetProviderId is required")
	}
	if in.SourceProviderID == in.TargetProviderID {
		return authz.Errorf(authz.ErrValidation, "source and target providers must differ (cross-hypervisor DR)")
	}
	if in.IntervalSeconds < 0 {
		return authz.Errorf(authz.ErrValidation, "intervalSeconds must be non-negative")
	}
	if in.Retain != nil && *in.Retain != 0 {
		return authz.Errorf(authz.ErrValidation,
			"retain is no longer accepted: nothing in UniHV prunes a replica, so a retention count would be a "+
				"guarantee no code enforces. Omit the field (or send 0) and prune replicas on the target hypervisor "+
				"by hand until replica pruning ships.")
	}
	return nil
}

// replPolicyView merges the durable policy row with the engine's live DR state.
type replPolicyView struct {
	store.ReplicationPolicy
	State *replication.State `json:"state,omitempty"`
}

func (s *Server) toReplView(p *store.ReplicationPolicy) replPolicyView {
	v := replPolicyView{ReplicationPolicy: *p}
	if st, ok := s.replEng.State(p.ID); ok {
		v.State = st
	}
	return v
}

// toEnginePolicy maps a store row to the engine's Policy.
func toEnginePolicy(p *store.ReplicationPolicy) replication.Policy {
	return replication.Policy{
		ID: p.ID, Name: p.Name,
		SourceProviderID: p.SourceProviderID, SourceVMID: p.SourceVMID,
		TargetProviderID: p.TargetProviderID, TargetHostID: p.TargetHostID,
		IntervalSeconds: p.IntervalSeconds, Enabled: p.Enabled,
	}
}

// ListReplicationPolicies returns all policies + their live DR state.
func (s *Server) ListReplicationPolicies(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListReplicationPolicies(r.Context())
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	out := make([]replPolicyView, 0, len(rows))
	for _, p := range rows {
		out = append(out, s.toReplView(p))
	}
	ok(w, out)
}

// GetReplicationPolicy returns one policy with status + cycle history.
func (s *Server) GetReplicationPolicy(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.GetReplicationPolicy(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ok(w, s.toReplView(p))
}

// CreateReplicationPolicy persists a policy and (if enabled) schedules it in the
// engine immediately.
func (s *Server) CreateReplicationPolicy(w http.ResponseWriter, r *http.Request) {
	var in replPolicyInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := in.validate(); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	rec := &store.ReplicationPolicy{
		ID: store.NewUUID(), Name: in.Name,
		SourceProviderID: in.SourceProviderID, SourceVMID: in.SourceVMID,
		TargetProviderID: in.TargetProviderID, TargetHostID: in.TargetHostID,
		IntervalSeconds: in.IntervalSeconds, Enabled: in.Enabled,
		Status: string(replication.StatusIdle),
	}
	if err := s.store.CreateReplicationPolicy(r.Context(), rec); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	s.replEng.Upsert(toEnginePolicy(rec))
	created(w, s.toReplView(rec))
}

// DeleteReplicationPolicy removes a policy from the engine + store.
func (s *Server) DeleteReplicationPolicy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	s.replEng.Remove(id)
	if err := s.store.DeleteReplicationPolicy(r.Context(), id); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	noContent(w)
}

// RunReplicationPolicy triggers an immediate replication cycle ("Run now").
func (s *Server) RunReplicationPolicy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.store.GetReplicationPolicy(r.Context(), id); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if _, ok := s.replEng.State(id); !ok {
		// Engine lost the policy (e.g. after a restart with persistence) — re-register,
		// with the same durable-replica handling as the boot path below.
		if p, err := s.store.GetReplicationPolicy(r.Context(), id); err == nil {
			s.replEng.Upsert(toEnginePolicy(p))
			s.replEng.AdoptPersistedReplica(p.ID, p.ReplicaVMID)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	cyc, err := s.replEng.RunNow(ctx, id)
	if err != nil {
		// A cycle that moved no data is now an error (replication.ErrNoDataTransferred)
		// instead of an "idle" policy with a fresh RPO, so this path fires on every
		// run today. writeEngineError gives it a 422 carrying the engine's sentence
		// rather than a 422 "The request payload is invalid" or a bare 500.
		writeEngineError(w, r, err)
		return
	}
	ok(w, cyc)
}

// FailoverReplicationPolicy powers on the replica + marks the policy failed-over.
//
// It refuses BEFORE calling the engine whenever the engine's live DR state says a
// failover cannot be honoured, and it refuses with the ENGINE'S OWN SENTENCE:
// replication.State.FailoverBlockedReason is computed by replication.failoverRefusal,
// which is also what Engine.Failover returns. There is therefore exactly one wording of
// the refusal across the greyed button, this 409 and the server log — an operator in an
// outage never has to reconcile two explanations. Pre-empting the engine buys the right
// status: the engine returns a plain error, which writeEngineError can only answer 500,
// while the truth is a 409 — the request is fine, the DR state cannot support it.
func (s *Server) FailoverReplicationPolicy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.store.GetReplicationPolicy(r.Context(), id); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	// Deliberately NOT re-registering an unknown policy the way RunReplicationPolicy
	// does: Upsert schedules an enabled policy, and LoadReplicationPolicies registers
	// every persisted row EXCEPT the ones already marked failed_over, so that is what an
	// unknown policy means here. Restarting replication as a side effect of a failover
	// click is not something this handler gets to decide.
	st, known := s.replEng.State(id)
	if !known {
		authz.WriteError(w, r, authz.Errorf(authz.ErrConflict,
			"Failover refused: this policy is not registered in the replication engine. Every persisted policy "+
				"is registered at startup except one already marked failed_over, so this policy has already been "+
				"failed over and its replica is the live VM."))
		return
	}
	if why := st.FailoverBlockedReason; why != "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrConflict, why))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	out, err := s.replEng.Failover(ctx, id)
	if err != nil {
		writeEngineError(w, r, err)
		return
	}
	ok(w, out)
}

// LoadReplicationPolicies registers + starts all enabled persisted policies. Called
// once at startup AFTER hypervisor connections are loaded (so the source/target
// providers are registered). Best-effort, mirroring LoadHypervisorConnections.
//
// What crosses the restart boundary is a deliberate choice, and it is the difference
// between a truthful DR surface and a dangerous one:
//
//   - the policy DEFINITION is restored (toEnginePolicy);
//   - the REPLICA REFERENCE is restored (AdoptPersistedReplica) — an existence fact,
//     which lets the engine name the VM in its refusals and in the replica column;
//   - the RPO stamp (last_sync_at) and the replica's byte accounting are NOT restored.
//     Both are claims about what the replica CONTAINS, and this server only makes such a
//     claim about a cycle it ran itself. Every build before this one recorded a replica's
//     provisioned disk size as "bytes transferred" while the V2V pass threw the converted
//     disk away, so a figure carried across an upgrade would authorise a failover onto an
//     empty VM. replication.replicaUnvouchedRefusal holds the full reasoning and is the
//     sentence the operator gets when they click Failover after an upgrade.
func (s *Server) LoadReplicationPolicies(ctx context.Context) {
	s.replEng.Start()
	rows, err := s.store.ListReplicationPolicies(ctx)
	if err != nil {
		return
	}
	for _, p := range rows {
		// Do not auto-resume a failed-over policy.
		if p.Status == string(replication.StatusFailedOver) {
			continue
		}
		s.replEng.Upsert(toEnginePolicy(p))
		s.replEng.AdoptPersistedReplica(p.ID, p.ReplicaVMID)
	}
}

// mountReplicationRoutes wires the cross-hypervisor replication surface. Reads use
// replication.read; create/delete/run/failover are operator-grade writes
// (replication.write). Mutations follow the fixed chain AuditWrap (OUTERMOST) ->
// RequireAAL -> RequirePermission -> handler so a denied mutation still records
// exactly one audit row. Global-scoped because a policy spans two providers.
func (s *Server) mountReplicationRoutes(pr chi.Router) {
	az := s.authz
	pr.With(az.RequirePermission("replication.read", nil)).
		Get("/replication/policies", s.ListReplicationPolicies)
	pr.With(az.RequirePermission("replication.read", nil)).
		Get("/replication/policies/{id}", s.GetReplicationPolicy)
	pr.With(az.AuditWrap("replication.policy.create"), az.RequireAAL, az.RequirePermission("replication.write", nil)).
		Post("/replication/policies", s.CreateReplicationPolicy)
	pr.With(az.AuditWrap("replication.policy.delete"), az.RequireAAL, az.RequirePermission("replication.write", nil)).
		Delete("/replication/policies/{id}", s.DeleteReplicationPolicy)
	pr.With(az.AuditWrap("replication.policy.run"), az.RequireAAL, az.RequirePermission("replication.write", nil)).
		Post("/replication/policies/{id}/run", s.RunReplicationPolicy)
	pr.With(az.AuditWrap("replication.policy.failover"), az.RequireAAL, az.RequirePermission("replication.write", nil)).
		Post("/replication/policies/{id}/failover", s.FailoverReplicationPolicy)
}
