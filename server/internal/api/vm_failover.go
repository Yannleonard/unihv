package api

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// vmFailoverBody is the HA-failover request: TargetNodeID is optional (empty =
// let the provider pick the best healthy host in the VM's cluster).
type vmFailoverBody struct {
	TargetNodeID string `json:"targetNodeId"`
}

// VMFailover triggers an HA failover: relocate the VM onto a healthy node in its
// cluster (HA restart / host drain). Requires the provider to implement
// vprovider.FailoverProvider + advertise CapFailover, else 405 (pre-flight greying
// mirrors console/migrate). Operator-grade (vm.failover).
func (s *Server) VMFailover(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	fp, impl := p.(vprovider.FailoverProvider)
	if !impl || !p.Capabilities().Has(vprovider.CapFailover) {
		authz.WriteError(w, r, authz.ErrMethodNotAllowed)
		return
	}
	var body vmFailoverBody
	// A missing/empty body defaults to an auto-selected target (TargetNodeID="").
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &body); err != nil {
			authz.WriteError(w, r, err)
			return
		}
	}
	ctx, cancel := contextWithTimeout(r, 120*time.Second)
	defer cancel()
	task, err := fp.FailoverVM(ctx, chi.URLParam(r, "vmID"), body.TargetNodeID)
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, task)
}

// VMPlacement returns the live DRS-style placement recommendations for a cluster
// (balance / power-on placement / rule violations). Read-only analytics, gated by
// inventory.read. Requires the provider to implement vprovider.PlacementProvider +
// advertise CapDRSPlacement, else 405.
func (s *Server) VMPlacement(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	pp, impl := p.(vprovider.PlacementProvider)
	if !impl || !p.Capabilities().Has(vprovider.CapDRSPlacement) {
		authz.WriteError(w, r, authz.ErrMethodNotAllowed)
		return
	}
	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()
	recs, err := pp.PlacementRecommendations(ctx, chi.URLParam(r, "clusterID"))
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, recs)
}
