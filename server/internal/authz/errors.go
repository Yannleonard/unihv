package authz

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
)

// APIError is one machine-readable error in the shared envelope. Every non-2xx
// API response uses this single shape:
//
//	{"error":{"code":"<machine_code>","message":"<human>","requestId":"<id>"}}
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Status is the HTTP status to emit; not serialized inside the envelope.
	Status int `json:"-"`
	// Extra carries optional top-level fields merged into the response body
	// (e.g. {"upgrade":"ws"} on a 426). Not part of the error object itself.
	Extra map[string]any `json:"-"`
}

// Error implements the error interface.
func (e *APIError) Error() string { return e.Code + ": " + e.Message }

// newErr builds an APIError.
func newErr(status int, code, msg string) *APIError {
	return &APIError{Code: code, Message: msg, Status: status}
}

// Canonical errors (locked codes/statuses from the REST contract).
var (
	ErrBootstrapRequired = newErr(http.StatusConflict, "bootstrap_required", "Castor has not been initialized yet.")
	ErrUnauthenticated   = newErr(http.StatusUnauthorized, "unauthenticated", "Authentication required.")
	ErrAALRequired       = newErr(http.StatusForbidden, "aal_required", "Two-factor verification required for this action.")
	ErrForbidden         = newErr(http.StatusForbidden, "forbidden", "You do not have permission to perform this action.")
	ErrCSRFFailed        = newErr(http.StatusForbidden, "csrf_failed", "CSRF validation failed.")
	ErrNotFound          = newErr(http.StatusNotFound, "not_found", "The requested resource was not found.")
	ErrMethodNotAllowed  = newErr(http.StatusMethodNotAllowed, "method_not_allowed", "This operation is not supported by the target orchestrator.")
	ErrProtected         = newErr(http.StatusConflict, "protected_resource", "This resource is protected and cannot be modified.")
	ErrConflict          = newErr(http.StatusConflict, "conflict", "The request conflicts with the current state.")
	ErrValidation        = newErr(http.StatusUnprocessableEntity, "validation_failed", "The request payload is invalid.")
	ErrRateLimited       = newErr(http.StatusTooManyRequests, "rate_limited", "Too many requests. Please slow down.")
	ErrInternal          = newErr(http.StatusInternalServerError, "internal", "An internal error occurred.")
	ErrAccountLocked     = newErr(http.StatusForbidden, "account_locked", "This account is temporarily locked. Try again later.")
	// ErrUnavailable is a 503: a backend Castor depends on (a disconnected
	// Hyper-V agent, an unreachable hypervisor) is not available, so the request
	// was not attempted. It is deliberately NOT ErrInternal — nothing is broken
	// inside Castor and "try again once the backend is back" is the true advice,
	// which a 500 "An internal error occurred." actively hides.
	ErrUnavailable = newErr(http.StatusServiceUnavailable, "unavailable", "The backend for this resource is currently unavailable.")
	// ErrNotConfigured is a 409: the request was well formed and permitted, but a
	// REQUIRED server-side setting is missing, so the operation was refused instead
	// of being performed in a degraded, unsafe way. Its first user is the backup
	// encryption key (backup.SettingBackupEncryptionKey): with no key installed the
	// backup engine refuses rather than pushing a plaintext disk image to
	// S3/Azure/NFS.
	//
	// It is deliberately NOT ErrValidation: no change to the request body fixes it,
	// and answering "The request payload is invalid" when the true answer is
	// "install a key in Settings" sends the operator to the wrong place. It is not a
	// 500 either — nothing is broken, the server is simply not set up yet — and not
	// a 503, which would promise that waiting helps.
	ErrNotConfigured = newErr(http.StatusConflict, "not_configured", "A required server setting is missing; the operation was refused rather than performed unsafely.")
)

// Errorf returns a copy of a canonical error with a custom message.
func Errorf(base *APIError, msg string) *APIError {
	cp := *base
	cp.Message = msg
	return &cp
}

// WithExtra returns a copy of an error carrying extra top-level body fields.
func WithExtra(base *APIError, extra map[string]any) *APIError {
	cp := *base
	cp.Extra = extra
	return &cp
}

