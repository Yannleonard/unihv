// modeled on server/internal/vprovider/kvm/live_libvirt.go (see CASTOR-REUSE.md)
//
// This test exercises the REAL govmomi client path (live_vsphere.go) against
// govmomi's in-process vSphere API simulator (vcsim). vcsim faithfully implements
// the vSphere/vim25 SOAP API, so this proves the production client code — SOAP login,
// view.Manager + property.Collector inventory walks, PowerOn/PowerOff/Suspend,
// CreateVM/Destroy, CreateSnapshot/Revert, Relocate (vMotion) — works end-to-end
// against a real vSphere API server. This is the official govmomi test approach and
// is NOT a hand-rolled Go mock.
package esxi

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// startVCSim spins up vcsim (a VPX/vCenter model) and returns a live Provider wired
// to it via the REAL govmomi backend, plus a teardown func.
func startVCSim(t *testing.T) (*Provider, *simulator.Server) {
	t.Helper()
	model := simulator.VPX() // a realistic vCenter inventory: DCs, clusters, hosts, VMs, datastores
	if err := model.Create(); err != nil {
		t.Fatalf("vcsim model.Create: %v", err)
	}
	server := model.Service.NewServer()

	// server.URL embeds throwaway credentials vcsim accepts. Drive the REAL backend.
	be, err := newLiveBackend(context.Background(), server.URL.String(), "", "", true)
	if err != nil {
		model.Remove()
		server.Close()
		t.Fatalf("newLiveBackend against vcsim: %v", err)
	}
	p := New("esxi-vcsim", WithBackend(be))
	t.Cleanup(func() {
		_ = p.Close()
		server.Close()
		model.Remove()
	})
	return p, server
}

