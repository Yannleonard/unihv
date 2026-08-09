package api

// storage_enterprise.go wires the REST surface for the enterprise BLOCK/FILE
// provisioning backends (TrueNAS, NetApp ONTAP, Ceph) defined by
// storage.BlockStorageProvider. It is the storage-domain twin of
// container_endpoints.go: an enrolled backend is persisted with its SECRET
// credential SEALED (AES-256-GCM, authz.SealSecret), a live
// storage.BlockStorageProvider is built from the matching factory
// (NewTrueNAS/NewNetApp/NewCeph) and cached for volume operations, and on
// delete the live instance is dropped. Secrets are NEVER stored or returned in
// plaintext; the API surface exposes only hasSecret.
//
// The live-backend cache is a package-level registry (one Server per process)
// guarded by a mutex, so this file is fully self-contained and needs no change
// to server.go. The Tech Lead may migrate it to a Server field alongside the
// router.go / main.go wiring.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/storage"
	"github.com/gtek-it/castor/server/internal/store"
)

// validEnterpriseStorageTypes is the allowlist of accepted backend Type values.
var validEnterpriseStorageTypes = map[string]bool{
	"truenas": true,
	"netapp":  true,
	"ceph":    true,
}

// enterpriseBackendType constants mirror the storage factory dispatch.
const (
	enterpriseTypeTrueNAS = "truenas"
	enterpriseTypeNetApp  = "netapp"
	enterpriseTypeCeph    = "ceph"
)

// --- live-backend cache -----------------------------------------------------

// enterpriseBackendCache holds the LIVE (connected) BlockStorageProvider
// instances keyed by backend id, so volume operations reuse an authenticated
// client instead of rebuilding it per request. Package-level (one Server per
// process), guarded by an RWMutex. storage.BlockStorageProvider has no Close,
// so deregister simply drops the reference (the underlying http.Client is GC'd).
var enterpriseBackendCache = struct {
	sync.RWMutex
	m map[string]storage.BlockStorageProvider
}{m: make(map[string]storage.BlockStorageProvider)}

// registerEnterpriseBackend caches a connected backend under its id.
func (s *Server) registerEnterpriseBackend(id string, b storage.BlockStorageProvider) {
	enterpriseBackendCache.Lock()
	enterpriseBackendCache.m[id] = b
	enterpriseBackendCache.Unlock()
}

// deregisterEnterpriseBackend removes and returns a cached backend.
func (s *Server) deregisterEnterpriseBackend(id string) (storage.BlockStorageProvider, bool) {
	enterpriseBackendCache.Lock()
	defer enterpriseBackendCache.Unlock()
	b, ok := enterpriseBackendCache.m[id]
	if ok {
		delete(enterpriseBackendCache.m, id)
	}
	return b, ok
}

// getEnterpriseBackend returns a cached backend (read-only lookup).
func (s *Server) getEnterpriseBackend(id string) (storage.BlockStorageProvider, bool) {
	enterpriseBackendCache.RLock()
	defer enterpriseBackendCache.RUnlock()
	b, ok := enterpriseBackendCache.m[id]
	return b, ok
}

// --- persistence model ------------------------------------------------------

