package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gtek-it/castor/server/internal/authz"
	bk "github.com/gtek-it/castor/server/internal/backup"
	"github.com/gtek-it/castor/server/internal/migrate"
	"github.com/gtek-it/castor/server/internal/replication"
)

// TestEngineErrorStatuses pins the status each engine refusal reaches the operator
// with. Before this wave all five came out of the handlers as
// 422 "validation_failed" with whatever text the engine happened to produce, or —
// once the handlers started using the shared mapper — as a generic
// 500 "An internal error occurred.", which is the one answer that hides the reason.
func TestEngineErrorStatuses(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantText   string // substring that must survive into the message
	}{
		{
			name:       "refused V2V names the target provider",
			err:        fmt.Errorf("%w (v2v refused: target provider \"hv-1\" (hyperv) has no disk-import path)", migrate.ErrNoImportSeam),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "validation_failed",
			wantText:   `target provider "hv-1" (hyperv) has no disk-import path`,
		},
		{
			name:       "refused restore names the artifact",
			err:        fmt.Errorf("%w: artifact \"vm/vm-1/1700000000-abc/disk-0.qcow2\" is on backend \"s3\"", bk.ErrRestoreUnsupported),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "validation_failed",
			wantText:   `vm/vm-1/1700000000-abc/disk-0.qcow2`,
		},
		{
			name:       "replication cycle that moved nothing",
			err:        fmt.Errorf("%w: cycle accounted for 0 bytes", replication.ErrNoDataTransferred),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "validation_failed",
			wantText:   "0 bytes",
		},
		{
			name:       "missing encryption key is a configuration answer, not a payload one",
			err:        fmt.Errorf("%w: set the %q setting", bk.ErrEncryptionKeyMissing, bk.SettingBackupEncryptionKey),
			wantStatus: http.StatusConflict,
			wantCode:   "not_configured",
			wantText:   bk.SettingBackupEncryptionKey,
		},
		{
			name:       "corrupted artifact is a conflict with the stored object",
			err:        fmt.Errorf("%w: artifact %q sha256 is deadbeef, manifest records cafebabe", bk.ErrIntegrityMismatch, "disk-0.qcow2"),
			wantStatus: http.StatusConflict,
			wantCode:   "conflict",
			wantText:   "manifest records cafebabe",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ae := engineError(tc.err)
			if ae == nil {
				t.Fatalf("engineError returned nil for %v", tc.err)
			}
			if ae.Status != tc.wantStatus || ae.Code != tc.wantCode {
				t.Errorf("got %d %s, want %d %s", ae.Status, ae.Code, tc.wantStatus, tc.wantCode)
			}
			if !strings.Contains(ae.Message, tc.wantText) {
				t.Errorf("message %q lost %q — the reason is the whole point of the refusal", ae.Message, tc.wantText)
			}
			// mapError must route to the same answer: writeMapped and every handler
			// that already used it inherit the mapping for free.
			m, isAPIErr := mapError(tc.err).(*authz.APIError)
			if !isAPIErr || m.Status != tc.wantStatus || m.Code != tc.wantCode {
				t.Errorf("mapError disagreed with engineError: %v", mapError(tc.err))
			}
		})
	}
	if ae := engineError(errors.New("libvirt: connection reset by peer")); ae != nil {
		t.Errorf("engineError classified an unrelated error as %v; it must return nil so the caller keeps looking", ae)
	}
}

// TestWriteEngineErrorKeepsUnknownCauseVisible proves the fallback does not invent
// a status. An error the mapper does not recognise stays a 500 — we do not know
// what failed — but the engine's own sentence still reaches the operator instead of
// "An internal error occurred.", which is what made every backup failure look
// identical.
func TestWriteEngineErrorKeepsUnknownCauseVisible(t *testing.T) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/vm-backups/run", nil)
	writeEngineError(rec, r, errors.New("backup: upload artifact: dial tcp 10.0.0.9:9000: connect: no route to host"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "no route to host") {
		t.Errorf("body %q dropped the cause", rec.Body.String())
	}
}

