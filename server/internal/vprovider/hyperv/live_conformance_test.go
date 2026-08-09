// modeled on server/internal/vprovider/hyperv/live_honesty_internal_test.go (see CASTOR-REUSE.md)
//
// HARNESS TRUTH, stated up front because the delivery plan assumes otherwise: there is
// NO recorded WMI fixture in this repository. hyperv/sim_backend.go is a hand-written
// in-memory model of root\virtualization\v2, not a capture of a real host, and neither
// live transport has a test double:
//
//   - live_windows.go (COM/WMI, //go:build windows) needs a real Hyper-V host — and CI
//     never even COMPILES it (audit blocker B5);
//   - live_winrm.go (//go:build !windows) needs a reachable Windows host over WinRM.
//
// So Hyper-V gets what can honestly be built without inventing a fixture:
//
//  1. TestHyperVNoFabricatedSuccess — the generic "no success on failure" invariant
//     against a backend that refuses every write. GOOS-stable, needs no host.
//  2. TestHyperVLiveCapabilityHonesty — the generic "advertised capability implies
//     reachable implementation" invariant against a LIVE-reporting backend, which is
//     what actually exercises liveHonestCaps (provider.go:265).
//  3. live_winrm_conformance_test.go / live_com_conformance_test.go — the FULL suite
//     against a real host, environment-gated with a LOUD skip that becomes a FAILURE in
//     any job that declares it provides the harness (UNIHV_REQUIRE_LIVE).
//
// The full contract suite is deliberately NOT run against a fake wearing a live
// transport's capability matrix: that would report gaps belonging to the fake, not to
// the product, and a red that does not mean what it says is worse than no test.
package hyperv

import (
	"errors"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/conformance"
)

// TestHyperVLiveCapabilityHonesty holds liveHonestCaps to its own stated rule: for a
// LIVE backend, every bit that survives into the advertised matrix must have reachable
// code behind it. The backend here implements NO optional seam (no resetBackend, no
// powerBackend, no metricsBackend, no migrateBackend, no reconfigureBackend), which is
// exactly the situation liveHonestCaps exists to handle.
//
// KNOWN GAP, expected to FAIL today and to be closed by V1.5/V1.6: liveHonestCaps
// (provider.go:265) clears only CapMigrate and CapReconfigureVM. A live backend with no
// reset / metrics / export seam still advertises CapPowerReset, CapMetrics and CapExport
// while Provider returns ErrUnsupported for all three — the refusals are already pinned
// as correct by live_honesty_internal_test.go:48 and :85, which is precisely what makes
// the surviving capability bits a lie. Extend the rule at provider.go:265 (one clause
// per optional seam) rather than weakening this test.
func TestHyperVLiveCapabilityHonesty(t *testing.T) {
	conformance.RunCapabilityReachability(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p := New("hyperv-live-caps", WithBackend(liveLikeBackend{newSimBackend()}))
		return p, func() { _ = p.Close() }
	}, conformance.Options{HarnessName: "the in-memory WMI fake reporting isLive()==true (there is NO recorded WMI fixture in this repository)"})
}

// --- generic invariant: no success on failure ---

// errRefusedByHyperV is what a Hyper-V refusal looks like on a seam that has an error
// return — a WMI ReturnValue the host rejected, or a WinRM script that threw.
var errRefusedByHyperV = errors.New("hyperv-test: the Hyper-V host refused the request")

// refusingBackend is the seeded in-memory WMI fake with every WRITE neutralised. The
// CORE wmiBackend write methods (createVM / destroyVM / setState / createSnapshot,
// provider.go:96-107) return NOTHING and cannot express a refusal (audit finding #11),
// so a backend refusing through them can only decline to mutate; the invariant then
// catches the provider reporting TaskSucceeded for a change its own read path cannot
// see. setStateErr and resetVM DO carry an error, so they return one.
//
// isLive() is deliberately FALSE here. This suite asks "does a refusal become a fake
// success?", not "does the live gate fire?" — with isLive()==true, applyState would
// short-circuit on the live guard (provider.go:298) and the create/delete/snapshot
// fabrications would never be reached.
//
// EXPECTED red today for CreateVM / DeleteVM / Snapshot / Clone. Turning it green is
// the acceptance criterion of V3.
type refusingBackend struct {
	*simBackend
}

func (b *refusingBackend) createVM(*hypervVM)                 {}
func (b *refusingBackend) destroyVM(string)                   {}
func (b *refusingBackend) setState(string, enabledState)      {}
func (b *refusingBackend) createSnapshot(string, vp.Snapshot) {}
func (b *refusingBackend) setCurrentSnapshot(string, string) bool {
	return false
}

func (b *refusingBackend) setStateErr(string, enabledState) error { return errRefusedByHyperV }
func (b *refusingBackend) resetVM(string) error                   { return errRefusedByHyperV }

// TestHyperVNoFabricatedSuccess asserts the cardinal rule against a backend that refuses
// every write: no operation may return TaskSucceeded for something that did not happen.
func TestHyperVNoFabricatedSuccess(t *testing.T) {
	conformance.RunNoFabricatedSuccess(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p := New("hyperv-refusing", WithBackend(&refusingBackend{simBackend: newSimBackend()}))
		return p, func() { _ = p.Close() }
	})
}
