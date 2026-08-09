package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/migrate"
)

// migrateRequestBody is the V2V migration request payload.
type migrateRequestBody struct {
	SourceProviderID string `json:"sourceProviderId"`
	SourceVMID       string `json:"sourceVmId"`
	TargetProviderID string `json:"targetProviderId"`
	TargetHostID     string `json:"targetHostId"`
	TargetStorageID  string `json:"targetStorageId"`
	TargetName       string `json:"targetName"`
	PowerOnAfter     bool   `json:"powerOnAfter"`
}

func (b migrateRequestBody) toRequest() migrate.Request {
	return migrate.Request{
		SourceProviderID: b.SourceProviderID, SourceVMID: b.SourceVMID,
		TargetProviderID: b.TargetProviderID, TargetHostID: b.TargetHostID,
		TargetStorageID: b.TargetStorageID, TargetName: b.TargetName, PowerOnAfter: b.PowerOnAfter,
	}
}

// requireV2VProviders resolves BOTH endpoints before the engine does, so an
// unknown id answers 404 naming the side that is missing. migrate.Preflight
// reports the same condition as a plain error ("migrate: unknown source provider
// %q") that carries no sentinel, so left to the engine it would reach the operator
// as a generic 500 — the request is simply pointing at a hypervisor this server
// does not have.
func (s *Server) requireV2VProviders(b migrateRequestBody) error {
	if _, found := s.vreg.Get(b.SourceProviderID); !found {
		return authz.Errorf(authz.ErrNotFound, "Unknown source hypervisor: "+authz.SanitizeMessage(b.SourceProviderID))
	}
	if _, found := s.vreg.Get(b.TargetProviderID); !found {
		return authz.Errorf(authz.ErrNotFound, "Unknown target hypervisor: "+authz.SanitizeMessage(b.TargetProviderID))
	}
	return nil
}

// V2VPreflight runs the read-only pre-flight checks for a proposed migration. It
// answers 200 with the verdict — including a verdict of "blocked" — because the UI
// renders res.Issues verbatim; a blocked pre-flight is a successful READ of a
// blocked migration, not a failed request.
func (s *Server) V2VPreflight(w http.ResponseWriter, r *http.Request) {
	var body migrateRequestBody
	if err := decodeJSON(w, r, &body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := s.requireV2VProviders(body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()
	res, err := s.migEng.Preflight(ctx, body.toRequest())
	if err != nil {
		writeEngineError(w, r, err)
		return
	}
	ok(w, res)
}

// V2VStart refuses a migration whose pre-flight is not clean and only queues a job
// when it is.
//
// The engine's Start returns a job id (201) and lets the job itself fail, which
// meant the refusal was only visible to whoever polled /v2v/jobs/{id} afterwards —
// the operator got a "201 Created, migration started". Running Preflight here
// turns that into a synchronous 422 carrying every blocking reason, which is the
// plan's acceptance criterion for this wave: "Une V2V vers un provider sans seam
// d'import retourne 422 avec un message nommant le provider, et AUCUNE VM n'est
// creee sur la cible". Nothing at all is created here: no job row, no target VM.
//
// Preflight unconditionally reports the missing disk-import seam today, so this
// path always answers 422. The Start call below is NOT dead code kept for show —
// it is the branch that runs the day a provider implements the import seam, and
// the gate above is what stops a half-built import from silently shipping.
func (s *Server) V2VStart(w http.ResponseWriter, r *http.Request) {
	var body migrateRequestBody
	if err := decodeJSON(w, r, &body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := s.requireV2VProviders(body); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()
	pf, err := s.migEng.Preflight(ctx, body.toRequest())
	if err != nil {
		writeEngineError(w, r, err)
		return
	}
	if !pf.OK {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation,
			"Migration refused: "+authz.SanitizeMessage(strings.Join(pf.Issues, "; "))))
		return
	}
	id := s.migEng.Start(body.toRequest())
	created(w, map[string]string{"id": id})
}

// V2VJobs lists all migration jobs.
func (s *Server) V2VJobs(w http.ResponseWriter, r *http.Request) {
	ok(w, s.migEng.List())
}

// V2VJob returns one migration job's progress.
func (s *Server) V2VJob(w http.ResponseWriter, r *http.Request) {
	p, found := s.migEng.Get(chi.URLParam(r, "jobID"))
	if !found {
		authz.WriteError(w, r, authz.ErrNotFound)
		return
	}
	ok(w, p)
}

// mountMigrateRoutes wires the V2V migration surface. Pre-flight + reads use
// v2v.read; starting a migration is an operator-grade write (v2v.migrate) gated by
// the fixed AuditWrap->AAL->RequirePermission chain. Global-scoped because a V2V
// spans two providers.
func (s *Server) mountMigrateRoutes(pr chi.Router) {
	az := s.authz
	pr.With(az.RequirePermission("v2v.read", nil)).Get("/v2v/jobs", s.V2VJobs)
	pr.With(az.RequirePermission("v2v.read", nil)).Get("/v2v/jobs/{jobID}", s.V2VJob)
	pr.With(az.RequirePermission("v2v.read", nil)).Post("/v2v/preflight", s.V2VPreflight)
	pr.With(az.AuditWrap("v2v.migrate"), az.RequireAAL, az.RequirePermission("v2v.migrate", nil)).
		Post("/v2v/migrate", s.V2VStart)
}
