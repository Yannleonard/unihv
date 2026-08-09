package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	bk "github.com/gtek-it/castor/server/internal/backup"
	"github.com/gtek-it/castor/server/internal/storage"
	"github.com/gtek-it/castor/server/internal/store"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// backupBackendResolver adapts the storage-backend store + sealed-secret opening
// into the backup engine's BackendResolver: it loads a storage_backends row,
// opens the credential, builds storage.New(...), and returns its ObjectStore.
type backupBackendResolver struct{ s *Server }

func (r backupBackendResolver) ObjectStore(ctx context.Context, backendID string) (storage.ObjectStore, error) {
	rec, err := r.s.store.GetStorageBackend(ctx, backendID)
	if err != nil {
		return nil, err
	}
	secret := ""
	if len(rec.SecretEnc) > 0 {
		if opened, oerr := authz.OpenSecret(r.s.cfg.SecretKey, rec.SecretEnc); oerr == nil {
			secret = string(opened)
		}
	}
	cfg := storage.Config{
		Type: storage.Type(rec.Type), Name: rec.Name, Endpoint: rec.Endpoint, Target: rec.Target,
		Username: rec.Username, Secret: secret, Region: rec.Region, ProviderID: rec.ProviderID,
	}
	if storage.IsSAN(cfg.Type) {
		cfg.LibvirtEndpoint = r.s.libvirtEndpointForProvider(rec.ProviderID)
	}
	be, err := storage.New(cfg)
	if err != nil {
		return nil, err
	}
	os, ok := storage.AsObjectStore(be)
	if !ok {
		return nil, authz.Errorf(authz.ErrValidation, "storage backend type "+rec.Type+" cannot store backup artifacts")
	}
	return os, nil
}

// backupRecorder adapts *store.Store to the backup engine's Recorder, translating
// between the engine's Record and the store's VMBackup row.
type backupRecorder struct{ s *Server }

func (r backupRecorder) RecordBackup(ctx context.Context, b *bk.Record) error {
	disksJSON, _ := json.Marshal(b.Disks)
	return r.s.store.CreateVMBackup(ctx, &store.VMBackup{
		ID: b.ID, VMID: b.VMID, VMName: b.VMName, ProviderID: b.ProviderID,
		BackendID: b.BackendID, PolicyID: b.PolicyID, KeyPrefix: b.KeyPrefix,
		SizeBytes: b.SizeBytes, DiskCount: b.DiskCount, DisksJSON: string(disksJSON),
		GuestOS: b.GuestOS, Firmware: string(b.Firmware), Status: b.Status, CreatedAt: b.CreatedAt,
	})
}

func (r backupRecorder) UpdateBackupResult(ctx context.Context, id, status string, sizeBytes int64, diskCount int, disksJSON, errMsg string) error {
	return r.s.store.UpdateVMBackupResult(ctx, id, status, sizeBytes, diskCount, disksJSON, errMsg)
}

func (r backupRecorder) GetBackupRecord(ctx context.Context, id string) (*bk.Record, error) {
	row, err := r.s.store.GetVMBackup(ctx, id)
	if err != nil {
		return nil, err
	}
	return storeBackupToRecord(row), nil
}

func (r backupRecorder) ListPolicyBackups(ctx context.Context, policyID string) ([]*bk.Record, error) {
	rows, err := r.s.store.ListVMBackupsForPolicy(ctx, policyID)
	if err != nil {
		return nil, err
	}
	out := make([]*bk.Record, 0, len(rows))
	for _, row := range rows {
		out = append(out, storeBackupToRecord(row))
	}
	return out, nil
}

func (r backupRecorder) DeleteBackupRow(ctx context.Context, id string) error {
	return r.s.store.DeleteVMBackup(ctx, id)
}

func (r backupRecorder) UpdatePolicyState(ctx context.Context, id, status, lastErr string, lastRunAt int64) error {
	return r.s.store.UpdateVMBackupPolicyState(ctx, id, status, lastErr, lastRunAt)
}