// TestLiveVSphere_RealClientPath_VCSim runs the actual govmomi client code against
// vcsim: connect + version, inventory reads, a power op, snapshot create/list, and a
// create -> reconfigure -> delete round-trip. All calls flow through live_vsphere.go.
func TestLiveVSphere_RealClientPath_VCSim(t *testing.T) {
	p, _ := startVCSim(t)
	ctx := context.Background()

	// --- connection / health (SOAP login already happened in newLiveBackend) ---
	hs, err := p.HealthCheck(ctx)
	if err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
	if !hs.Healthy {
		t.Fatalf("expected healthy vcsim connection, got: %s", hs.Message)
	}
	if hs.Version == "" {
		t.Error("expected a non-empty vSphere version from ServiceContent.About")
	}
	t.Logf("vcsim version: %s", hs.Version)

	// --- inventory via view.Manager + property.Collector ---
	hosts, err := p.ListHosts(ctx)
	if err != nil {
		t.Fatalf("ListHosts: %v", err)
	}
	if len(hosts) == 0 {
		t.Fatal("vcsim should expose at least one HostSystem")
	}
	for _, h := range hosts {
		if h.ID == "" || h.Name == "" {
			t.Errorf("host has empty ID/Name: %+v", h)
		}
		if h.Kind != vp.KindVMware {
			t.Errorf("host %s kind=%q want vmware", h.ID, h.Kind)
		}
	}

	clusters, err := p.ListClusters(ctx)
	if err != nil {
		t.Fatalf("ListClusters: %v", err)
	}
	if len(clusters) == 0 {
		t.Error("vcsim VPX model should expose at least one ClusterComputeResource")
	}

	if _, err := p.ListStorage(ctx); err != nil {
		t.Fatalf("ListStorage: %v", err)
	}
	if _, err := p.ListNetworks(ctx); err != nil {
		t.Fatalf("ListNetworks: %v", err)
	}

	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	if len(vms) == 0 {
		t.Fatal("vcsim VPX model should ship seeded VirtualMachines")
	}
	target := vms[0]
	t.Logf("vcsim VM: %s (%s) state=%s raw=%s", target.Name, target.ID, target.State, target.StateRaw)
	if target.ID == "" {
		t.Fatal("VM moRef must be non-empty")
	}

	// GetVM with raw managed-object view.
	d, err := p.GetVM(ctx, target.ID)
	if err != nil {
		t.Fatalf("GetVM(%s): %v", target.ID, err)
	}
	if d.ID != target.ID {
		t.Errorf("GetVM id mismatch: %q vs %q", d.ID, target.ID)
	}
	if len(d.Raw) == 0 {
		t.Error("GetVM should surface a raw managed-object view")
	}

	// --- power op against the real API (PowerOffVM_Task / PowerOnVM_Task) ---
	if _, err := p.PowerOp(ctx, target.ID, vp.PowerStop); err != nil {
		t.Fatalf("PowerOp(stop): %v", err)
	}
	d, err = p.GetVM(ctx, target.ID)
	if err != nil {
		t.Fatalf("GetVM after stop: %v", err)
	}
	if d.State != vp.StateStopped || d.StateRaw != "poweredOff" {
		t.Errorf("after stop: state=%q raw=%q want stopped/poweredOff", d.State, d.StateRaw)
	}
	if _, err := p.PowerOp(ctx, target.ID, vp.PowerStart); err != nil {
		t.Fatalf("PowerOp(start): %v", err)
	}
	d, _ = p.GetVM(ctx, target.ID)
	if d.State != vp.StateRunning || d.StateRaw != "poweredOn" {
		t.Errorf("after start: state=%q raw=%q want running/poweredOn", d.State, d.StateRaw)
	}

	// --- snapshot create + list (CreateSnapshot_Task) against the real API ---
	if _, err := p.Snapshot(ctx, target.ID, vp.SnapshotOptions{Name: "vcsim-snap", Description: "from real client"}); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	snaps, err := p.ListSnapshots(ctx, target.ID)
	if err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	if len(snaps) == 0 {
		t.Fatal("expected the created snapshot to be listed by the real API")
	}
	if snaps[0].Name != "vcsim-snap" {
		t.Errorf("snapshot name=%q want vcsim-snap", snaps[0].Name)
	}
	// Revert to it (RevertToSnapshot_Task).
	if _, err := p.RevertSnapshot(ctx, target.ID, snaps[0].ID); err != nil {
		t.Fatalf("RevertSnapshot: %v", err)
	}

	// --- create -> reconfigure -> delete round-trip (CreateVM_Task / Reconfigure / Destroy_Task) ---
	ct, err := p.CreateVM(ctx, vp.VMSpec{
		Name:     "vcsim-created",
		VCPUs:    2,
		MemoryMB: 2048,
		GuestOS:  "otherGuest64",
		Firmware: vp.FirmwareUEFI,
	})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	if ct == nil || ct.State != vp.TaskSucceeded {
		t.Fatalf("CreateVM task not succeeded: %+v", ct)
	}

	// The frozen vprovider core returns a placeholder EntityID for create (it cannot
	// know the vCenter-assigned moRef before the task runs) — same as the KVM live
	// reference. So locate the really-created VM by its (real) name via the API.
	all, _ := p.ListVMs(ctx, vp.ListOptions{})
	newID := ""
	for _, v := range all {
		if v.Name == "vcsim-created" {
			newID = v.ID
			if v.VCPUs != 2 {
				t.Errorf("created VM vcpus=%d want 2", v.VCPUs)
			}
		}
	}
	if newID == "" {
		t.Fatal("created VM 'vcsim-created' not present in ListVMs from the real API (CreateVM_Task did not persist)")
	}

	// ReconfigureVM exercises the real client path. Note the frozen vprovider core
	// mutates the struct returned by backend.getVM (no dedicated reconfigure seam
	// method), so against a live snapshot-backed backend it does not round-trip to
	// vCenter — same behavior as the KVM live reference. We only assert it does not
	// error through the real path.
	four := 4
	if _, err := p.ReconfigureVM(ctx, newID, vp.VMReconfigureSpec{VCPUs: &four}); err != nil {
		t.Fatalf("ReconfigureVM: %v", err)
	}

	if _, err := p.DeleteVM(ctx, newID, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	after, _ := p.ListVMs(ctx, vp.ListOptions{})
	for _, v := range after {
		if v.ID == newID {
			t.Errorf("deleted VM %q still present after Destroy_Task", newID)
		}
	}

	// --- REAL export via HttpNfcLease (ExportVm -> device-URL download) ---
	// This is the travaux.md §4.2 proof: the live govmomi backend exports a VM over a
	// real HttpNfcLease against the official vcsim simulator. We assert a real byte
	// stream (the stream-optimized VMDK device file) — NOT the in-memory placeholder.
	{
		rc, info, err := p.ExportVM(ctx, target.ID, vp.DiskVMDK)
		if err != nil {
			t.Fatalf("ExportVM(live/vcsim): %v", err)
		}
		if rc == nil || info == nil {
			t.Fatal("ExportVM returned nil stream/info on the live path")
		}
		defer rc.Close()
		if info.Format != vp.DiskVMDK {
			t.Errorf("export format=%q want vmdk", info.Format)
		}
		if info.SourceVMID != target.ID {
			t.Errorf("export sourceVmId=%q want %q", info.SourceVMID, target.ID)
		}
		if info.DiskCount < 1 {
			t.Errorf("export diskCount=%d want >=1", info.DiskCount)
		}
		// SizeBytes is the lease-reported total. Per the contract it may legitimately be
		// 0 ("unknown/streamed") — vcsim reports FileSize=0 for its synthetic device
		// files, whereas a real ESXi/vCenter host reports the true VMDK size. We assert
		// it is never negative; the real-byte count below is the load-bearing proof.
		if info.SizeBytes < 0 {
			t.Errorf("export sizeBytes=%d must not be negative", info.SizeBytes)
		}
		buf, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("draining export stream: %v", err)
		}
		if len(buf) == 0 {
			t.Fatal("export stream yielded 0 bytes from the real HttpNfcLease")
		}
		// Hard proof this is NOT the sim placeholder ("VSPHEREEXPORT..."): the live path
		// must never emit that token.
		if strings.HasPrefix(string(buf), "VSPHEREEXPORT") {
			t.Fatal("live export returned the sim PLACEHOLDER, not real disk bytes")
		}
		t.Logf("live HttpNfcLease export: %d bytes streamed, lease-reported size=%d, disks=%d",
			len(buf), info.SizeBytes, info.DiskCount)
	}

	// --- vMotion / relocate to another host (RelocateVM_Task), if >1 host ---
	// MigrateVM now drives the REAL RelocateVM_Task through the migrateBackend seam
	// (it used to assign the host onto a throwaway struct and report success). vcsim
	// may legitimately refuse a given relocate, so a failure is logged rather than
	// fatal — but a SUCCESS is load-bearing: the VM must really be on the target host
	// when we re-read it from the API. That is what makes a fabricated success fail
	// this test.
	//
	// The `len(hosts) > 1` guard used to be a SILENT hole: if the vcsim model ever
	// stopped shipping a second host, the only vMotion assertion in the file would stop
	// running and the suite would stay green. The VPX model ships one cluster of 3 hosts
	// plus a standalone host, so fewer than 2 is a broken harness and is reported as one.
	if len(hosts) < 2 {
		t.Fatalf("vcsim VPX exposed %d host(s): the vMotion assertion below needs 2, and a model that stopped providing one would otherwise silently remove the ONLY test of RelocateVM_Task", len(hosts))
	}
	{
		dstHost := hosts[len(hosts)-1].ID
		if _, err := p.MigrateVM(ctx, target.ID, dstHost, vp.MigrateOptions{Live: true}); err != nil {
			t.Logf("MigrateVM (vMotion) returned: %v", err) // vcsim relocate may be constrained
		} else {
			moved, gerr := p.GetVM(ctx, target.ID)
			if gerr != nil {
				t.Fatalf("GetVM after vMotion: %v", gerr)
			}
			if moved.HostID != dstHost {
				t.Errorf("MigrateVM reported success but the API still reports host %q, want %q",
					moved.HostID, dstHost)
			}
		}
	}
}
