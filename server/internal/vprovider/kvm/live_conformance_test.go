// modeled on server/internal/vprovider/kvm/power_reset_test.go (see CASTOR-REUSE.md)
//
// This file wires the contract conformance suite to the KVM provider in the two shapes
// that prove something:
//
//   - against a REAL libvirtd (TestKVMLiveConformance_Libvirtd), which is the only way
//     live_libvirt.go is executed at all. Until 2026-08-09 the KVM conformance run built
//     the bare in-memory model (kvm_conformance_test.go:17) — audit blocker B6.
//   - against a backend that REFUSES every write (TestKVMNoFabricatedSuccess), which is
//     the generic "no success on failure" invariant, generalised from the shape
//     power_reset_test.go:105 already used for MigrateVM alone.
//
// HARNESS NOTE (reported to the V0 owner, needs a change OUTSIDE any test file): the
// delivery plan asks for KVM to be driven against libvirt's built-in `test:///default`
// driver, which needs no host and would let this suite run in CI. That URI cannot be
// selected today: newLiveBackend (live_libvirt.go:100) dials a socket and calls
// libvirt.Libvirt.Connect(), which opens the DAEMON's default URI; go-libvirt's
// ConnectToURI — the call that would select test:///default — appears nowhere in the
// package. Until live_libvirt.go grows a URI parameter, the only KVM live harness is a
// reachable libvirtd, hence the environment gate below.
package kvm

import (
	"errors"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/conformance"
)

// TestKVMLiveConformance_Libvirtd runs the full contract suite through the REAL
// pure-Go libvirt RPC client (live_libvirt.go) against a reachable libvirtd, with the
// capability matrix NewLiveWithID actually advertises (LiveCaps = FullCaps + console,
// network write, storage write, hot-plug, guest agent, disk resize, resource control,
// disk QoS, storage migrate). The extension surface is only executed here.
//
// It WRITES to the host it is pointed at (it creates, reconfigures, clones and deletes
// VMs named conf-*), so point UNIHV_LIBVIRT_URI at a lab hypervisor, never production.
func TestKVMLiveConformance_Libvirtd(t *testing.T) {
	endpoint := conformance.RequireLiveEnv(t, "UNIHV_LIBVIRT_URI",
		"a libvirt socket path (/var/run/libvirt/libvirt-sock) or host:port for the TCP transport",
		"the entire live libvirt transport: inventory decode from real domain XML, the write seams, the storage/network/hot-plug extension surface, and whether a clone really gets an independent qcow2 and a fresh MAC")

	conformance.RunConformanceWithOptions(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p, err := NewLiveWithID("kvm-live-conf", endpoint)
		if err != nil {
			t.Fatalf("connect to libvirtd at %q: %v", endpoint, err)
		}
		return p, func() { _ = p.Close() }
	}, conformance.Options{HarnessName: "a real libvirtd at " + endpoint})
}

// --- generic invariant: no success on failure ---

// errRefusedByLibvirt is what a libvirt RPC refusal looks like to the seam.
var errRefusedByLibvirt = errors.New("kvm-test: libvirtd refused the request")

// refusingBackend is the seeded in-memory model with every WRITE refused. KVM is the one
// provider whose CORE seam methods all carry an error return (kvm.go:64-91), so a
// refusal is expressible everywhere and this suite is expected to be GREEN today — which
// is what makes it a meaningful control for the three providers where it is red.
//
// It also satisfies hostMigrator so MigrateVM takes the real-transport branch rather
// than re-placing the in-memory model, the same trick migratorBackend uses in
// power_reset_test.go:94.
type refusingBackend struct {
	*simBackend
}

func (b *refusingBackend) defineDomain(*libvirtDomain) error        { return errRefusedByLibvirt }
func (b *refusingBackend) undefineDomain(string) error              { return errRefusedByLibvirt }
func (b *refusingBackend) setDomainState(string, libvirtState) error { return errRefusedByLibvirt }
func (b *refusingBackend) resetDomain(string) error                 { return errRefusedByLibvirt }
func (b *refusingBackend) markTemplate(string, bool) error          { return errRefusedByLibvirt }

func (b *refusingBackend) reconfigureDomain(string, *int, *int64) error {
	return errRefusedByLibvirt
}

func (b *refusingBackend) createSnapshot(string, vp.Snapshot, vp.SnapshotOptions) error {
	return errRefusedByLibvirt
}

func (b *refusingBackend) setCurrentSnapshot(string, string) (bool, error) {
	return false, errRefusedByLibvirt
}

func (b *refusingBackend) migrate(string, string, bool) error { return errRefusedByLibvirt }

// TestKVMNoFabricatedSuccess asserts the cardinal rule: against a backend that refuses
// every write, no operation may return TaskSucceeded for something that did not happen.
func TestKVMNoFabricatedSuccess(t *testing.T) {
	conformance.RunNoFabricatedSuccess(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p := New("kvm-refusing", WithBackend(&refusingBackend{simBackend: newSimBackend()}))
		return p, func() { _ = p.Close() }
	})
}