// storeBackupToRecord maps a persisted VMBackup row to the engine's Record.
func storeBackupToRecord(row *store.VMBackup) *bk.Record {
	var disks []bk.DiskArtifact
	if row.DisksJSON != "" {
		_ = json.Unmarshal([]byte(row.DisksJSON), &disks)
	}
	return &bk.Record{
		ID: row.ID, VMID: row.VMID, VMName: row.VMName, ProviderID: row.ProviderID,
		BackendID: row.BackendID, PolicyID: row.PolicyID, KeyPrefix: row.KeyPrefix,
		SizeBytes: row.SizeBytes, DiskCount: row.DiskCount, Disks: disks,
		GuestOS: row.GuestOS, Firmware: vp.Firmware(row.Firmware), Status: row.Status,
		Error: row.Error, CreatedAt: row.CreatedAt,
	}
}

/* ============================== handlers ============================== */

// runBackupInput is the POST /vm-backups/run body.
type runBackupInput struct {
	ProviderID string `json:"providerId"`
	VMID       string `json:"vmId"`
	BackendID  string `json:"backendId"`
}

// RunVMBackup performs an immediate ad-hoc backup (the "Back up now" action).
func (s *Server) RunVMBackup(w http.ResponseWriter, r *http.Request) {
	var in runBackupInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if strings.TrimSpace(in.ProviderID) == "" || strings.TrimSpace(in.VMID) == "" || strings.TrimSpace(in.BackendID) == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "providerId, vmId and backendId are required"))
		return
	}
	if _, found := s.vreg.Get(in.ProviderID); !found {
		authz.WriteError(w, r, authz.Errorf(authz.ErrNotFound, "Unknown hypervisor: "+authz.SanitizeMessage(in.ProviderID)))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	rec, err := s.backupEng.BackupNow(ctx, bk.BackupRequest{
		ProviderID: in.ProviderID, VMID: in.VMID, BackendID: in.BackendID,
	})
	if err != nil {
		// With no encryption key configured the engine refuses here before taking a
		// snapshot or writing a row (bk.ErrEncryptionKeyMissing): that becomes a 409
		// not_configured naming the setting, not a 422 blaming the caller's payload.
		writeEngineError(w, r, err)
		return
	}
	created(w, rec)
}

// ListVMBackups returns backups (optionally filtered by ?vmId=).
func (s *Server) ListVMBackups(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListVMBackups(r.Context(), r.URL.Query().Get("vmId"))
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	out := make([]*bk.Record, 0, len(rows))
	for _, row := range rows {
		out = append(out, storeBackupToRecord(row))
	}
	ok(w, out)
}

// DeleteVMBackup removes a backup's artifacts + row.
func (s *Server) DeleteVMBackup(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.store.GetVMBackup(r.Context(), id); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := s.backupEng.DeleteBackup(ctx, id); err != nil {
		writeEngineError(w, r, err)
		return
	}
	noContent(w)
}

// VerifyVMBackup re-reads a backup's stored artifact and checks it against the
// SHA-256 digests in its manifest. It is the only code path that proves a backup is
// intact, and until this route existed the engine's VerifyBackup was unreachable
// from outside Go — an integrity check nobody can run is not an integrity check.
//
// The key is deliberately NOT passed: with a nil key the engine verifies the bytes
// AS STORED (length + ciphertext digest), which needs no secret and catches the
// failure this is here for — a truncated or corrupted upload recorded as
// "completed". Proving the installed key still decrypts to the captured image
// (PlainSHA256) is a separate, heavier check and would silently pass on a backup
// taken under a previous key.
//
// Gated by vm.backup (the same permission as run/delete) and audited: it streams
// the whole artifact back out of the storage backend, which is not free.
func (s *Server) VerifyVMBackup(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.store.GetVMBackup(r.Context(), id); err != nil {
		writeMapped(w, r, err)
		return
	}
	// Detached from the request context: a verify of a multi-GB artifact must not be
	// aborted half-way by a browser navigating away, mirroring run/restore.
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Hour)
	defer cancel()
	if err := s.backupEng.VerifyBackup(ctx, id, nil); err != nil {
		// bk.ErrIntegrityMismatch -> 409 with the mismatch named (expected vs actual
		// digest, or "carries no sha256" for a backup written before digests existed).
		writeEngineError(w, r, err)
		return
	}
	ok(w, ActionResult{OK: true})
}