// storageEnterpriseBackend is a row of storage_enterprise_backends: one enrolled
// BLOCK/FILE provisioning backend. The SECRET credential (TrueNAS API token,
// NetApp password, or Ceph secret key) is sealed with AES-256-GCM in SecretEnc
// and is NEVER serialized (json:"-"); the API surfaces only HasSecret. The
// username field holds only a NON-SECRET identifier (NetApp user / Ceph access
// key id) when applicable.
type storageEnterpriseBackend struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Type        string    `json:"type"` // truenas | netapp | ceph
	Host        string    `json:"host"` // API endpoint
	Username    string    `json:"username,omitempty"` // non-secret id (netapp user / ceph access key)
	SecretEnc   []byte    `json:"-"`                  // sealed secret (AES-GCM)
	InsecureTLS bool      `json:"insecureTls"`
	Pool        string    `json:"pool,omitempty"`
	Status      string    `json:"status"` // connected | disconnected | error
	Error       string    `json:"error,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// HasSecret reports whether sealed credential material is stored.
func (b *storageEnterpriseBackend) HasSecret() bool { return len(b.SecretEnc) > 0 }

// seCols is the canonical column list, used by every SELECT. api_key is read
// but intentionally never written (TrueNAS token lives sealed in secret_enc).
const seCols = `id, name, type, host, api_key, username, secret_enc, insecure_tls, pool, status, last_error, created_at`

func scanStorageEnterpriseBackend(row interface{ Scan(...any) error }) (*storageEnterpriseBackend, error) {
	var b storageEnterpriseBackend
	var apiKey, username, pool, lastErr sql.NullString
	var secret []byte
	var insecureTLS int
	var createdAt sql.NullTime
	if err := row.Scan(&b.ID, &b.Name, &b.Type, &b.Host, &apiKey, &username, &secret,
		&insecureTLS, &pool, &b.Status, &lastErr, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, authz.ErrNotFound
		}
		return nil, err
	}
	// api_key is reserved/unused (secrets live sealed); username is a non-secret id.
	b.Username = username.String
	b.SecretEnc = secret
	b.InsecureTLS = insecureTLS != 0
	b.Pool = pool.String
	b.Error = lastErr.String
	if createdAt.Valid {
		b.CreatedAt = createdAt.Time
	}
	return &b, nil
}

// listStorageEnterpriseBackends returns all enrolled backends ordered by name.
func listStorageEnterpriseBackends(ctx context.Context, db *sql.DB) ([]*storageEnterpriseBackend, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+seCols+` FROM storage_enterprise_backends ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*storageEnterpriseBackend
	for rows.Next() {
		b, err := scanStorageEnterpriseBackend(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// getStorageEnterpriseBackend returns one backend by id (authz.ErrNotFound if absent).
func getStorageEnterpriseBackend(ctx context.Context, db *sql.DB, id string) (*storageEnterpriseBackend, error) {
	return scanStorageEnterpriseBackend(db.QueryRowContext(ctx, `SELECT `+seCols+` FROM storage_enterprise_backends WHERE id = ?`, id))
}

// createStorageEnterpriseBackend inserts a new backend. SecretEnc may be nil.
// A UNIQUE(name) collision is mapped to authz.ErrConflict.
func createStorageEnterpriseBackend(ctx context.Context, db *sql.DB, b *storageEnterpriseBackend) error {
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now().UTC()
	}
	if b.Status == "" {
		b.Status = "disconnected"
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO storage_enterprise_backends
			(id, name, type, host, api_key, username, secret_enc, insecure_tls, pool, status, last_error, created_at)
		 VALUES (?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, NULL, ?)`,
		b.ID, b.Name, b.Type, b.Host, seNullString(b.Username),
		b.SecretEnc, seBoolToInt(b.InsecureTLS), seNullString(b.Pool), b.Status, b.CreatedAt)
	if err != nil && isUniqueViolation(err) {
		return authz.Errorf(authz.ErrConflict, "A storage backend with that name already exists.")
	}
	return err
}

// updateStorageEnterpriseStatus updates the runtime status and sanitized last
// error of a backend (error may be "" to clear).
func updateStorageEnterpriseStatus(ctx context.Context, db *sql.DB, id, status, lastErr string) error {
	_, err := db.ExecContext(ctx,
		`UPDATE storage_enterprise_backends SET status = ?, last_error = ? WHERE id = ?`,
		status, seNullString(lastErr), id)
	return err
}

// deleteStorageEnterpriseBackend removes a backend by id (authz.ErrNotFound if absent).
func deleteStorageEnterpriseBackend(ctx context.Context, db *sql.DB, id string) error {
	res, err := db.ExecContext(ctx, `DELETE FROM storage_enterprise_backends WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return authz.ErrNotFound
	}
	return nil
}

// isUniqueViolation detects a SQLite UNIQUE constraint failure from a driver
// error (the store surfaces raw driver errors for UNIQUE collisions).
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique")
}

