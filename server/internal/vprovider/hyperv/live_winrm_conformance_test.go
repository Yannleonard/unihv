//go:build !windows

// modeled on server/internal/vprovider/hyperv/live_conformance_test.go (see CASTOR-REUSE.md)
//
// The WinRM transport (live_winrm.go) is the path the UniHV Linux container takes to a
// remote Hyper-V host, and it is the one a customer actually runs. It has NO test double
// — a Windows host answering WinRM is the only harness that exists — so this file gives
// it an environment gate rather than a fake, and makes the gate LOUD: in any job that
// declares it provides a Hyper-V host (UNIHV_REQUIRE_LIVE), a missing variable FAILS
// instead of silently skipping.
package hyperv

import (
	"os"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/conformance"
)

// TestHyperVLiveConformance_WinRM runs the full contract suite through the REAL WinRM
// transport against a Windows host with the Hyper-V role, using the capability matrix
// NewWinRM actually advertises (liveFullCaps, further narrowed by liveHonestCaps).
//
// It WRITES to the host it is pointed at (VMs named conf-*), so point it at a lab host.
func TestHyperVLiveConformance_WinRM(t *testing.T) {
	endpoint := conformance.RequireLiveEnv(t, "UNIHV_HYPERV_WINRM_ENDPOINT",
		"host:5985 (HTTP) or host:5986 (HTTPS) of a Windows host with the Hyper-V role",
		"the entire WinRM Hyper-V transport: CIM inventory decode, the power/snapshot/destroy write paths, and whether a refused Start-VM becomes a failed task or a fabricated success")
	user := os.Getenv("UNIHV_HYPERV_WINRM_USER")
	pass := os.Getenv("UNIHV_HYPERV_WINRM_PASSWORD")
	if user == "" {
		t.Fatal("UNIHV_HYPERV_WINRM_ENDPOINT is set but UNIHV_HYPERV_WINRM_USER is empty: the harness is half-configured, which would surface as a connection failure rather than as the misconfiguration it is")
	}
	insecure := os.Getenv("UNIHV_HYPERV_WINRM_INSECURE") != ""

	conformance.RunConformanceWithOptions(t, func(t *testing.T) (vp.HypervisorProvider, func()) {
		p, err := NewWinRM("hyperv-winrm-conf", endpoint, user, pass, insecure)
		if err != nil {
			t.Fatalf("connect to the Hyper-V host at %q over WinRM: %v", endpoint, err)
		}
		return p, func() { _ = p.Close() }
	}, conformance.Options{HarnessName: "a real Hyper-V host over WinRM at " + endpoint})
}