// restoreInput is the POST /vm-backups/{id}/restore body.
type restoreInput struct {
	TargetProviderID string `json:"targetProviderId"`
	TargetHostID     string `json:"targetHostId"`
	TargetName       string `json:"targetName"`
	PowerOn          bool   `json:"powerOn"`
}

// RestoreVMBackup would import a backup as a NEW VM on the target provider. The
// engine REFUSES: no provider exposes a disk-import seam, and the previous code
// created an empty VM and called it a restored one. The refusal reaches the
// operator here as a 422 whose message names the artifact, its size and its SHA-256
// so the image can be recovered by hand (bk.ErrRestoreUnsupported).
func (s *Server) RestoreVMBackup(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in restoreInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if strings.TrimSpace(in.TargetProviderID) == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, "targetProviderId is required"))
		return
	}
	if _, found := s.vreg.Get(in.TargetProviderID); !found {
		authz.WriteError(w, r, authz.Errorf(authz.ErrNotFound, "Unknown target hypervisor: "+authz.SanitizeMessage(in.TargetProviderID)))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	newVMID, err := s.backupEng.Restore(ctx, bk.RestoreRequest{
		BackupID: id, TargetProviderID: in.TargetProviderID, TargetHostID: in.TargetHostID,
		TargetName: in.TargetName, PowerOnAfter: in.PowerOn,
	})
	if err != nil {
		writeEngineError(w, r, err)
		return
	}
	ok(w, map[string]any{"vmId": newVMID})
}

/* --------------------------- backup policies --------------------------- */

// backupPolicyInput is the create-policy body.
type backupPolicyInput struct {
	Name            string `json:"name"`
	ProviderID      string `json:"providerId"`
	VMID            string `json:"vmId"`
	BackendID       string `json:"backendId"`
	IntervalSeconds int    `json:"intervalSeconds"`
	RetentionCount  int    `json:"retentionCount"`
	Enabled         bool   `json:"enabled"`
}

func (in backupPolicyInput) validate() error {
	if strings.TrimSpace(in.Name) == "" {
		return authz.Errorf(authz.ErrValidation, "name is required")
	}
	if strings.TrimSpace(in.ProviderID) == "" || strings.TrimSpace(in.VMID) == "" {
		return authz.Errorf(authz.ErrValidation, "providerId and vmId are required")
	}
	if strings.TrimSpace(in.BackendID) == "" {
		return authz.Errorf(authz.ErrValidation, "backendId is required")
	}
	if in.IntervalSeconds < 0 || in.RetentionCount < 0 {
		return authz.Errorf(authz.ErrValidation, "intervalSeconds and retentionCount must be non-negative")
	}
	return nil
}

func toBackupEnginePolicy(p *store.VMBackupPolicy) bk.Policy {
	return bk.Policy{
		ID: p.ID, Name: p.Name, ProviderID: p.ProviderID, VMID: p.VMID,
		BackendID: p.BackendID, IntervalSeconds: p.IntervalSeconds,
		RetentionCount: p.RetentionCount, Enabled: p.Enabled,
	}
}

// ListVMBackupPolicies returns all scheduled-backup policies.
func (s *Server) ListVMBackupPolicies(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListVMBackupPolicies(r.Context())
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ok(w, rows)
}

// CreateVMBackupPolicy persists a policy and schedules it if enabled.
func (s *Server) CreateVMBackupPolicy(w http.ResponseWriter, r *http.Request) {
	var in backupPolicyInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	if err := in.validate(); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	rec := &store.VMBackupPolicy{
		ID: store.NewUUID(), Name: in.Name, ProviderID: in.ProviderID, VMID: in.VMID,
		BackendID: in.BackendID, IntervalSeconds: in.IntervalSeconds,
		RetentionCount: in.RetentionCount, Enabled: in.Enabled, Status: "idle",
	}
	if err := s.store.CreateVMBackupPolicy(r.Context(), rec); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	s.backupEng.Upsert(toBackupEnginePolicy(rec))
	created(w, rec)
}

