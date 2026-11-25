package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"syscall"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// Machine codes for hypervisor-side failures. They are NOT one of the vprovider
// sentinels: the request was valid, the hypervisor (or the path to it) failed.
const (
	// codeHypervisorUnreachable: network / timeout / connection-lost (HTTP 503).
	codeHypervisorUnreachable = "hypervisor_unreachable"
	// codeHypervisorError: the hypervisor answered with a failure (HTTP 502).
	codeHypervisorError = "hypervisor_error"
)

// maxHVMessageLen caps a hypervisor message relayed to the client / stored as
// lastError (libvirt and WMI can return very long multi-line texts).
const maxHVMessageLen = 400

var (
	// scheme://user:pass@host -> scheme://host (the whole userinfo is dropped).
	reURLUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/\s@"']*@`)
	// password=..., "secret": "...", token: ... -> key kept, value redacted.
	reKVSecret = regexp.MustCompile(`(?i)\b(password|passwd|passphrase|pwd|secret|token|api[_-]?key|session[_-]?id)\b("?\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&)]+)`)
	reSpaces   = regexp.MustCompile(`\s+`)
)

// sanitizeHVMessage makes a hypervisor/provider error text safe to hand to an
// API client or to persist: URL userinfo is stripped, key=value secrets are
// redacted, every literal occurrence of the given known secrets is removed,
// whitespace is collapsed and the result is length-capped. Hypervisor messages
// (libvirt, XAPI, WMI) are operational text the admin needs, so the rest of the
// message is kept verbatim.
func sanitizeHVMessage(msg string, secrets ...string) string {
	for _, sec := range secrets {
		// Very short "secrets" would shred ordinary words; anything that short is
		// not a credential worth protecting by substring replacement.
		if len(sec) >= 4 {
			msg = strings.ReplaceAll(msg, sec, "[redacted]")
		}
	}
	msg = reURLUserinfo.ReplaceAllString(msg, "$1")
	msg = reKVSecret.ReplaceAllString(msg, "$1$2[redacted]")
	msg = strings.TrimSpace(reSpaces.ReplaceAllString(msg, " "))
	if len(msg) > maxHVMessageLen {
		msg = strings.ToValidUTF8(msg[:maxHVMessageLen], "") + "..."
	}
	return msg
}

// unreachableHints are substrings of errors that mean "could not talk to the
// hypervisor" when the error chain carries no typed network error (WMI/COM and
// some RPC layers only return text).
var unreachableHints = []string{
	"connection refused", "actively refused", "no such host", "i/o timeout",
	"connection reset", "broken pipe", "network is unreachable", "no route to host",
	"connectex", "timed out", "timeout", "rpc server is unavailable",
	"use of closed network connection", "tls handshake", "connection closed",
	"connection lost", "not connected", "unexpected eof",
}