// maxErrorMessageLen bounds a message that came from outside this process before
// it reaches an HTTP body or a log line.
const maxErrorMessageLen = 400

// SanitizeMessage makes a message produced OUTSIDE this process (a hypervisor
// API, the Windows Hyper-V agent, libvirt/govmomi/XAPI) safe to put in a response
// body or a log line, without flattening it into uselessness:
//
//   - control characters (CR/LF/tab/NUL) collapse into single spaces, so a
//     multi-line or hostile message cannot forge a second log line;
//   - a key=value pair whose key looks secret (password=, token=, api_key=…, per
//     IsSecretKey) keeps its key and loses its value;
//   - the result is trimmed and truncated to maxErrorMessageLen runes.
//
// It deliberately does NOT strip host paths or object names: "Source VHDX not
// found: D:\VMs\web01.vhdx" is precisely what the operator needs to fix the
// problem, it names an object on the operator's own hypervisor, and it is only
// ever returned to an authenticated caller who already passed the RBAC check for
// that provider. Castor's own filesystem layout never travels this path — server
// paths appear in store/config errors, which stay unmapped and are logged only.
func SanitizeMessage(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		if r == ' ' {
			if lastSpace {
				continue
			}
			lastSpace = true
		} else {
			lastSpace = false
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return ""
	}
	fields := strings.Split(out, " ")
	for i, f := range fields {
		if k, _, found := strings.Cut(f, "="); found && k != "" && IsSecretKey(k) {
			fields[i] = k + "=" + redactSentinel
		}
	}
	out = strings.Join(fields, " ")
	if runes := []rune(out); len(runes) > maxErrorMessageLen {
		out = string(runes[:maxErrorMessageLen]) + "…"
	}
	return out
}

// WriteError writes any error as the shared JSON envelope.
//
// An error that is not (and does not wrap) an *APIError never reached a mapper:
// its detail is not leaked to the client, but it IS logged against the request id
// so an operator can correlate the generic 500 the customer saw with the real
// cause. Mapped 5xx are logged too (except the self-explanatory 503
// "unavailable"). Without this, a mapping gap is invisible: every unmapped
// failure in the product looked identical from both ends of the wire.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	reqID := RequestIDFromContext(r.Context())

	var ae *APIError
	if !errors.As(err, &ae) || ae == nil {
		// Not (and does not wrap) a usable APIError: the error never reached a
		// mapper. Log the true cause, answer generically.
		logServerError(r, reqID, 0, "unmapped", err)
		ae = ErrInternal
	} else if ae.Status >= http.StatusInternalServerError && ae.Code != ErrUnavailable.Code {
		// 5xx are logged, except "unavailable": that answer already states the
		// whole truth to the client, and a UI polling an offline backend would
		// otherwise flood the log with a line that teaches nothing.
		logServerError(r, reqID, ae.Status, ae.Code, err)
	}

	body := map[string]any{
		"error": map[string]any{
			"code":      ae.Code,
			"message":   ae.Message,
			"requestId": reqID,
		},
	}
	for k, v := range ae.Extra {
		body[k] = v
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(ae.Status)
	_ = json.NewEncoder(w).Encode(body)
}

// logServerError records the true cause of a server-side failure next to the
// request id the client was given, so "requestId: 7f3a…" in a support ticket can
// be turned into the actual error. status 0 means the error never got mapped.
// The URL path is logged (it identifies the resource) but not the query string or
// any body, and the error text goes through SanitizeMessage.
func logServerError(r *http.Request, reqID string, status int, code string, err error) {
	var text string
	switch e := err.(type) {
	case nil:
		return
	case *APIError:
		if e == nil {
			// A typed-nil *APIError reached WriteError; calling Error() on it
			// would panic inside the error path itself. Record the caller bug.
			text = "<nil *APIError>"
		} else {
			text = SanitizeMessage(e.Error())
		}
	default:
		text = SanitizeMessage(err.Error())
	}
	log.Printf("castor: api error requestId=%s method=%s path=%s status=%d code=%s err=%s",
		reqID, r.Method, r.URL.Path, status, code, text)
}

// WriteJSON writes v as a JSON response with the given status and no-store.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}