// RunVMBackupPolicy triggers a policy's backup immediately (+ retention prune).
func (s *Server) RunVMBackupPolicy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	p, err := s.store.GetVMBackupPolicy(r.Context(), id)
	if err != nil {
		authz.WriteError(w, r, err)
		return
	}
	// Ensure the engine knows the policy (after a restart).
	s.backupEng.Upsert(toBackupEnginePolicy(p))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	if err := s.backupEng.RunPolicyNow(ctx, id); err != nil {
		writeEngineError(w, r, err)
		return
	}
	ok(w, ActionResult{OK: true})
}

// DeleteVMBackupPolicy removes a policy from the engine + store.
func (s *Server) DeleteVMBackupPolicy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	s.backupEng.Remove(id)
	if err := s.store.DeleteVMBackupPolicy(r.Context(), id); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	noContent(w)
}

/* ---------------------- backup encryption key (sealed) ---------------------- */

// The backup engine will not run a backup without an AES-256 key: it refuses
// rather than pushing a plaintext qcow2 to S3/Azure/NFS (bk.ErrEncryptionKeyMissing).
// The key lives in the settings table under bk.SettingBackupEncryptionKey, SEALED
// under CASTOR_SECRET_KEY exactly like the LDAP bind password, the OIDC client
// secret and every storage-backend credential (authz.SealSecret / OpenSecret).
//
// One difference from those: the settings table's value column is TEXT while
// SealSecret returns binary, so the sealed blob is stored base64-encoded. What is
// sealed is the key in its OPERATOR-FACING encoding (64 hex characters), so what
// comes back out of the store is byte-for-byte what the operator escrowed.
//
// Nothing seeds a value. An auto-generated key nobody wrote down is a backup
// nobody can restore, so the honest default is "backups are refused until an
// operator installs a key and keeps a copy of it".

// loadBackupEncryptionKey installs the persisted key into the engine. An absent or
// empty row is NOT an error — it is the "not configured yet" state, and the caller
// tells them apart with bk.Engine.EncryptionConfigured.
func (s *Server) loadBackupEncryptionKey(ctx context.Context) error {
	raw, err := s.store.GetSetting(ctx, bk.SettingBackupEncryptionKey)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	sealed, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if derr != nil {
		return fmt.Errorf("setting %q is not base64-encoded sealed data: %w", bk.SettingBackupEncryptionKey, derr)
	}
	plain, oerr := authz.OpenSecret(s.cfg.SecretKey, sealed)
	if oerr != nil {
		// Almost always CASTOR_SECRET_KEY changed since the key was stored. Say so:
		// the row is intact and re-sealing it under the current secret is the fix,
		// but the ORIGINAL key value is needed for that and it is not recoverable
		// from here — which also means the existing backup artifacts are not.
		return fmt.Errorf("cannot unseal setting %q (has CASTOR_SECRET_KEY changed?): %w", bk.SettingBackupEncryptionKey, oerr)
	}
	key, perr := bk.ParseEncryptionKey(string(plain))
	if perr != nil {
		return perr
	}
	return s.backupEng.SetEncryptionKey(key)
}

// setBackupEncryptionKey validates, seals, persists and installs a key. Validation
// happens BEFORE the write so a mistyped key cannot replace a working one, and the
// engine is updated last so a failed persist never leaves the process running with
// a key the next restart will not have.
func (s *Server) setBackupEncryptionKey(ctx context.Context, encoded string) error {
	key, err := bk.ParseEncryptionKey(encoded)
	if err != nil {
		return err
	}
	sealed, serr := authz.SealSecret(s.cfg.SecretKey, []byte(strings.TrimSpace(encoded)))
	if serr != nil {
		return fmt.Errorf("sealing %q: %w", bk.SettingBackupEncryptionKey, serr)
	}
	if err := s.store.SetSetting(ctx, bk.SettingBackupEncryptionKey,
		base64.StdEncoding.EncodeToString(sealed)); err != nil {
		return err
	}
	return s.backupEng.SetEncryptionKey(key)
}