// seBoolToInt maps a bool to the INTEGER column convention (0/1).
func seBoolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// seNullString maps an empty string to SQL NULL (otherwise the raw string).
func seNullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// --- API views / inputs -----------------------------------------------------

// storageEnterpriseView is the API representation of an enrolled backend. It
// NEVER includes the sealed credential — only hasSecret.
type storageEnterpriseView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Host        string `json:"host"`
	Username    string `json:"username,omitempty"` // non-secret id
	HasSecret   bool   `json:"hasSecret"`
	InsecureTLS bool   `json:"insecureTls"`
	Pool        string `json:"pool,omitempty"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	CreatedAt   int64  `json:"createdAt"` // unix seconds (UTC), for client consistency
}

func toStorageEnterpriseView(b *storageEnterpriseBackend) storageEnterpriseView {
	var ts int64
	if !b.CreatedAt.IsZero() {
		ts = b.CreatedAt.Unix()
	}
	return storageEnterpriseView{
		ID: b.ID, Name: b.Name, Type: b.Type, Host: b.Host, Username: b.Username,
		HasSecret: b.HasSecret(), InsecureTLS: b.InsecureTLS, Pool: b.Pool,
		Status: b.Status, Error: b.Error, CreatedAt: ts,
	}
}

// storageEnterpriseInput is the create request body. The secret material
// depends on the backend type and is SEALED into secret_enc:
//   - truenas -> apiKey (API token)
//   - netapp  -> password (basic-auth password; username is a non-secret id)
//   - ceph    -> secretKey (radosgw secret; username is the access key id)
type storageEnterpriseInput struct {
	Name        string `json:"name"`
	Type        string `json:"type"` // truenas | netapp | ceph
	Host        string `json:"host"`
	APIKey      string `json:"apiKey"`   // truenas token (sealed)
	Username    string `json:"username"` // netapp user / ceph access key id (plaintext)
	Password    string `json:"password"` // netapp pass (sealed)
	SecretKey   string `json:"secretKey"` // ceph secret key (sealed)
	InsecureTLS bool   `json:"insecureTls"`
	Pool        string `json:"pool"` // optional: ceph pool | netapp SVM | truenas pool
	Enabled     bool   `json:"enabled"` // connect + register immediately on create
}

func (in storageEnterpriseInput) validate() error {
	if strings.TrimSpace(in.Name) == "" {
		return authz.Errorf(authz.ErrValidation, "name is required")
	}
	if !validEnterpriseStorageTypes[in.Type] {
		return authz.Errorf(authz.ErrValidation, "type must be one of truenas|netapp|ceph")
	}
	if strings.TrimSpace(in.Host) == "" {
		return authz.Errorf(authz.ErrValidation, "host is required")
	}
	switch in.Type {
	case enterpriseTypeTrueNAS:
		if strings.TrimSpace(in.APIKey) == "" {
			return authz.Errorf(authz.ErrValidation, "apiKey is required for truenas")
		}
	case enterpriseTypeNetApp:
		if strings.TrimSpace(in.Username) == "" || strings.TrimSpace(in.Password) == "" {
			return authz.Errorf(authz.ErrValidation, "username and password are required for netapp")
		}
	case enterpriseTypeCeph:
		if strings.TrimSpace(in.Username) == "" || strings.TrimSpace(in.SecretKey) == "" {
			return authz.Errorf(authz.ErrValidation, "username (access key) and secretKey are required for ceph")
		}
	}
	return nil
}

// secretFor returns the plaintext secret to seal and build the backend with,
// according to the backend type.
func (in storageEnterpriseInput) secretFor() string {
	switch in.Type {
	case enterpriseTypeTrueNAS:
		return in.APIKey
	case enterpriseTypeNetApp:
		return in.Password
	case enterpriseTypeCeph:
		return in.SecretKey
	}
	return ""
}

// --- factory ----------------------------------------------------------------

// buildEnterpriseBackend constructs the live storage.BlockStorageProvider for a
// backend type from its (plaintext) credential material WITHOUT persisting
// anything. Used by test (transient) and connect (then caches). The dispatch
// mirrors the storage constructors (host, apiKey/user+pass, insecureTLS).
func buildEnterpriseBackend(backendType, host, username, secret, pool string, insecureTLS bool) (storage.BlockStorageProvider, error) {
	switch backendType {
	case enterpriseTypeTrueNAS:
		return storage.NewTrueNAS(host, secret, insecureTLS), nil
	case enterpriseTypeNetApp:
		return storage.NewNetApp(host, username, secret, insecureTLS), nil
	case enterpriseTypeCeph:
		b := storage.NewCeph(host, username, secret, insecureTLS)
		if strings.TrimSpace(pool) != "" {
			b.Pool = pool // switch List/Create/Delete to the RBD block-image admin API
		}
		return b, nil
	default:
		return nil, authz.Errorf(authz.ErrValidation, "unsupported storage backend type: "+backendType)
	}
}

// materializeEnterpriseBackend opens the sealed secret and builds a LIVE
// storage.BlockStorageProvider WITHOUT caching it. Used by the test handler
// (transient) and as a fallback in volume handlers. Never logs the secret.
func (s *Server) materializeEnterpriseBackend(_ context.Context, rec *storageEnterpriseBackend) (storage.BlockStorageProvider, error) {
	secret := ""
	if len(rec.SecretEnc) > 0 {
		opened, err := authz.OpenSecret(s.cfg.SecretKey, rec.SecretEnc)
		if err != nil {
			return nil, authz.Errorf(authz.ErrInternal, "failed to unseal storage credential")
		}
		secret = string(opened)
	}
	return buildEnterpriseBackend(rec.Type, rec.Host, rec.Username, secret, rec.Pool, rec.InsecureTLS)
}

// connectStorageEnterprise opens the sealed secret (or uses the provided
// plaintext on create), builds the LIVE backend, health-checks it (Test),
// caches it, and records status. Never logs the secret. Used on create and on
// startup. Best-effort: a failure is recorded as 'error' and skipped.
func (s *Server) connectStorageEnterprise(ctx context.Context, rec *storageEnterpriseBackend, plaintextSecret string) {
	secret := plaintextSecret
	if secret == "" && len(rec.SecretEnc) > 0 {
		if opened, err := authz.OpenSecret(s.cfg.SecretKey, rec.SecretEnc); err == nil {
			secret = string(opened)
		}
	}
	b, err := buildEnterpriseBackend(rec.Type, rec.Host, rec.Username, secret, rec.Pool, rec.InsecureTLS)
	if err != nil {
		_ = updateStorageEnterpriseStatus(ctx, s.store.DB(), rec.ID, "error", err.Error())
		return
	}
	testCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := b.Test(testCtx); err != nil {
		_ = updateStorageEnterpriseStatus(ctx, s.store.DB(), rec.ID, "error", err.Error())
		return
	}
	s.registerEnterpriseBackend(rec.ID, b)
	_ = updateStorageEnterpriseStatus(ctx, s.store.DB(), rec.ID, "connected", "")
}

// enterpriseBackendFor resolves a LIVE backend for the request: the cached
// (connected) instance when available, otherwise a transient one materialized
// from the sealed credential (so volume ops work even when startup load failed).
func (s *Server) enterpriseBackendFor(r *http.Request, id string) (storage.BlockStorageProvider, error) {
	if b, ok := s.getEnterpriseBackend(id); ok {
		return b, nil
	}
	rec, err := getStorageEnterpriseBackend(r.Context(), s.store.DB(), id)
	if err != nil {
		return nil, err
	}
	return s.materializeEnterpriseBackend(r.Context(), rec)
}

// --- handlers ---------------------------------------------------------------

// LoadStorageEnterpriseBackends connects + caches every persisted backend at
// startup. Called once at boot (twin of LoadContainerEndpoints /
// LoadHypervisorConnections). Best-effort: a failing connection is recorded as
// 'error' and skipped, never blocking boot.
func (s *Server) LoadStorageEnterpriseBackends(ctx context.Context) {
	backends, err := listStorageEnterpriseBackends(ctx, s.store.DB())
	if err != nil {
		return
	}
	for _, b := range backends {
		s.connectStorageEnterprise(ctx, b, "")
	}
}

// ListStorageEnterpriseBackends returns all enrolled backends (no secrets).
func (s *Server) ListStorageEnterpriseBackends(w http.ResponseWriter, r *http.Request) {
	backends, err := listStorageEnterpriseBackends(r.Context(), s.store.DB())
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	out := make([]storageEnterpriseView, 0, len(backends))
	for _, b := range backends {
		out = append(out, toStorageEnterpriseView(b))
	}
	ok(w, out)
}

// CreateStorageEnterpriseBackend persists a backend (sealing the credential)
// and, if enabled, builds + caches the LIVE provider immediately.
func (s *Server) CreateStorageEnterpriseBackend(w http.ResponseWriter, r *http.Request) {
	var in storageEnterpriseInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := in.validate(); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	id := store.NewUUID()
	rec := &storageEnterpriseBackend{
		ID: id, Name: in.Name, Type: in.Type, Host: in.Host,
		Username: strings.TrimSpace(in.Username), InsecureTLS: in.InsecureTLS,
		Pool: strings.TrimSpace(in.Pool), Status: "disconnected",
	}
	secret := in.secretFor()
	if secret != "" {
		sealed, err := authz.SealSecret(s.cfg.SecretKey, []byte(secret))
		if err != nil {
			authz.WriteError(w, r, err)
			return
		}
		rec.SecretEnc = sealed
	}
	if err := createStorageEnterpriseBackend(r.Context(), s.store.DB(), rec); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	authz.SetAuditTarget(r, "storage_enterprise", rec.ID, rec.Name)
	// Connect + cache now if requested (best-effort; status reflects the result).
	if in.Enabled {
		s.connectStorageEnterprise(r.Context(), rec, secret)
		if updated, err := getStorageEnterpriseBackend(r.Context(), s.store.DB(), id); err == nil {
			rec = updated
		}
	}
	created(w, toStorageEnterpriseView(rec))
}

// DeleteStorageEnterpriseBackend drops the live instance and removes the backend.
func (s *Server) DeleteStorageEnterpriseBackend(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	s.deregisterEnterpriseBackend(id)
	if err := deleteStorageEnterpriseBackend(r.Context(), s.store.DB(), id); err != nil {
		if errors.Is(err, authz.ErrNotFound) {
			authz.WriteError(w, r, authz.ErrNotFound)
			return
		}
		authz.WriteError(w, r, err)
		return
	}
	authz.SetAuditTarget(r, "storage_enterprise", id, "")
	noContent(w)
}

// TestStorageEnterpriseBackend materializes a backend from its sealed credential
// and health-checks it WITHOUT persisting anything — the "test connection"
// button on an enrolled backend. Returns the backend's capabilities on success.
func (s *Server) TestStorageEnterpriseBackend(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	rec, err := getStorageEnterpriseBackend(r.Context(), s.store.DB(), id)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	b, err := s.materializeEnterpriseBackend(r.Context(), rec)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := b.Test(ctx); err != nil {
		// A connection failure is 422 (the backend config is the problem), with a
		// sanitized message — secrets never appear in these errors.
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "connection test failed: "+err.Error()))
		return
	}
	authz.SetAuditTarget(r, "storage_enterprise", id, rec.Name)
	ok(w, map[string]any{"ok": true, "capabilities": b.Capabilities()})
}

// ListEnterpriseVolumes returns the volumes/LUNs/datasets provisioned on a backend.
func (s *Server) ListEnterpriseVolumes(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	b, err := s.enterpriseBackendFor(r, id)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	vols, err := b.ListVolumes(ctx)
	if err != nil {
		authz.WriteError(w, r, authz.Errorf(authz.ErrInternal, "list volumes failed: "+err.Error()))
		return
	}
	if vols == nil {
		vols = []storage.EnterpriseVolume{}
	}
	ok(w, vols)
}

// CreateEnterpriseVolume provisions a new volume/LUN/dataset on a backend.
func (s *Server) CreateEnterpriseVolume(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	b, err := s.enterpriseBackendFor(r, id)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	var spec storage.EnterpriseVolumeSpec
	if err := decodeJSON(w, r, &spec); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if strings.TrimSpace(spec.Name) == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "volume name is required"))
		return
	}
	if spec.CapacityGB <= 0 {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "capacityGb must be positive"))
		return
	}
	// Default the pool to the backend's configured pool when the caller omits it.
	if strings.TrimSpace(spec.Pool) == "" {
		if rec, gerr := getStorageEnterpriseBackend(r.Context(), s.store.DB(), id); gerr == nil {
			spec.Pool = rec.Pool
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	vol, err := b.CreateVolume(ctx, spec)
	if err != nil {
		authz.WriteError(w, r, authz.Errorf(authz.ErrInternal, "create volume failed: "+err.Error()))
		return
	}
	authz.SetAuditTarget(r, "storage_enterprise_volume", vol.ID, spec.Name)
	created(w, vol)
}

// DeleteEnterpriseVolume destroys a volume/LUN/dataset on a backend.
func (s *Server) DeleteEnterpriseVolume(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	volumeID := chi.URLParam(r, "volumeId")
	b, err := s.enterpriseBackendFor(r, id)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := b.DeleteVolume(ctx, volumeID); err != nil {
		authz.WriteError(w, r, authz.Errorf(authz.ErrInternal, "delete volume failed: "+err.Error()))
		return
	}
	authz.SetAuditTarget(r, "storage_enterprise_volume", volumeID, "")
	noContent(w)
}

// RegisterStorageEnterpriseRoutes wires the enterprise storage-backend surface.
// The router calls this (mirrors RegisterContainerRoutes / mountHypervisorConnRoutes).
// Reads use storage.enterprise.read; enroll/test use storage.enterprise.create;
// delete uses storage.enterprise.delete; volume mutations use
// storage.enterprise.volume.write — all configure infrastructure access and
// handle sealed credentials, so mutations require AAL2 step-up + audit. Fixed chain.
func (s *Server) RegisterStorageEnterpriseRoutes(pr chi.Router) {
	az := s.authz
	// Reads
	pr.With(az.RequirePermission("storage.enterprise.read", nil)).
		Get("/storage/enterprise", s.ListStorageEnterpriseBackends)
	pr.With(az.RequirePermission("storage.enterprise.read", nil)).
		Get("/storage/enterprise/{id}/volumes", s.ListEnterpriseVolumes)
	// Enroll backend
	pr.With(az.AuditWrap("storage.enterprise.create"), az.RequireAAL, az.RequirePermission("storage.enterprise.create", nil)).
		Post("/storage/enterprise", s.CreateStorageEnterpriseBackend)
	// Delete backend
	pr.With(az.AuditWrap("storage.enterprise.delete"), az.RequireAAL, az.RequirePermission("storage.enterprise.delete", nil)).
		Delete("/storage/enterprise/{id}", s.DeleteStorageEnterpriseBackend)
	// Test connection (reuses create permission: it materializes + handles creds)
	pr.With(az.AuditWrap("storage.enterprise.test"), az.RequireAAL, az.RequirePermission("storage.enterprise.create", nil)).
		Post("/storage/enterprise/{id}/test", s.TestStorageEnterpriseBackend)
	// Volume mutations
	pr.With(az.AuditWrap("storage.enterprise.volume.create"), az.RequireAAL, az.RequirePermission("storage.enterprise.volume.write", nil)).
		Post("/storage/enterprise/{id}/volumes", s.CreateEnterpriseVolume)
	pr.With(az.AuditWrap("storage.enterprise.volume.delete"), az.RequireAAL, az.RequirePermission("storage.enterprise.volume.write", nil)).
		Delete("/storage/enterprise/{id}/volumes/{volumeId}", s.DeleteEnterpriseVolume)
}
