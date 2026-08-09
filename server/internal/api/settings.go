package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gtek-it/castor/server/internal/authz"
	bk "github.com/gtek-it/castor/server/internal/backup"
	"github.com/gtek-it/castor/server/internal/store"
)

// sessionTTLFloorSeconds is the minimum sliding session lifetime accepted on
// write. It mirrors authz.minSessionTTL (300s) and the min enforced by the UI.
const sessionTTLFloorSeconds = 300

// defaultAbsoluteTTLSeconds is the fallback ceiling for the persisted sliding
// TTL when the absolute cap is not configured. It mirrors config.Load's 24h
// default for CASTOR_SESSION_ABSOLUTE_TTL.
const defaultAbsoluteTTLSeconds = 24 * 60 * 60

// defaultSessionTTLSeconds is the fallback shown for session.ttl_seconds when
// neither a persisted override nor a configured CASTOR_SESSION_TTL is available.
// It mirrors config.Load's 12h default.
const defaultSessionTTLSeconds = 12 * 60 * 60

// clampSessionTTLSeconds bounds a requested sliding-session lifetime to
// [sessionTTLFloorSeconds, absolute-cap-seconds]. A non-positive cap falls back
// to the 24h default so the ceiling is always sane.
func clampSessionTTLSeconds(v int, absolute time.Duration) int {
	ceil := int(absolute.Seconds())
	if ceil <= 0 {
		ceil = defaultAbsoluteTTLSeconds
	}
	if v < sessionTTLFloorSeconds {
		v = sessionTTLFloorSeconds
	}
	if v > ceil {
		v = ceil
	}
	return v
}

// GetSettings returns the non-secret instance settings.
func (s *Server) GetSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	all, err := s.store.AllSettings(ctx)
	if err != nil {
		writeMapped(w, r, err)
		return
	}

	// When no session.ttl_seconds override is persisted, surface the effective
	// env-derived sliding TTL (CASTOR_SESSION_TTL) so the UI shows what actually
	// governs rather than a magic literal. The row, once saved, takes precedence.
	ttlDefault := defaultSessionTTLSeconds
	if s.cfg.SessionTTL > 0 {
		ttlDefault = int(s.cfg.SessionTTL.Seconds())
	}

	out := map[string]any{
		"bootstrap.completed":           all[store.SettingBootstrapCompleted] == "true",
		"instance.id":                   all[store.SettingInstanceID],
		store.SettingTOTPRequiredForMut: all[store.SettingTOTPRequiredForMut] == "true",
		"session.ttl_seconds":           parseIntDefault(all[store.SettingSessionTTLSeconds], ttlDefault),
		"security.protected_labels":     parseJSONStringList(all[store.SettingProtectedLabels]),
		// Whether a backup encryption key is installed — never the key itself, and
		// not even the sealed row (all[...] is deliberately not read here). Without
		// it every backup is refused, so the UI needs this to disable "Back up now"
		// with a named reason instead of letting the operator discover it on click.
		"backup.encryption_key_configured": s.backupEng != nil && s.backupEng.EncryptionConfigured(),
	}
	authz.WriteJSON(w, http.StatusOK, out)
}

type updateSettingsRequest struct {
	TOTPRequiredForMutations *bool     `json:"security.totp_required_for_mutations"`
	SessionTTLSeconds        *int      `json:"session.ttl_seconds"`
	ProtectedLabels          *[]string `json:"security.protected_labels"`
}

// UpdateSettings updates the mutable settings subset (perm settings.update).
func (s *Server) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req updateSettingsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	ctx := r.Context()

	// Persist each provided field. A write failure must surface as an error (and
	// be recorded as such in the audit row) rather than be silently swallowed —
	// otherwise the UI shows "saved" and the audit log shows success for a change
	// that never landed.
	if req.TOTPRequiredForMutations != nil {
		if err := s.store.SetSetting(ctx, store.SettingTOTPRequiredForMut, strconv.FormatBool(*req.TOTPRequiredForMutations)); err != nil {
			writeMapped(w, r, err)
			return
		}
	}
	if req.SessionTTLSeconds != nil {
		// Clamp to sane bounds: a floor of 300s (matches authz.minSessionTTL) and a
		// ceiling of the configured absolute cap — a sliding window longer than the
		// hard session lifetime is meaningless and resolveUser would clamp it anyway.
		v := clampSessionTTLSeconds(*req.SessionTTLSeconds, s.cfg.SessionAbsoluteTTL)
		if err := s.store.SetSetting(ctx, store.SettingSessionTTLSeconds, strconv.Itoa(v)); err != nil {
			writeMapped(w, r, err)
			return
		}
	}
	if req.ProtectedLabels != nil {
		b, _ := json.Marshal(*req.ProtectedLabels)
		if err := s.store.SetSetting(ctx, store.SettingProtectedLabels, string(b)); err != nil {
			writeMapped(w, r, err)
			return
		}
	}

	s.GetSettings(w, r)
}

