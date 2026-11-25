package api

import (
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"syscall"

	dockerclient "github.com/docker/docker/client"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/provider"
	"github.com/gtek-it/castor/server/internal/store"
)

// mapError translates provider/store errors into the shared API error envelope:
//
//	provider.ErrUnsupported      -> 405 method_not_allowed
//	provider.ErrNotFound         -> 404 not_found
//	provider.ErrContainerRunning -> 409 conflict (with MsgContainerRunning)
//	provider.ErrConflict         -> 409 conflict
//	provider.ErrForbidden        -> 403 forbidden (e.g. ErrHostMountDenied)
//	store.ErrNotFound       -> 404 not_found
//	(*authz.APIError)        -> passed through verbatim
//	anything else            -> 500 internal
//
// RBAC denials (403 forbidden) and guard denials (409 protected_resource) are
// produced directly by the middleware/guard as *authz.APIError, so they reach
// here already shaped and pass through.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	var ae *authz.APIError
	if errors.As(err, &ae) {
		return ae
	}
	switch {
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
	case isContainerEngineUnreachable(err):
		// The engine (Docker socket / cluster API) could not be reached at all: that
		// is a 503 the operator can act on, not an anonymous 500.
		noteEngineUnreachable(err)
		return errEngineUnreachable
	default:
		return authz.ErrInternal
	}
}

// writeMapped writes err through mapError using the shared envelope.
func writeMapped(w http.ResponseWriter, r *http.Request, err error) {
	authz.WriteError(w, r, mapError(err))
}

// errEngineUnreachable is the 503 returned when the container engine cannot be
// reached (stopped daemon, missing socket, refused connection).
var errEngineUnreachable = &authz.APIError{
	Status:  http.StatusServiceUnavailable,
	Code:    "container_engine_unreachable",
	Message: "The container engine is not reachable.",
}

// isContainerEngineUnreachable reports whether err means the container engine
// could not be CONTACTED (as opposed to having answered with an error): the
// Docker client's own connection-failed error, or a failed dial.
func isContainerEngineUnreachable(err error) bool {
	if err == nil {
		return false
	}
	if dockerclient.IsErrConnectionFailed(err) {
		return true
	}
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// engineReach tracks the reachable -> unreachable transition so the cause is
// logged ONCE per outage instead of on every failing request (or never).
var engineReach struct {
	mu   sync.Mutex
	down bool
}

// noteEngineUnreachable logs the first unreachable error of an outage.
func noteEngineUnreachable(err error) {
	engineReach.mu.Lock()
	defer engineReach.mu.Unlock()
	if engineReach.down {
		return
	}
	engineReach.down = true
	log.Printf("api: container engine not reachable: %s", sanitizeHVMessage(err.Error()))
}

// noteEngineReachable ends an outage (called when the engine is seen connected),
// so the next failure is logged again.
func noteEngineReachable() {
	engineReach.mu.Lock()
	defer engineReach.mu.Unlock()
	if engineReach.down {
		engineReach.down = false
		log.Printf("api: container engine reachable again")
	}
}
