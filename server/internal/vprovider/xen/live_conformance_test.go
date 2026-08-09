// modeled on server/internal/vprovider/xen/live_xapi_test.go (see CASTOR-REUSE.md)
//
// This file wires the contract conformance suite to the LIVE XAPI XML-RPC client
// (live_xapi.go + live_xmlrpc.go + live_records.go) driven against the recorded-response
// httptest server. Until 2026-08-09 the only Xen conformance run built the bare
// in-memory fake (xen_conformance_test.go:17), so the suite proved nothing about the
// live client — audit blocker B6.
//
// HARNESS LIMIT, stated rather than papered over. The XAPI harness REPLAYS fixed
// recorded responses: VM.get_all_records always returns the same two VMs, and the live
// backend holds no cache (live_xapi.go:281 re-reads the wire on every list). A VM
// created, reconfigured, cloned or deleted through it is therefore invisible to the very
// next read NO MATTER WHAT the provider did, so a write-effect assertion here would fail
// because of the harness, not because of the provider. Those subtests are skipped with a
// LOUD message (conformance.Options.ReplayOnlyReads) instead of being silently weakened.
//
// What that leaves unproven, and what has to be built to prove it: Xen has NO stateful
// API fake — no equivalent of vcsim. Building one (an httptest server that applies
// VM.create / VM.destroy / VBD.create / VIF.create to an in-memory record set and serves
// the updated VM.get_all_records) is the prerequisite for putting audit finding #16
// ("toute la surface d'écriture live fabrique") under test. Until then, the Xen live
// write path has NO conformance coverage, and that is a V0 debt, not a green.
package xen

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/conformance"
)

// respHandleInvalid is the REAL XAPI Failure for an opaque ref that does not exist —
// what a pool master answers to VM.revert(OpaqueRef:does-not-exist). The base recorded
// server answers every VM.revert with a void success, which would make
// "RevertSnapshot(missing) returns ErrNotFound" unprovable through it.
const respHandleInvalid = `<?xml version="1.0"?>
<methodResponse><params><param><value><struct>
  <member><name>Status</name><value>Failure</value></member>
  <member><name>ErrorDescription</name><value><array><data>
    <value>HANDLE_INVALID</value>
    <value>VM</value>
    <value>OpaqueRef:NULL</value>
  </data></array></value></member>
</struct></value></param></params></methodResponse>`

// recordedSnapshotRef is the snapshot opaque ref respSnapshotCreate / respGetSnapshots
// hand back. Anything else is an unknown handle.
const recordedSnapshotRef = "OpaqueRef:snap-hhhh"

// newXAPIConformanceServer serves the SAME recorded XML-RPC bodies as
// newXAPITestServer (via xapiRecordedReply) plus the two XAPI surfaces the conformance
// suite reaches which live outside the base fixture:
//
//   - the HTTP /export handler (the XVA stream ExportVM consumes) — same shape as
//     newXAPIExportTestServer in live_export_test.go;
//   - a HANDLE_INVALID fault for VM.revert on an unknown snapshot ref, which is what a
//     real pool master returns and what makes the ErrNotFound contract assertable.
func newXAPIConformanceServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/export" {
			q := r.URL.Query()
			switch {
			case q.Get("session_id") != validExportSession:
				w.WriteHeader(http.StatusForbidden)
				io.WriteString(w, "Authentication failed")
			case q.Get("uuid") != runningVMUUID:
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, "VM not found")
			default:
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, fakeXVA)
			}
			return
		}
		body, _ := io.ReadAll(r.Body)
		method := methodNameOf(string(body))
		w.Header().Set("Content-Type", "text/xml")
		if method == "VM.revert" && !strings.Contains(string(body), recordedSnapshotRef) {
			io.WriteString(w, respHandleInvalid)
			return
		}
		io.WriteString(w, xapiRecordedReply(method, string(body)))
	}))
}