// TestV2VStartRefusesBeforeQueueingAJob is the API half of the plan's acceptance
// criterion: "Une V2V vers un provider sans seam d'import retourne 422 avec un
// message nommant le provider, et AUCUNE VM n'est creee sur la cible".
//
// It used to answer 201 Created with a job id and let the job fail out of sight;
// the operator was told the migration had started.
func TestV2VStartRefusesBeforeQueueingAJob(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)

	body := map[string]any{"sourceProviderId": "test-kvm", "sourceVmId": "vm-1", "targetProviderId": "test-kvm"}
	rec := e.do(t, http.MethodPost, "/api/v1/v2v/migrate", body, cookies, csrf)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("v2v migrate = %d %s, want 422", rec.Code, rec.Body.String())
	}
	msg, _ := decodeBody(t, rec)["error"].(map[string]any)
	text, _ := msg["message"].(string)
	if !strings.Contains(text, "test-kvm") || !strings.Contains(text, "disk-import") {
		t.Errorf("refusal %q must name the target provider and the missing import path", text)
	}

	// No job was queued: the refusal is synchronous, not a job that fails later.
	rec = e.do(t, http.MethodGet, "/api/v1/v2v/jobs", nil, cookies, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("v2v jobs = %d", rec.Code)
	}
	if b := strings.TrimSpace(rec.Body.String()); b != "[]" && b != "null" {
		t.Errorf("a refused migration left a job behind: %s", b)
	}
}

// TestV2VUnknownProviderIs404 covers the other half of the same handler: pointing
// at a hypervisor this server does not have is a 404 naming the side that is
// missing, not the 500 the engine's plain error would have produced.
func TestV2VUnknownProviderIs404(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	rec := e.do(t, http.MethodPost, "/api/v1/v2v/migrate",
		map[string]any{"sourceProviderId": "test-kvm", "sourceVmId": "vm-1", "targetProviderId": "ghost"},
		cookies, csrf)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown target = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "ghost") {
		t.Errorf("404 must name the unknown provider: %s", rec.Body.String())
	}
}

// TestBackupWithoutEncryptionKeyIs409NotConfigured proves the operator is told
// WHICH setting is missing. The engine refuses before taking a snapshot or writing
// a row, and a 422 "The request payload is invalid" would have sent them looking at
// their request instead of at Settings.
func TestBackupWithoutEncryptionKeyIs409NotConfigured(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	rec := e.do(t, http.MethodPost, "/api/v1/vm-backups/run",
		map[string]any{"providerId": "test-kvm", "vmId": "vm-1", "backendId": "any-backend"}, cookies, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("backup run = %d %s, want 409", rec.Code, rec.Body.String())
	}
	errObj, _ := decodeBody(t, rec)["error"].(map[string]any)
	if errObj["code"] != "not_configured" {
		t.Errorf("code = %v, want not_configured", errObj["code"])
	}
	if text, _ := errObj["message"].(string); !strings.Contains(text, bk.SettingBackupEncryptionKey) {
		t.Errorf("refusal %q must name the missing setting", text)
	}
}

