package api

import (
	"errors"
	"net/http"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/provider"
	"github.com/gtek-it/castor/server/internal/store"
)

// mapError translates provider/store/vprovider errors into the shared API error
// envelope:
//
//	provider.ErrUnsupported         -> 405 method_not_allowed
//	provider.ErrNotFound            -> 404 not_found
//	provider.ErrContainerRunning    -> 409 conflict (with MsgContainerRunning)
//	provider.ErrConflict            -> 409 conflict
//	provider.ErrForbidden           -> 403 forbidden (e.g. ErrHostMountDenied)
//	vprovider.* + agent errors      -> delegated to vmProviderError (see vm.go):
//	                                   405/404/409/422 plus 503 for a
//	                                   disconnected Hyper-V agent
//	store.ErrNotFound               -> 404 not_found
//	(*authz.APIError)               -> passed through verbatim
//	anything else                   -> 500 internal
//
// Both provider (containers) and vprovider (hypervisors/VMs) sentinel errors are
// mapped so VM operations return correct status codes instead of a generic 500.
// The VM half is delegated to vmProviderError so the VM error contract exists in
// exactly one place; it also preserves the hypervisor's own message. RBAC denials
// (403 forbidden) and guard denials (409 protected_resource) are produced
// directly by the middleware/guard as *authz.APIError, so they reach here already
// shaped and pass through.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	var ae *authz.APIError
	if errors.As(err, &ae) {
		return ae
	}
	switch {
	// --- container-domain (provider) sentinels ---
	case errors.Is(err, provider.ErrUnsupported):
		return authz.ErrMethodNotAllowed
	case errors.Is(err, provider.ErrNotFound):
		return authz.ErrNotFound
	case errors.Is(err, provider.ErrContainerRunning):
		// Specific 409: a clear, actionable message the UI can act on (offer a
		// force-remove) instead of the generic "conflicts with current state".
		return authz.Errorf(authz.ErrConflict, provider.MsgContainerRunning)
	case errors.Is(err, provider.ErrConflict):
		return authz.ErrConflict
	case errors.Is(err, provider.ErrForbidden):
		// Server-side policy denial (e.g. a host bind mount from a non-admin).
		// Preserve the specific message so the UI can explain why.
		return authz.Errorf(authz.ErrForbidden, err.Error())
	case errors.Is(err, store.ErrNotFound):
		return authz.ErrNotFound
	}
	// --- VM/hypervisor-domain (vprovider + Hyper-V agent) errors ---
	// vmProviderError returns an *authz.APIError for everything it recognises and
	// its input unchanged otherwise, so an unrecognised error falls through to the
	// generic 500 below. writeMapped keeps the original error reachable in that
	// case so authz.WriteError can log the true cause against the request id.
	var mapped *authz.APIError
	if errors.As(vmProviderError(err), &mapped) {
		return mapped
	}
	return authz.ErrInternal
}

// writeMapped writes err through mapError using the shared envelope. When mapping
// failed and the answer is the generic 500, the ORIGINAL error is handed to
// authz.WriteError: the client still sees only "An internal error occurred.", but
// the real cause is logged next to the request id it was given. Losing that text
// is what made every unmapped failure look identical in production.
func writeMapped(w http.ResponseWriter, r *http.Request, err error) {
	if mapped := mapError(err); mapped != authz.ErrInternal {
		authz.WriteError(w, r, mapped)
		return
	}
	authz.WriteError(w, r, err)
}