// LoadVMBackupPolicies installs the backup encryption key, starts the backup engine
// and resumes enabled policies. Called once at startup AFTER hypervisor connections
// load (so providers exist). Mirrors LoadReplicationPolicies.
//
// The key is installed FIRST: a scheduled policy that fires before it is in place
// would be refused, and "your nightly backup failed once at boot" is a support
// ticket nobody should have to file. Both failure modes are logged loudly, because
// the alternative — discovering during an incident that no backup ever ran — is the
// exact outcome this wave exists to prevent.
func (s *Server) LoadVMBackupPolicies(ctx context.Context) {
	if err := s.loadBackupEncryptionKey(ctx); err != nil {
		log.Printf("castor: backup encryption key NOT installed (%s): %v — every backup will be refused until this is fixed",
			bk.SettingBackupEncryptionKey, err)
	} else if !s.backupEng.EncryptionConfigured() {
		log.Printf("castor: no backup encryption key configured (%s): scheduled and ad-hoc backups will be REFUSED rather than written in plaintext; install one with PUT /api/v1/settings/backup-encryption-key",
			bk.SettingBackupEncryptionKey)
	}
	s.backupEng.Start()
	rows, err := s.store.ListVMBackupPolicies(ctx)
	if err != nil {
		return
	}
	for _, p := range rows {
		s.backupEng.Upsert(toBackupEnginePolicy(p))
	}
}

// mountVMBackupRoutes wires the scheduled-VM-backup surface. Reads use vm.backup;
// run/verify/delete/policy-CRUD use vm.backup; restore is the most sensitive verb
// and uses vm.backup.restore (admin-grade). Mutations follow the fixed chain
// AuditWrap (OUTERMOST) -> RequireAAL -> RequirePermission -> handler so a denied
// mutation still records exactly one audit row. Global-scoped (a backup spans a
// provider + a storage backend).
//
// Verify is a POST although it changes nothing: it re-downloads the entire
// artifact from the storage backend, which is an expensive, audit-worthy action
// rather than a cacheable read.
func (s *Server) mountVMBackupRoutes(pr chi.Router) {
	az := s.authz

	pr.With(az.RequirePermission("vm.backup", nil)).Get("/vm-backups", s.ListVMBackups)
	pr.With(az.AuditWrap("vm.backup.run"), az.RequireAAL, az.RequirePermission("vm.backup", nil)).
		Post("/vm-backups/run", s.RunVMBackup)
	pr.With(az.AuditWrap("vm.backup.verify"), az.RequireAAL, az.RequirePermission("vm.backup", nil)).
		Post("/vm-backups/{id}/verify", s.VerifyVMBackup)
	pr.With(az.AuditWrap("vm.backup.delete"), az.RequireAAL, az.RequirePermission("vm.backup", nil)).
		Delete("/vm-backups/{id}", s.DeleteVMBackup)
	pr.With(az.AuditWrap("vm.backup.restore"), az.RequireAAL, az.RequirePermission("vm.backup.restore", nil)).
		Post("/vm-backups/{id}/restore", s.RestoreVMBackup)

	pr.With(az.RequirePermission("vm.backup", nil)).Get("/vm-backup-policies", s.ListVMBackupPolicies)
	pr.With(az.AuditWrap("vm.backup.policy.create"), az.RequireAAL, az.RequirePermission("vm.backup", nil)).
		Post("/vm-backup-policies", s.CreateVMBackupPolicy)
	pr.With(az.AuditWrap("vm.backup.policy.run"), az.RequireAAL, az.RequirePermission("vm.backup", nil)).
		Post("/vm-backup-policies/{id}/run", s.RunVMBackupPolicy)
	pr.With(az.AuditWrap("vm.backup.policy.delete"), az.RequireAAL, az.RequirePermission("vm.backup", nil)).
		Delete("/vm-backup-policies/{id}", s.DeleteVMBackupPolicy)
}