// isHypervisorUnreachable reports whether err is a transport-level failure
// (network, DNS, timeout, dropped connection) rather than an answer from the
// hypervisor.
func isHypervisorUnreachable(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range []error{
		context.DeadlineExceeded, context.Canceled, os.ErrDeadlineExceeded, net.ErrClosed,
		io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe,
		syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EHOSTUNREACH,
		syscall.ENETUNREACH, syscall.ETIMEDOUT, syscall.EPIPE,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, h := range unreachableHints {
		if strings.Contains(low, h) {
			return true
		}
	}
	return false
}

// providerReason extracts the provider's own explanation from an error wrapping
// a vprovider sentinel: the sentinel's fixed text is removed and what remains
// (sanitized) is the reason. "" when the error is the bare sentinel.
func providerReason(err, sentinel error) string {
	msg := strings.ReplaceAll(err.Error(), sentinel.Error(), "")
	msg = strings.Trim(strings.TrimSpace(msg), ":")
	msg = strings.TrimSpace(strings.ReplaceAll(msg, ": :", ":"))
	return sanitizeHVMessage(msg)
}

// vmProviderError maps a vprovider error to the canonical API error
// (ADR-UNIHV-002 §"uniform errors"):
//
//	vprovider.ErrUnsupported -> 405 method_not_allowed (provider reason kept)
//	vprovider.ErrNotFound    -> 404 not_found
//	vprovider.ErrConflict    -> 409 conflict (provider reason kept)
//	vprovider.ErrInvalidSpec -> 422 validation_failed (provider reason kept)
//	network / timeout        -> 503 hypervisor_unreachable
//	any other provider error -> 502 hypervisor_error
//	(*authz.APIError)        -> passed through verbatim
//
// The two hypervisor_* messages relay the hypervisor's own text after
// sanitizeHVMessage (no URL userinfo, no key=value secrets).
func vmProviderError(err error) error {
	if err == nil {
		return nil
	}
	var ae *authz.APIError
	if errors.As(err, &ae) {
		return ae
	}
	switch {
	case errors.Is(err, vprovider.ErrUnsupported):
		if reason := providerReason(err, vprovider.ErrUnsupported); reason != "" {
			return authz.Errorf(authz.ErrMethodNotAllowed, "Not supported by this hypervisor: "+reason)
		}
		return authz.ErrMethodNotAllowed
	case errors.Is(err, vprovider.ErrNotFound):
		return authz.ErrNotFound
	case errors.Is(err, vprovider.ErrConflict):
		if reason := providerReason(err, vprovider.ErrConflict); reason != "" {
			return authz.Errorf(authz.ErrConflict, "Conflict with the current state: "+reason)
		}
		return authz.ErrConflict
	case errors.Is(err, vprovider.ErrInvalidSpec):
		if reason := providerReason(err, vprovider.ErrInvalidSpec); reason != "" {
			return authz.Errorf(authz.ErrValidation, "Invalid specification for this hypervisor: "+reason)
		}
		return authz.Errorf(authz.ErrValidation, "Invalid specification for this hypervisor.")
	case isHypervisorUnreachable(err):
		return &authz.APIError{
			Code:    codeHypervisorUnreachable,
			Message: "Hypervisor unreachable: " + sanitizeHVMessage(err.Error()),
			Status:  http.StatusServiceUnavailable,
		}
	default:
		return &authz.APIError{
			Code:    codeHypervisorError,
			Message: "Hypervisor error: " + sanitizeHVMessage(err.Error()),
			Status:  http.StatusBadGateway,
		}
	}
}

// writeVMError writes a provider error through vmProviderError. Hypervisor-side
// failures (502/503) are also logged server-side with the request id — the
// client gets the sanitized text, the log keeps the correlation.
func writeVMError(w http.ResponseWriter, r *http.Request, err error) {
	mapped := vmProviderError(err)
	var ae *authz.APIError
	if errors.As(mapped, &ae) && (ae.Code == codeHypervisorError || ae.Code == codeHypervisorUnreachable) {
		log.Printf("api: %s (request %s) %s %s: %s", ae.Code,
			authz.RequestIDFromContext(r.Context()), r.Method, r.URL.Path, sanitizeHVMessage(err.Error()))
	}
	authz.WriteError(w, r, mapped)
}

// vmReadUnavailable reports whether a provider error on a READ endpoint means
// "this information does not exist for this VM/hypervisor right now" (capability
// absent, VM in a state where the data cannot exist) rather than a failure. The
// honest answer to such a read is 200 with an empty body flagged unavailable —
// never fabricated data, never a 4xx for a legitimate question. reason is the
// provider's explanation (sanitized), with a generic fallback.
func vmReadUnavailable(err error) (reason string, unavailable bool) {
	for _, c := range []struct {
		sentinel error
		fallback string
	}{
		{vprovider.ErrUnsupported, "Not supported by this hypervisor."},
		{vprovider.ErrConflict, "Not available in the VM's current state."},
		{vprovider.ErrInvalidSpec, "Not available for this VM."},
	} {
		if errors.Is(err, c.sentinel) {
			if r := providerReason(err, c.sentinel); r != "" {
				return r, true
			}
			return c.fallback, true
		}
	}
	return "", false
}

// unavailableHeader carries the reason on list endpoints whose body is a JSON
// array (so the array shape is preserved for existing clients).
const unavailableHeader = "X-UniHV-Unavailable"

// writeUnavailableList answers a list read with 200 [] and the reason header.
func writeUnavailableList(w http.ResponseWriter, reason string) {
	w.Header().Set(unavailableHeader, reason)
	ok(w, []struct{}{})
}

// okList writes a 200 JSON array, encoding a nil slice as [] (never null) so
// list consumers can iterate without a null guard.
func okList[T any](w http.ResponseWriter, v []T) {
	if v == nil {
		v = []T{}
	}
	ok(w, v)
}