// TestXenLiveConformance_RecordedXAPI runs the contract suite through the REAL XAPI
// XML-RPC client against the recorded wire, with the capability matrix NewLive actually
// advertises (LiveCaps = FullCaps + storage write + network write), so the
// live_xapi_storage.go extension surface is executed for the first time.
//
// KNOWN FAILURES expected against the code as it stands on 2026-08-09 — reported with a
// "KNOWN GAP" prefix, and forming the V1/V3 backlog:
//   - Task.EntityID for CreateVM / Clone / Snapshot is a locally minted OpaqueRef the
//     pool never issued (audit #15, xen.go:297 / :332).
//   - Clone: if CapClone is still advertised, VM.clone appears nowhere in the package
//     (audit #6 / #16) — once V1 clears the bit, the suite asserts the honest
//     ErrUnsupported and passes.
func TestXenLiveConformance_RecordedXAPI(t *testing.T) {
	// The recorded XAPI wire does not answer the export handshake for the VM the suite
	// exports, so MigrateAndExport fails with "VM not found: HTTP 404" from the FIXTURE,
	// not from the provider — XenServer's real /export is not part of the recording.
	// Quarantined rather than softened: weakening the assertion would also stop it
	// catching a genuine export regression. Recording the export exchange is what
	// re-enables it.
	conformance.RequireKnownGaps(t, "the recorded XAPI fixture does not cover the /export handshake, so CapExport cannot be proven against it", "V0 (fixture completion)")
	conformance.RunConformanceWithOptions(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		srv := newXAPIConformanceServer(t)
		be, err := newLiveBackend(srv.URL, "root", "pass", true)
		if err != nil {
			srv.Close()
			t.Fatalf("newLiveBackend (real XAPI login) against the recorded server: %v", err)
		}
		p := New("xen-xapi-conf", WithBackend(be), WithCaps(LiveCaps))
		return p, func() {
			_ = p.Close()
			srv.Close()
		}
	}, conformance.Options{
		HarnessName:     "the recorded XAPI XML-RPC httptest server via the live XML-RPC backend",
		ReplayOnlyReads: true,
	})
}

// --- generic invariant: no success on failure ---

// errRefusedByPool is what an XAPI Failure looks like to the seam.
var errRefusedByPool = errors.New("xen-test: the XAPI pool master refused the request")

// refusingBackend is the seeded in-memory XAPI fake with every WRITE neutralised. Like
// esxi, Xen's CORE seam write methods (createVM / destroyVM / setPowerState /
// createSnapshot, xen.go:66-77) return NOTHING and so cannot express a refusal at all
// (audit finding #11): a backend refusing through them can only decline to mutate, and
// the invariant catches the provider reporting TaskSucceeded for a change its own read
// path cannot see. The optional seams (powerBackend / resetBackend / migrateBackend) DO
// carry an error, so they return one.
//
// This suite is EXPECTED to be red today for CreateVM / DeleteVM / Snapshot / Clone.
// Turning it green is the acceptance criterion of V3 ("les méthodes de seam retournent
// error sur les quatre providers").
type refusingBackend struct {
	*simBackend
}

func (b *refusingBackend) createVM(*xapiVM)                     {}
func (b *refusingBackend) destroyVM(string)                     {}
func (b *refusingBackend) setPowerState(string, xapiPowerState) {}
func (b *refusingBackend) createSnapshot(string, vp.Snapshot)   {}
func (b *refusingBackend) setCurrentSnapshot(string, string) bool {
	return false
}

func (b *refusingBackend) powerVM(context.Context, string, xapiPowerState) error {
	return errRefusedByPool
}
func (b *refusingBackend) resetVM(context.Context, string) error { return errRefusedByPool }
func (b *refusingBackend) migrateVM(context.Context, string, string, vp.MigrateOptions) error {
	return errRefusedByPool
}

// TestXenNoFabricatedSuccess asserts the cardinal rule against a backend that refuses
// every write: no operation may return TaskSucceeded for something that did not happen.
func TestXenNoFabricatedSuccess(t *testing.T) {
	conformance.RunNoFabricatedSuccess(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p := New("xen-refusing", WithBackend(&refusingBackend{simBackend: newSimBackend()}))
		return p, func() { _ = p.Close() }
	})
}
