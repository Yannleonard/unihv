package api

import (
	"errors"
	"net/http"

	"github.com/gtek-it/castor/server/internal/authz"
	bk "github.com/gtek-it/castor/server/internal/backup"
	"github.com/gtek-it/castor/server/internal/migrate"
	"github.com/gtek-it/castor/server/internal/provider"
	"github.com/gtek-it/castor/server/internal/replication"
	"github.com/gtek-it/castor/server/internal/store"
)

// mapError translates provider/store/vprovider errors into the shared API error
// envelope:
//
//	migrate/backup/replication      -> delegated to engineError (below):
//	                                   422 for a refused V2V/restore/DR cycle,
//	                                   405 for a capability the hypervisor lacks,
//	                                   409 not_configured for a missing/unusable
//	                                   setting, 409 conflict for a corrupted or
//	                                   unreadable artifact, 404 for an unknown id,
//	                                   503 for a storage backend that refused a write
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
	// --- cross-cutting engine (V2V / backup / replication) sentinels ---
	// Checked first: these are the most specific errors in the tree, and they are
	// the refusals this wave introduced. Left to the generic branches below they
	// would all come out as 500 "An internal error occurred.", which hides the one
	// thing the operator needs — WHY the engine refused.
	if ee := engineError(err); ee != nil {
		return ee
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

// engineError maps the sentinels of the three cross-cutting ENGINES — V2V
// (migrate), VM backup and DR replication — onto the shared envelope, and returns
// nil for anything it does not recognise so the caller can keep looking.
//
// These three engines were rewritten to REFUSE where they used to fabricate a
// success (an empty VM reported as a completed migration/restore/replica). A
// refusal is only worth anything if it reaches the operator with its reason
// intact, so the whole engine sentence is preserved rather than replaced by the
// canonical one: it names the target provider, the artifact key, the missing
// setting. Messages longer than authz's 400-rune cap are truncated there; the
// backup record itself still carries the artifact key and digest for the long
// restore message.
//
// Status choices, each of which is a claim about what the operator should do:
//
//   - a refused V2V / restore / replication cycle -> 422. The plan's acceptance
//     criterion fixes this one ("Une V2V vers un provider sans seam d'import
//     retourne 422"). Read as "this request cannot be carried out as specified":
//     the target named in the payload has no disk-import path. See the report note
//     — 501 would describe the missing capability more precisely, but the contract
//     here has no 501 and a 5xx invites "retry later", which is false.
//   - a VM whose disk layout the backup pipeline cannot capture -> 422, same
//     reading, and deliberately NOT the 405 below: ExportVM yields one image
//     stream, so a 4-disk VM is refused on a hypervisor that backs up its 1-disk
//     neighbour correctly. Answering "not supported by the target orchestrator"
//     would send the operator to change hypervisor, which fixes nothing.
//   - a capability the hypervisor does not have (no CapExport on a backup source,
//     no CapGetVM to count its disks, no CapCreateVM on a restore target) -> 405,
//     the same answer provider.ErrUnsupported and vprovider.ErrUnsupported already
//     get. This is the routed finding: these came out as 500 "An internal error
//     occurred.", which reads as "UniHV is broken" for what is really "this
//     hypervisor cannot do that", and teaches an operator to ignore 500s.
//   - a missing OR unusable encryption key -> 409 not_configured. Not a payload
//     problem: no body change fixes it, only a setting does. Both share the status
//     because the operator's next action is identical — open Settings and fix
//     backup.encryption_key — while the preserved sentence says which it was.
//   - a corrupted/unverifiable artifact, or a stored backup that cannot be read
//     back (missing manifest, unparseable manifest, artifact the backend will not
//     serve) -> 409 conflict. The request is fine; the stored object is not what
//     the record says it is. Notably NOT 503: the backup engine cannot tell a
//     deleted object from an unreachable bucket through storage.ObjectStore's
//     untyped errors, and 503 would promise that waiting brings back an object
//     that may have been deleted. 409 promises nothing and the message carries the
//     backend's own words.
//   - a storage backend that refused a WRITE -> 503. Here the ambiguity above does
//     not exist: nothing was stored, so "the backend did not accept it, retry when
//     it is back" is unconditionally true. An unknown backend id travels wrapped in
//     the same sentinel, so that branch looks underneath and answers 404 instead —
//     a backend that was never configured is not a backend that is down.
//   - an id that names nothing (policy, source hypervisor, restore target) -> 404.
func engineError(err error) *authz.APIError {
	detail := authz.SanitizeMessage(err.Error())
	switch {
	case errors.Is(err, migrate.ErrNoImportSeam),
		errors.Is(err, bk.ErrRestoreUnsupported),
		errors.Is(err, bk.ErrDiskLayoutUnsupported),
		errors.Is(err, replication.ErrNoDataTransferred):
		return authz.Errorf(authz.ErrValidation, detail)
	case errors.Is(err, bk.ErrCapabilityMissing):
		return authz.Errorf(authz.ErrMethodNotAllowed, detail)
	case errors.Is(err, bk.ErrEncryptionKeyMissing),
		errors.Is(err, bk.ErrEncryptionKeyInvalid):
		return authz.Errorf(authz.ErrNotConfigured, detail)
	case errors.Is(err, bk.ErrIntegrityMismatch),
		errors.Is(err, bk.ErrBackupUnusable):
		return authz.Errorf(authz.ErrConflict, detail)
	case errors.Is(err, bk.ErrNotFound):
		return authz.Errorf(authz.ErrNotFound, detail)
	case errors.Is(err, bk.ErrBackendUnavailable):
		// The engine wraps the resolver's error with %w, so "backend b-7 does not
		// exist" arrives here carrying store.ErrNotFound underneath. That is a 404,
		// not a 503; without this check the generic store.ErrNotFound branch in
		// mapError would never be reached, because engineError runs before it.
		if errors.Is(err, store.ErrNotFound) {
			return authz.Errorf(authz.ErrNotFound, detail)
		}
		return authz.Errorf(authz.ErrUnavailable, detail)
	}
	return nil
}

// writeEngineError writes an error returned by the V2V, backup or replication
// engine. It is the engine-facing twin of writeMapped and exists because those
// three handlers used to flatten EVERY failure into
// authz.Errorf(authz.ErrValidation, err.Error()) — a 422 "validation_failed" for
// an unreachable NAS, a revoked S3 credential or a refused snapshot, none of
// which the caller's payload can fix.
//
// Recognised errors (engine sentinels, store.ErrNotFound, vprovider sentinels
// raised by the underlying provider call) get their true status. Anything else is
// answered 500 — we genuinely do not know what failed, and inventing a 4xx would
// be the same class of lie this wave is removing — but the engine's own sentence
// is preserved in the message and logged against the request id by WriteError,
// which is the pattern vmProviderError already uses for an unmodelled agent error.
func writeEngineError(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}
	if mapped := mapError(err); mapped != authz.ErrInternal {
		authz.WriteError(w, r, mapped)
		return
	}
	authz.WriteError(w, r, authz.Errorf(authz.ErrInternal, authz.SanitizeMessage(err.Error())))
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
