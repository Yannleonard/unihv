//go:build windows

// modeled on server/internal/vprovider/hyperv/live_conformance_test.go (see CASTOR-REUSE.md)
//
// live_windows.go is 2 948 lines of COM/WMI that the outbound agent runs on the
// customer's host, and CI has never compiled it, let alone tested it (audit blocker B5:
// every job is ubuntu-latest). This file at least puts the windows build's live
// constructor under `go vet GOOS=windows` / `go build`, and gives the full contract
// suite a way to run on a real Hyper-V host: a Windows runner with the role installed,
// or a developer's machine, sets UNIHV_HYPERV_HOST.
//
// The gate is LOUD: with UNIHV_REQUIRE_LIVE set, a missing variable FAILS instead of
// skipping, so a job cannot claim to cover the COM transport and quietly not.
package hyperv

import (
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/conformance"
)

// TestHyperVLiveConformance_COM runs the full contract suite through the REAL
// root\virtualization\v2 COM/WMI transport against the local (or named) Hyper-V host,
// using the capability matrix NewLive actually advertises (liveFullCaps, further
// narrowed by liveHonestCaps).
//
// It WRITES to the host it runs on (VMs named conf-*), so run it on a lab host.
func TestHyperVLiveConformance_COM(t *testing.T) {
	host := conformance.RequireLiveEnv(t, "UNIHV_HYPERV_HOST",
		`the Hyper-V computer name, or "." for the local host`,
		"the entire COM/WMI Hyper-V transport (live_windows.go): Msvm_* inventory decode, RequestStateChange, DefineSystem, Msvm_ImageManagementService and the VM metric counters — the code path the outbound agent runs on the customer host")

	conformance.RunConformanceWithOptions(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p, err := NewLive("hyperv-com-conf", host)
		if err != nil {
			t.Fatalf("connect to the Hyper-V host %q over COM/WMI: %v", host, err)
		}
		return p, func() { _ = p.Close() }
	}, conformance.Options{HarnessName: "a real Hyper-V host over COM/WMI (" + host + ")"})
}
