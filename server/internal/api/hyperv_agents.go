package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
)

func (s *Server) ListHyperVAgents(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "Hyper-V agent gateway is disabled."))
		return
	}
	agents, err := s.store.ListHyperVAgents(r.Context())
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ok(w, agents)
}

func (s *Server) CreateHyperVAgentEnrollment(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "Hyper-V agent gateway is disabled."))
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "name is required"))
		return
	}
	enrollment, err := s.agents.CreateEnrollment(r.Context(), in.Name)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	created(w, enrollment)
}

func (s *Server) RevokeHyperVAgent(w http.ResponseWriter, r *http.Request) {
	if err := s.store.RevokeHyperVAgent(r.Context(), chi.URLParam(r, "id")); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	noContent(w)
}

func (s *Server) mountHyperVAgentRoutes(pr chi.Router) {
	az := s.authz
	pr.With(az.RequirePermission("vm.read", nil)).Get("/hyperv/agents", s.ListHyperVAgents)
	pr.With(az.AuditWrap("hyperv.agent.enrollment.create"), az.RequireAAL, az.RequirePermission("vm.create", nil)).
		Post("/hyperv/agents/enrollments", s.CreateHyperVAgentEnrollment)
	pr.With(az.AuditWrap("hyperv.agent.revoke"), az.RequireAAL, az.RequirePermission("vm.create", nil)).
		Delete("/hyperv/agents/{id}", s.RevokeHyperVAgent)
}
