// modeled on server/internal/vprovider/esxi/live_vsphere_test.go (see CASTOR-REUSE.md)
//
// This file wires the contract conformance suite to the LIVE govmomi backend driven
// against vcsim, govmomi's in-process vSphere API simulator. Until 2026-08-09 the
// only ESXi conformance run built the bare in-memory model (esxi_conformance_test.go:19),
// so the suite the repository declares as its auto-verifiable DoD proved nothing about
// live_vsphere*.go — audit blocker B6. vcsim faithfully implements the vim25 SOAP API
// and is STATEFUL, so every write-effect assertion in the suite (create materializes
// disks/NICs, DeleteDisks removes volumes, a clone has an independent backing image and
// a distinct MAC) is a real oracle here, not a formality.
//
// It also runs the two generic invariants V0 adds: "no success on failure" and
// "advertised capability implies reachable implementation".
package esxi

import (
	"context"
	"errors"
	"testing"

	"github.com/vmware/govmomi/simulator"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/conformance"
)

// startVCSimWithCaps spins up vcsim and returns a provider wired to it through the REAL
// govmomi backend, advertising caps. It is startVCSim (live_vsphere_test.go:25) with the
// capability matrix made explicit, because the whole point of the LiveCaps run is to
// execute the ~700 lines of extension surface (live_vsphere_storage.go,
// live_vsphere_network.go, live_vsphere_failover.go, live_vsphere_placement.go) that the
// FullCaps sim run never touches.
func startVCSimWithCaps(t *testing.T, id string, caps vp.CapabilityMatrix) *Provider {
	t.Helper()
	model := simulator.VPX() // a realistic vCenter inventory: DCs, clusters, hosts, VMs, datastores
	if err := model.Create(); err != nil {
		t.Fatalf("vcsim model.Create: %v", err)
	}
	server := model.Service.NewServer()
	be, err := newLiveBackend(context.Background(), server.URL.String(), "", "", true)
	if err != nil {
		model.Remove()
		server.Close()
		t.Fatalf("newLiveBackend against vcsim: %v", err)
	}
	p := New(id, WithBackend(be), WithCaps(caps))
	t.Cleanup(func() {
		_ = p.Close()
		server.Close()
		model.Remove()
	})
	return p
}

// TestESXiLiveConformance_VCSim_LiveCaps runs the full contract suite through the REAL
// govmomi client against vcsim, with the capability matrix NewLive actually advertises
// (LiveCaps = FullCaps + storage write + network write + failover + DRS placement).
//
// KNOWN FAILURES, expected against the code as it stands on 2026-08-09 (they are the
// backlog, not regressions — every one is reported with a "KNOWN GAP" prefix):
//   - CreateVM/Clone Task.EntityID names a locally minted "vm-N" that no read path
//     resolves (audit #15, esxi.go:272 / :305).
//   - ReconfigureVM mutates the throwaway struct getVM rebuilt from the property
//     collector, so the change never reaches vCenter (audit #13, esxi.go:440).
//   - DeleteOptions.DeleteDisks is not honoured, and is INVERTED (audit #7).
//   - Clone produces a VM with no independent backing image (audit #6) unless CapClone
//     has already been cleared from LiveCaps, in which case the suite asserts the honest
//     ErrUnsupported instead and passes.
func TestESXiLiveConformance_VCSim_LiveCaps(t *testing.T) {
	conformance.RunConformanceWithOptions(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p := startVCSimWithCaps(t, "esxi-vcsim-conf", LiveCaps)
		return p, func() {}
	}, conformance.Options{HarnessName: "vcsim (govmomi in-process vSphere API simulator) via the live govmomi backend"})
}

// --- generic invariant: no success on failure ---

// errRefusedByVCenter is what a vCenter refusal looks like to the seam: a plain
// transport/vim error. What the provider must never do with it is report success.
var errRefusedByVCenter = errors.New("esxi-test: vCenter refused the request")

// refusingBackend is the seeded in-memory model with every WRITE neutralised. It has two
// shapes because the seam does:
//
//   - the OPTIONAL seams (powerBackend / resetBackend / migrateBackend) carry an error
//     return, so they return one — this is the shape a live vCenter refusal takes;
//   - the CORE vsphereBackend write methods (createVM / destroyVM / setPower /
//     createSnapshot) return NOTHING and therefore cannot express a refusal at all
//     (audit finding #11, esxi.go:67-78). A backend that refuses through them can only
//     decline to mutate. The invariant then catches the provider reporting
//     TaskSucceeded for a change that is not observable in its own read path.
//
// The second shape is why this test FAILS today for CreateVM / DeleteVM / Snapshot /
// Clone on ESXi, and that failure is the acceptance criterion for V3 ("les méthodes de
// seam retournent error sur les quatre providers").
type refusingBackend struct {
	*simBackend
}

func (b *refusingBackend) createVM(*vsphereVM)               {}
func (b *refusingBackend) destroyVM(string)                  {}
func (b *refusingBackend) setPower(string, powerState)       {}
func (b *refusingBackend) createSnapshot(string, vp.Snapshot) {}
func (b *refusingBackend) setCurrentSnapshot(string, string) bool {
	return false
}

func (b *refusingBackend) powerVM(context.Context, string, powerState) error {
	return errRefusedByVCenter
}
func (b *refusingBackend) resetVM(context.Context, string) error { return errRefusedByVCenter }
func (b *refusingBackend) migrateVM(context.Context, string, string, vp.MigrateOptions) error {
	return errRefusedByVCenter
}

// TestESXiNoFabricatedSuccess asserts the cardinal rule against a backend that refuses
// every write: no operation may return TaskSucceeded for something that did not happen.
func TestESXiNoFabricatedSuccess(t *testing.T) {
	conformance.RunNoFabricatedSuccess(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p := New("esxi-refusing", WithBackend(&refusingBackend{simBackend: newSimBackend()}))
		return p, func() { _ = p.Close() }
	})
}
