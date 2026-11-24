package hyperv

import (
	"context"
	"errors"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// failingBackend is a LIVE-like backend (isLive true) whose inventory reads work (they
// come from the in-memory fake) but whose every write, and optionally the VM listing,
// fails. It proves the Provider never turns a backend failure into a succeeded task.
type failingBackend struct {
	*simBackend
	err      error
	failList bool
	writes   int
}

func (f *failingBackend) isLive() bool { return true }

func (f *failingBackend) listVMs() ([]*hypervVM, error) {
	if f.failList {
		return nil, f.err
	}
	return f.simBackend.listVMs()
}
func (f *failingBackend) listSwitches() ([]*hypervSwitch, error) {
	if f.failList {
		return nil, f.err
	}
	return f.simBackend.listSwitches()
}
func (f *failingBackend) listSnapshots(vmID string) ([]vp.Snapshot, error) {
	if f.failList {
		return nil, f.err
	}
	return f.simBackend.listSnapshots(vmID)
}
func (f *failingBackend) createVM(context.Context, *hypervVM, vp.VMSpec) error {
	f.writes++
	return f.err
}
func (f *failingBackend) destroyVM(context.Context, string, vp.DeleteOptions) error {
	f.writes++
	return f.err
}
func (f *failingBackend) powerOp(context.Context, string, vp.PowerOp) error {
	f.writes++
	return f.err
}
func (f *failingBackend) reconfigureVM(context.Context, string, vp.VMReconfigureSpec) error {
	f.writes++
	return f.err
}
func (f *failingBackend) createSnapshot(context.Context, string, vp.Snapshot, vp.SnapshotOptions) error {
	f.writes++
	return f.err
}
func (f *failingBackend) applySnapshot(context.Context, string, string) error {
	f.writes++
	return f.err
}
func (f *failingBackend) deleteSnapshot(context.Context, string, string) error {
	f.writes++
	return f.err
}

func firstVMID(t *testing.T, b *simBackend) string {
	t.Helper()
	vms, err := b.listVMs()
	if err != nil || len(vms) == 0 {
		t.Fatalf("seed: err=%v n=%d", err, len(vms))
	}
	return vms[len(vms)-1].VMID // the stopped one
}

// TestProvider_BackendFailureIsNeverASucceededTask: when the hypervisor refuses an
// operation the Provider must return the error and no task.
func TestProvider_BackendFailureIsNeverASucceededTask(t *testing.T) {
	boom := errors.New("WMI job Exception (error code 32768): the operation failed")
	be := &failingBackend{simBackend: newSimBackend(), err: boom}
	p := New("hv-fail", WithBackend(be))
	defer p.Close()
	ctx := t.Context()
	id := firstVMID(t, be.simBackend)
	two := 2

	ops := map[string]func() (*vp.Task, error){
		"CreateVM": func() (*vp.Task, error) {
			return p.CreateVM(ctx, vp.VMSpec{Name: "x", VCPUs: 1, MemoryMB: 512, Disks: []vp.DiskSpec{{CapacityGB: 1}}})
		},
		"PowerOp(start)": func() (*vp.Task, error) { return p.PowerOp(ctx, id, vp.PowerStart) },
		"PowerOp(stop)":  func() (*vp.Task, error) { return p.PowerOp(ctx, id, vp.PowerStop) },
		"PowerOp(reset)": func() (*vp.Task, error) { return p.PowerOp(ctx, id, vp.PowerReset) },
		"DeleteVM":       func() (*vp.Task, error) { return p.DeleteVM(ctx, id, vp.DeleteOptions{}) },
		"ReconfigureVM":  func() (*vp.Task, error) { return p.ReconfigureVM(ctx, id, vp.VMReconfigureSpec{VCPUs: &two}) },
		"Snapshot":       func() (*vp.Task, error) { return p.Snapshot(ctx, id, vp.SnapshotOptions{Name: "s"}) },
		"RevertSnapshot": func() (*vp.Task, error) { return p.RevertSnapshot(ctx, id, "nope") },
		"DeleteSnapshot": func() (*vp.Task, error) { return p.DeleteSnapshot(ctx, id, "nope") },
	}
	for name, op := range ops {
		before := be.writes
		task, err := op()
		if !errors.Is(err, boom) {
			t.Errorf("%s: err=%v, want the backend error", name, err)
		}
		if task != nil {
			t.Errorf("%s: returned task %+v although the backend failed", name, task)
		}
		if be.writes != before+1 {
			t.Errorf("%s: the backend was called %d times, want 1", name, be.writes-before)
		}
	}
	// The VM the failed delete targeted is still there, unchanged.
	if _, err := p.GetVM(ctx, id); err != nil {
		t.Errorf("GetVM after failed ops: %v", err)
	}
}

// TestProvider_ListVMsQueryFailureIsAnError: a failed inventory read is an error, not
// an empty list.
func TestProvider_ListVMsQueryFailureIsAnError(t *testing.T) {
	boom := errors.New("WMI query failed: RPC server is unavailable")
	be := &failingBackend{simBackend: newSimBackend(), err: boom, failList: true}
	p := New("hv-fail-list", WithBackend(be))
	defer p.Close()
	ctx := t.Context()

	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if !errors.Is(err, boom) || vms != nil {
		t.Fatalf("ListVMs = %v, %v; want nil and the query error", vms, err)
	}
	if nets, err := p.ListNetworks(ctx); !errors.Is(err, boom) || nets != nil {
		t.Fatalf("ListNetworks = %v, %v; want nil and the query error", nets, err)
	}
	id := firstVMID(t, be.simBackend)
	if snaps, err := p.ListSnapshots(ctx, id); !errors.Is(err, boom) || snaps != nil {
		t.Fatalf("ListSnapshots = %v, %v; want nil and the query error", snaps, err)
	}
	if _, err := p.GetClusterTopology(ctx, "cluster-1"); !errors.Is(err, boom) {
		t.Fatalf("GetClusterTopology err=%v, want the query error", err)
	}
	// The event stream reports the failure instead of pretending there are no VMs.
	ch, err := p.StreamEvents(ctx)
	if err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	var got []vp.Event
	for e := range ch {
		got = append(got, e)
	}
	if len(got) != 1 || got[0].Kind != vp.EventAlert || got[0].Message == "event stream established (no VMs)" {
		t.Fatalf("events = %+v, want one alert carrying the failure", got)
	}
}

// idAssigningBackend mimics the live backend replacing the provisional id with the
// one the hypervisor assigned.
type idAssigningBackend struct{ *simBackend }

func (b idAssigningBackend) createVM(ctx context.Context, vm *hypervVM, spec vp.VMSpec) error {
	vm.VMID = "0F1E2D3C-AAAA-4BBB-8CCC-000000000042"
	return b.simBackend.createVM(ctx, vm, spec)
}

func TestProvider_CreateVMReportsTheHypervisorAssignedID(t *testing.T) {
	p := New("hv-id", WithBackend(idAssigningBackend{newSimBackend()}))
	defer p.Close()
	task, err := p.CreateVM(t.Context(), vp.VMSpec{Name: "x", VCPUs: 1, MemoryMB: 512})
	if err != nil {
		t.Fatal(err)
	}
	if task.EntityID != "0F1E2D3C-AAAA-4BBB-8CCC-000000000042" {
		t.Fatalf("task.EntityID = %q, want the id assigned by the backend", task.EntityID)
	}
	if _, err := p.GetVM(t.Context(), task.EntityID); err != nil {
		t.Fatalf("the created VM is not readable by its task id: %v", err)
	}
}

// TestProvider_LiveGates: operations the live backend does not implement return
// ErrUnsupported on a live backend instead of mutating a model / serving fake data.
func TestProvider_LiveGates(t *testing.T) {
	be := liveLikeBackend{newSimBackend()}
	p := New("hv-gates", WithBackend(be))
	defer p.Close()
	ctx := t.Context()
	id := firstVMID(t, be.simBackend)
	before, _ := be.simBackend.listVMs()

	if _, err := p.Clone(ctx, id, vp.CloneSpec{Name: "copy"}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("Clone on live: %v, want ErrUnsupported", err)
	}
	if _, err := p.MigrateVM(ctx, id, "node-1", vp.MigrateOptions{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("MigrateVM on live: %v, want ErrUnsupported", err)
	}
	if _, err := p.GetMetrics(ctx, id, vp.MetricWindow{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("GetMetrics on live: %v, want ErrUnsupported", err)
	}
	after, _ := be.simBackend.listVMs()
	if len(after) != len(before) {
		t.Errorf("a refused clone still created a VM (%d -> %d)", len(before), len(after))
	}
}

// TestSim_SnapshotTreeAndDeleteSingle covers the snapshot tree (ParentID / IsCurrent)
// and the single-checkpoint delete through the Provider on the simulator.
func TestSim_SnapshotTreeAndDeleteSingle(t *testing.T) {
	p := New("hv-snap")
	defer p.Close()
	ctx := t.Context()
	vms, _ := p.ListVMs(ctx, vp.ListOptions{})
	id := vms[0].ID
	for _, n := range []string{"a", "b", "c"} {
		if _, err := p.Snapshot(ctx, id, vp.SnapshotOptions{Name: n}); err != nil {
			t.Fatal(err)
		}
	}
	snaps, err := p.ListSnapshots(ctx, id)
	if err != nil || len(snaps) != 3 {
		t.Fatalf("ListSnapshots = %v, %v", snaps, err)
	}
	a, b, c := snaps[0], snaps[1], snaps[2]
	if a.ParentID != "" || b.ParentID != a.ID || c.ParentID != b.ID {
		t.Fatalf("tree: a.parent=%q b.parent=%q c.parent=%q", a.ParentID, b.ParentID, c.ParentID)
	}
	if a.IsCurrent || b.IsCurrent || !c.IsCurrent {
		t.Fatalf("only the newest checkpoint must be current: %v %v %v", a.IsCurrent, b.IsCurrent, c.IsCurrent)
	}
	if _, err := p.DeleteSnapshot(ctx, id, "does-not-exist"); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("DeleteSnapshot(unknown) = %v, want ErrNotFound", err)
	}
	if _, err := p.DeleteSnapshot(ctx, "no-such-vm", b.ID); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("DeleteSnapshot(unknown vm) = %v, want ErrNotFound", err)
	}
	if _, err := p.DeleteSnapshot(ctx, id, b.ID); err != nil {
		t.Fatal(err)
	}
	snaps, _ = p.ListSnapshots(ctx, id)
	if len(snaps) != 2 || snaps[0].ID != a.ID || snaps[1].ID != c.ID {
		t.Fatalf("after delete: %+v", snaps)
	}
	if snaps[1].ParentID != a.ID {
		t.Fatalf("the child of the deleted checkpoint must be re-parented: parent=%q want %q", snaps[1].ParentID, a.ID)
	}
	d, err := p.GetVM(ctx, id)
	if err != nil || d.SnapshotCount != 2 {
		t.Fatalf("SnapshotCount = %d, %v; want 2", d.SnapshotCount, err)
	}
	if _, err := p.RevertSnapshot(ctx, id, b.ID); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("RevertSnapshot(deleted) = %v, want ErrNotFound", err)
	}
}

// TestNormalizeVM_UsesTheReportedStateRaw: the raw EnabledState a live host reported
// is surfaced verbatim, with the normalized state derived from the mapped value.
func TestNormalizeVM_UsesTheReportedStateRaw(t *testing.T) {
	p := New("hv-raw")
	defer p.Close()
	v := p.normalizeVM(&hypervVM{VMID: "x", Name: "saved-vm", State: enabledStateFromV2(6), StateRaw: "6",
		Snapshots: 4, SnapshotsKnown: true})
	if v.State != vp.StateSuspended || v.StateRaw != "6" {
		t.Errorf("state=%q raw=%q, want suspended/6", v.State, v.StateRaw)
	}
	if v.SnapshotCount != 4 {
		t.Errorf("SnapshotCount=%d, want the count read with the VM", v.SnapshotCount)
	}
}
