package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/provider"
	"github.com/gtek-it/castor/server/internal/provider/docker"
	"github.com/gtek-it/castor/server/internal/provider/kube"
	"github.com/gtek-it/castor/server/internal/store"
)

// Remote container endpoint enrollment — the container-domain twin of
// hvconnections.go. An enrolled endpoint (Docker over TCP+mTLS/SSH, Swarm, or a
// Kubernetes cluster via uploaded kubeconfig) is persisted with its credential
// SEALED (AES-GCM, authz.SealSecret), and a live provider.Provider is built from
// the docker/kube factory and registered in s.reg under the endpoint id. On
// delete the provider is deregistered + closed. Creds are NEVER stored or
// returned in plaintext; the API surface exposes only hasSecret.

// containerEndpointView is the API representation of an enrolled endpoint. It
// NEVER includes the sealed credential — only hasSecret.
type containerEndpointView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Host      string `json:"host"`
	TLSVerify bool   `json:"tlsVerify"`
	CertPath  string `json:"certPath,omitempty"`
	HasSecret bool   `json:"hasSecret"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	CreatedAt int64  `json:"createdAt"` // unix seconds (UTC), for client consistency
}

func toContainerEndpointView(e *provider.ContainerEndpoint) containerEndpointView {
	var ts int64
	if !e.CreatedAt.IsZero() {
		ts = e.CreatedAt.Unix()
	}
	return containerEndpointView{
		ID: e.ID, Name: e.Name, Kind: e.Kind, Host: e.Host,
		TLSVerify: e.TLSVerify, CertPath: e.CertPath, HasSecret: e.HasSecret(),
		Status: e.Status, Error: e.Error, CreatedAt: ts,
	}
}

// containerEndpointInput is the create/test request body.
type containerEndpointInput struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`     // docker | swarm | kubernetes
	Host      string `json:"host"`     // tcp://host:2376, ssh://user@host, kubeconfig path
	TLSVerify bool   `json:"tlsVerify"`
	CertPath  string `json:"certPath"` // optional server-side cert dir override
	Secret    string `json:"secret"`   // JSON {ca,cert,key} (docker mTLS) or kubeconfig YAML (k8s)
	Enabled   bool   `json:"enabled"`  // connect + register immediately on create
}

func (in containerEndpointInput) validate() error {
	if strings.TrimSpace(in.Name) == "" {
		return authz.Errorf(authz.ErrValidation, "name is required")
	}
	if !provider.ValidContainerEndpointKinds[in.Kind] {
		return authz.Errorf(authz.ErrValidation, "kind must be one of docker|swarm|kubernetes")
	}
	// docker/swarm always need a host (tcp://, ssh://, unix://). kubernetes may
	// omit host when an inline kubeconfig (Secret) is provided.
	if (in.Kind == provider.EndpointKindDocker || in.Kind == provider.EndpointKindSwarm) && strings.TrimSpace(in.Host) == "" {
		return authz.Errorf(authz.ErrValidation, "host is required for "+in.Kind)
	}
	if in.Kind == provider.EndpointKindKubernetes && strings.TrimSpace(in.Host) == "" && strings.TrimSpace(in.Secret) == "" {
		return authz.Errorf(authz.ErrValidation, "either a kubeconfig (secret) or host is required for kubernetes")
	}
	return nil
}

// ListContainerEndpoints returns all enrolled endpoints (no secrets).
func (s *Server) ListContainerEndpoints(w http.ResponseWriter, r *http.Request) {
	eps, err := provider.ListContainerEndpoints(r.Context(), s.store.DB())
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	out := make([]containerEndpointView, 0, len(eps))
	for _, e := range eps {
		out = append(out, toContainerEndpointView(e))
	}
	ok(w, out)
}

// TestContainerEndpoint builds the live provider and health-checks it WITHOUT
// persisting — the "test connection" button before save.
func (s *Server) TestContainerEndpoint(w http.ResponseWriter, r *http.Request) {
	var in containerEndpointInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := in.validate(); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.probeContainer(ctx, "test-"+store.NewUUID(), in); err != nil {
		// A connection failure is 422 (the input/endpoint is the problem), with a
		// sanitized message — secrets never appear in these errors.
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "connection test failed: "+err.Error()))
		return
	}
	ok(w, map[string]any{"ok": true})
}

// CreateContainerEndpoint persists an endpoint (sealing the credential) and, if
// enabled, builds + registers the LIVE provider immediately.
func (s *Server) CreateContainerEndpoint(w http.ResponseWriter, r *http.Request) {
	var in containerEndpointInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := in.validate(); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	id := store.NewUUID()
	rec := &provider.ContainerEndpoint{
		ID: id, Name: in.Name, Kind: in.Kind, Host: in.Host,
		TLSVerify: in.TLSVerify, CertPath: in.CertPath, Status: "disconnected",
	}
	if in.Secret != "" {
		sealed, err := authz.SealSecret(s.cfg.SecretKey, []byte(in.Secret))
		if err != nil {
			authz.WriteError(w, r, err)
			return
		}
		rec.SecretEnc = sealed
	}
	if err := provider.CreateContainerEndpoint(r.Context(), s.store.DB(), rec); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	// Connect + register now if requested (best-effort; status reflects the result).
	if in.Enabled {
		s.connectContainer(r.Context(), rec, in.Secret)
		if updated, err := provider.GetContainerEndpoint(r.Context(), s.store.DB(), id); err == nil {
			rec = updated
		}
	}
	created(w, toContainerEndpointView(rec))
}

