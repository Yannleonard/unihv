package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/insights"
	"github.com/gtek-it/castor/server/internal/store"
)

// mountInsightsRoutes wires the UniHV cross-domain insights feed (read-only,
// gated by insights.read at global scope).
func (s *Server) mountInsightsRoutes(pr chi.Router) {
	az := s.authz
	pr.With(az.RequirePermission("insights.read", authz.GlobalScope)).Get("/insights", s.Insights)
}

// Insights serves GET /insights — the actionable drift/health/best-practice feed
// computed over the unified VM + container inventory. Thresholds come from the
// settings table (engine defaults when absent/invalid).
func (s *Server) Insights(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()

	var th insights.Thresholds
	if raw := s.store.GetSettingDefault(ctx, store.SettingInsightsThresholds, ""); raw != "" {
		_ = json.Unmarshal([]byte(raw), &th)
	}
	th = th.Normalize()

	now := time.Now().UTC()
	u := s.agg.All(ctx, now)
	feed := insights.AnalyzeWith(u, th, now, s.insightsEvidence(ctx))
	ok(w, feed)
}

// insightsEvidence builds the facts the insights engine cannot read for itself,
// from the two durable policy tables vm.no_backup names in its detail text.
//
// The nil-on-failure contract is the whole point (see insights.Evidence.Protection):
// a failed or partial read means "we do not know whether this VM is protected", and
// answering "not protected" to that question sends an operator to buy backup for a
// VM that already has it. So EITHER read failing yields a nil index, which keeps
// vm.no_backup silent and makes the feed carry insights.protection_unevaluated
// instead. Both reads succeeding — even with zero rows — is a real verdict and does
// flag every running VM.
//
// ClusterMembershipComplete is deliberately left empty. Attesting that a provider's
// ListClusters enumerates every node is a fact only the transport knows, and no
// provider exposes it yet; keying it off a hardcoded provider-kind list here would
// be this layer asserting something it cannot observe. Until that seam exists
// (plan V3/V7), cluster.single_host stays silent and clusters report
// cluster.membership_unverified.
func (s *Server) insightsEvidence(ctx context.Context) insights.Evidence {
	backups, bErr := s.store.ListVMBackupPolicies(ctx)
	repls, rErr := s.store.ListReplicationPolicies(ctx)
	if bErr != nil || rErr != nil {
		return insights.Evidence{}
	}

	idx := insights.NewProtectionIndex()
	for _, p := range backups {
		idx.AddBackupPolicy(p.ProviderID, p.VMID, p.Name, p.Enabled)
	}
	for _, p := range repls {
		// Keyed on the SOURCE side: the replica is what protects the source VM.
		idx.AddReplicationPolicy(p.SourceProviderID, p.SourceVMID, p.Name, p.Enabled)
	}
	return insights.Evidence{Protection: idx}
}