/* ---------------------- backup encryption key (write-only) ---------------------- */

// backupEncryptionKeyInput is the PUT /settings/backup-encryption-key body.
// Exactly one of Key / Generate must be set.
type backupEncryptionKeyInput struct {
	// Key is the AES-256 key in its stored form: 64 hex characters, or base64 of
	// 32 bytes (bk.ParseEncryptionKey decides, so this layer and the engine cannot
	// disagree on the encoding).
	Key string `json:"key"`
	// Generate asks the server to mint a key. It is returned ONCE in the response.
	Generate bool `json:"generate"`
	// ReplaceExisting confirms overwriting an installed key. Required because every
	// EXISTING artifact was encrypted under the current key and nothing re-encrypts
	// them: replacing it makes those backups undecryptable by this server.
	ReplaceExisting bool `json:"replaceExisting"`
}

// SetBackupEncryptionKey installs the AES-256 key the backup engine requires,
// sealed under CASTOR_SECRET_KEY in the settings table.
//
// The key is never returned by any read route, and only ever returned here in the
// "generate" response — once. That is deliberate: a key the operator cannot copy
// into an escrow is a set of backups nobody can decrypt, which is the failure mode
// this whole wave exists to prevent. It also means the response body must be
// treated as a secret; it is already Cache-Control: no-store (every response goes
// through authz.WriteJSON), the route is settings.update + step-up gated, and
// AuditWrap records the action and outcome only — never the body.
func (s *Server) SetBackupEncryptionKey(w http.ResponseWriter, r *http.Request) {
	var in backupEncryptionKeyInput
	if err := decodeJSON(w, r, &in); err != nil {
		authz.WriteError(w, r, err)
		return
	}
	supplied := strings.TrimSpace(in.Key)
	if (supplied != "") == in.Generate {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation,
			`Provide either "key" (64 hex characters, or base64 of 32 bytes) or "generate": true — not both, not neither.`))
		return
	}
	if s.backupEng == nil {
		authz.WriteError(w, r, authz.Errorf(authz.ErrNotConfigured, "The backup engine is not running in this instance."))
		return
	}
	if s.backupEng.EncryptionConfigured() && !in.ReplaceExisting {
		authz.WriteError(w, r, authz.Errorf(authz.ErrConflict,
			"A backup encryption key is already installed. Replacing it does NOT re-encrypt existing "+
				"backups: every artifact already in the storage backend was encrypted under the current "+
				`key and this server will no longer be able to decrypt it. Re-send with "replaceExisting": true to confirm.`))
		return
	}

	generated := ""
	if in.Generate {
		k, err := bk.NewEncryptionKey()
		if err != nil {
			writeMapped(w, r, err)
			return
		}
		generated, supplied = k, k
	}
	// Validate the encoding here so a mistyped key is a 422 naming the expected form.
	// setBackupEncryptionKey validates again before writing (it is the function that
	// must never persist an unusable key), but its parse error is not shaped for the
	// wire, and a 500 for a typo would be a lie about who is at fault.
	if _, err := bk.ParseEncryptionKey(supplied); err != nil {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, authz.SanitizeMessage(err.Error())))
		return
	}
	if err := s.setBackupEncryptionKey(r.Context(), supplied); err != nil {
		// Everything left is a store/seal failure: genuinely internal, logged with
		// the request id by writeMapped rather than blamed on the caller.
		writeMapped(w, r, err)
		return
	}

	out := map[string]any{"configured": true}
	if generated != "" {
		out["key"] = generated
		out["warning"] = "This key is shown once and is never returned again. Store it in your password " +
			"manager or key escrow now: without it the encrypted backup artifacts cannot be decrypted, " +
			"by this server or by anyone else."
	}
	ok(w, out)
}

func parseJSONStringList(s string) []string {
	if s == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}