// DeleteContainerEndpoint deregisters the live provider and removes the endpoint.
func (s *Server) DeleteContainerEndpoint(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if p, ok := s.reg.Deregister(id); ok {
		_ = p.Close()
	}
	if err := provider.DeleteContainerEndpoint(r.Context(), s.store.DB(), id); err != nil {
		if errors.Is(err, provider.ErrNotFound) {
			authz.WriteError(w, r, authz.ErrNotFound)
			return
		}
		authz.WriteError(w, r, err)
		return
	}
	noContent(w)
}

// buildContainerProvider constructs the live provider.Provider for an endpoint
// from its (plaintext) credential material WITHOUT persisting anything. Used by
// test (transient) and connect (then registers). The caller owns Close() on the
// error path. Swarm is reached via the Docker client (a Swarm manager exposes
// the Engine API), so it uses the docker factory.
func (s *Server) buildContainerProvider(ctx context.Context, id, kind, host string, tlsVerify bool, plaintextSecret string) (provider.Provider, error) {
	switch kind {
	case provider.EndpointKindDocker, provider.EndpointKindSwarm:
		return docker.NewFromEndpoint(ctx, id, host, tlsVerify, []byte(plaintextSecret))
	case provider.EndpointKindKubernetes:
		if strings.TrimSpace(plaintextSecret) == "" {
			// No inline kubeconfig: host is a kubeconfig path (or "" -> in-cluster /
			// default loading rules).
			return kube.NewWithID(host, id)
		}
		return kube.NewFromKubeconfig(id, []byte(plaintextSecret))
	default:
		return nil, authz.Errorf(authz.ErrValidation, "unsupported endpoint kind: "+kind)
	}
}

// probeContainer builds a transient provider from the input and pings it, without
// persisting. Used by the test handler.
func (s *Server) probeContainer(ctx context.Context, id string, in containerEndpointInput) error {
	p, err := s.buildContainerProvider(ctx, id, in.Kind, in.Host, in.TLSVerify, in.Secret)
	if err != nil {
		return err
	}
	defer func() { _ = p.Close() }()
	return p.Ping(ctx)
}

// connectContainer opens the sealed secret (or uses the provided plaintext on
// create), builds the LIVE provider, pings it, registers it, and records status.
// Never logs the secret. Used on create and on startup.
func (s *Server) connectContainer(ctx context.Context, rec *provider.ContainerEndpoint, plaintextSecret string) {
	secret := plaintextSecret
	if secret == "" && len(rec.SecretEnc) > 0 {
		if opened, err := authz.OpenSecret(s.cfg.SecretKey, rec.SecretEnc); err == nil {
			secret = string(opened)
		}
	}
	p, err := s.buildContainerProvider(ctx, rec.ID, rec.Kind, rec.Host, rec.TLSVerify, secret)
	if err != nil {
		_ = provider.UpdateContainerEndpointStatus(ctx, s.store.DB(), rec.ID, "error", err.Error())
		return
	}
	if err := p.Ping(ctx); err != nil {
		_ = p.Close()
		_ = provider.UpdateContainerEndpointStatus(ctx, s.store.DB(), rec.ID, "error", err.Error())
		return
	}
	s.reg.Register(p)
	_ = provider.UpdateContainerEndpointStatus(ctx, s.store.DB(), rec.ID, "connected", "")
}

// LoadContainerEndpoints connects + registers every persisted endpoint at
// startup. Called once at boot (twin of LoadHypervisorConnections). Best-effort:
// a failing connection is recorded as 'error' and skipped, never blocking boot.
func (s *Server) LoadContainerEndpoints(ctx context.Context) {
	eps, err := provider.ListContainerEndpoints(ctx, s.store.DB())
	if err != nil {
		return
	}
	for _, e := range eps {
		s.connectContainer(ctx, e, "")
	}
}

// RegisterContainerRoutes wires the remote-container-endpoint enrollment
// surface. The router calls this (mirrors mountHypervisorConnRoutes). Reads use
// container.endpoint.read; create/test use container.endpoint.create; delete uses
// container.endpoint.delete — all configure infrastructure access and handle
// sealed credentials, so mutations require AAL2 step-up + audit. Fixed chain.
func (s *Server) RegisterContainerRoutes(pr chi.Router) {
	az := s.authz
	pr.With(az.RequirePermission("container.endpoint.read", nil)).
		Get("/container/endpoints", s.ListContainerEndpoints)
	pr.With(az.AuditWrap("container.endpoint.test"), az.RequireAAL, az.RequirePermission("container.endpoint.create", nil)).
		Post("/container/endpoints/test", s.TestContainerEndpoint)
	pr.With(az.AuditWrap("container.endpoint.create"), az.RequireAAL, az.RequirePermission("container.endpoint.create", nil)).
		Post("/container/endpoints", s.CreateContainerEndpoint)
	pr.With(az.AuditWrap("container.endpoint.delete"), az.RequireAAL, az.RequirePermission("container.endpoint.delete", nil)).
		Delete("/container/endpoints/{id}", s.DeleteContainerEndpoint)
}