// TestBackupEncryptionKeyLifecycle covers the configuration surface the backup
// engine needs: generate -> sealed at rest -> installed -> reported by GET
// /settings -> protected against a silent replacement.
func TestBackupEncryptionKeyLifecycle(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	ctx := context.Background()

	if e.srv.backupEng.EncryptionConfigured() {
		t.Fatal("a key must not be seeded: an auto-generated key nobody escrowed is a backup nobody can restore")
	}

	// Generate: the key is returned ONCE so it can be escrowed.
	rec := e.do(t, http.MethodPut, "/api/v1/settings/backup-encryption-key",
		map[string]any{"generate": true}, cookies, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("generate = %d %s", rec.Code, rec.Body.String())
	}
	out := decodeBody(t, rec)
	key, _ := out["key"].(string)
	if len(key) != 64 {
		t.Fatalf("generated key = %q, want 64 hex characters", key)
	}
	if out["configured"] != true {
		t.Errorf("configured = %v, want true", out["configured"])
	}
	if !e.srv.backupEng.EncryptionConfigured() {
		t.Error("the engine did not receive the generated key, so every backup would still be refused")
	}

	// At rest the row is SEALED under CASTOR_SECRET_KEY, never the raw key.
	stored, err := e.st.GetSetting(ctx, bk.SettingBackupEncryptionKey)
	if err != nil {
		t.Fatalf("GetSetting: %v", err)
	}
	if strings.Contains(stored, key) {
		t.Fatal("the key is stored in clear in the settings table")
	}
	sealed, derr := base64.StdEncoding.DecodeString(stored)
	if derr != nil {
		t.Fatalf("stored value is not base64: %v", derr)
	}
	opened, oerr := authz.OpenSecret(e.srv.cfg.SecretKey, sealed)
	if oerr != nil {
		t.Fatalf("stored value does not unseal under the configured secret: %v", oerr)
	}
	if string(opened) != key {
		t.Errorf("unsealed %q, want the key that was handed to the operator", string(opened))
	}

	// GET /settings reports the state (never the value) so the UI can gate.
	rec = e.do(t, http.MethodGet, "/api/v1/settings", nil, cookies, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get settings = %d", rec.Code)
	}
	settings := decodeBody(t, rec)
	if settings["backup.encryption_key_configured"] != true {
		t.Errorf("settings does not report the installed key: %+v", settings)
	}
	if strings.Contains(rec.Body.String(), key) {
		t.Error("GET /settings leaked the backup encryption key")
	}

	// Replacing an installed key is refused unless confirmed: nothing re-encrypts
	// the artifacts already in the backend.
	rec = e.do(t, http.MethodPut, "/api/v1/settings/backup-encryption-key",
		map[string]any{"generate": true}, cookies, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("silent replacement = %d %s, want 409", rec.Code, rec.Body.String())
	}

	// A mistyped key is the caller's problem (422) and must not touch the row.
	rec = e.do(t, http.MethodPut, "/api/v1/settings/backup-encryption-key",
		map[string]any{"key": "not-a-key", "replaceExisting": true}, cookies, csrf)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad key = %d %s, want 422", rec.Code, rec.Body.String())
	}
	if after, _ := e.st.GetSetting(ctx, bk.SettingBackupEncryptionKey); after != stored {
		t.Error("a rejected key overwrote the working one")
	}

	// With a key installed, the backup refusal is no longer about configuration.
	rec = e.do(t, http.MethodPost, "/api/v1/vm-backups/run",
		map[string]any{"providerId": "test-kvm", "vmId": "vm-1", "backendId": "any-backend"}, cookies, csrf)
	if errObj, _ := decodeBody(t, rec)["error"].(map[string]any); errObj["code"] == "not_configured" {
		t.Errorf("backup still reports a missing key after one was installed: %s", rec.Body.String())
	}
}

// TestLoadBackupEncryptionKeyReinstallsAcrossRestart proves the boot path actually
// installs the persisted key — the wiring whose absence meant every backup would
// have been refused forever even after an operator configured one.
func TestLoadBackupEncryptionKeyReinstallsAcrossRestart(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	key, err := bk.NewEncryptionKey()
	if err != nil {
		t.Fatalf("NewEncryptionKey: %v", err)
	}
	if err := e.srv.setBackupEncryptionKey(ctx, key); err != nil {
		t.Fatalf("setBackupEncryptionKey: %v", err)
	}
	// Simulate a restart by clearing the installed key: the sealed row survives in
	// the store, the engine's in-memory copy does not.
	if err := e.srv.backupEng.SetEncryptionKey(nil); err != nil {
		t.Fatalf("clear key: %v", err)
	}
	if e.srv.backupEng.EncryptionConfigured() {
		t.Fatal("key not cleared; the rest of this test would prove nothing")
	}
	if err := e.srv.loadBackupEncryptionKey(ctx); err != nil {
		t.Fatalf("loadBackupEncryptionKey: %v", err)
	}
	if !e.srv.backupEng.EncryptionConfigured() {
		t.Error("the persisted key was not re-installed at boot")
	}

	// An absent row is the "not configured yet" state, not an error.
	e2 := newTestEnv(t)
	if err := e2.srv.loadBackupEncryptionKey(ctx); err != nil {
		t.Errorf("loading an unconfigured key returned %v; absence is not a failure", err)
	}
	if e2.srv.backupEng.EncryptionConfigured() {
		t.Error("an unconfigured instance reports a key")
	}
}
