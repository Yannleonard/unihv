package hypervagent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/agentgateway"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// stubGateway declares exactly the hello tokens a test names, so the token ->
// capability mapping can be asserted without a live mTLS agent session. It records
// every RPC so a test can prove that a gated operation never reached the wire.
type stubGateway struct {
	declared map[string]bool
	calls    []string
	// err, when set, is what Call returns instead of a successful answer. It is how
	// a test reproduces an agent that refuses a method (notably the pre-0.7.0 agent
	// answering "unsupported RPC method").
	err error
	// silent suppresses the result the stub would otherwise write back, reproducing
	// the frame-without-a-result case that Gateway.Call leaves as a zero value — the
	// protocol mismatch this provider must refuse rather than report as success.
	silent bool
}

func stub(tokens ...string) *stubGateway {
	s := &stubGateway{declared: make(map[string]bool, len(tokens))}
	for _, t := range tokens {
		s.declared[t] = true
	}
	return s
}

func (s *stubGateway) HasCapability(_, capability string) bool { return s.declared[capability] }
func (s *stubGateway) Connected(string) bool                   { return true }
func (s *stubGateway) Inventory(string) (agentgateway.Inventory, bool) {
	return agentgateway.Inventory{VMs: []vp.VM{{ID: "vm-1", Name: "cached"}}}, true
}

// Call mirrors the shapes the real agent answers with, so the success paths are
// exercised rather than merely reached: every task-returning RPC yields a task with
// a real id (store.NewUUID() in createVMOnHost / deleteVMOnHost / the checkpoint
// helpers on the agent), vm.get yields a detail carrying Raw (the projection the
// inventory push does NOT contain), and node.state / metrics.get name the entity they
// describe. A test seeing an identity-less answer is therefore seeing a bug in this
// package, not in the fixture.
func (s *stubGateway) Call(_ context.Context, _, method string, params any, result any) error {
	s.calls = append(s.calls, method)
	if s.err != nil {
		return s.err
	}
	if s.silent {
		return nil
	}
	fields, _ := params.(map[string]any)
	str := func(key string) string {
		v, _ := fields[key].(string)
		return v
	}
	switch out := result.(type) {
	case *vp.Task:
		*out = vp.Task{ID: "task-1", Kind: method, State: vp.TaskSucceeded, Progress: 100}
	case *vp.VMDetail:
		out.ID = str("vmId")
		out.Raw = json.RawMessage(`{"Msvm_ComputerSystem":{"Name":"vm-1"}}`)
	case *vp.NodeState:
		out.NodeID = str("nodeId")
	case *vp.MetricSeries:
		out.EntityID = str("entityId")
	}
	return nil
}

// TestCapabilitiesFollowDeclaredHelloTokens pins the whole matrix, so an extra bit
// creeping back in (notably CapStorageWrite / CapPowerReset / CapClusterTopology,
// which have no code behind them) fails here instead of greying-in a button that
// answers 405.
func TestCapabilitiesFollowDeclaredHelloTokens(t *testing.T) {
	const inventoryBits = vp.CapListHosts | vp.CapListVMs | vp.CapGetVM | vp.CapListStorage | vp.CapListNetworks
	const powerBits = vp.CapPowerStart | vp.CapPowerStop | vp.CapPowerSuspend

	cases := []struct {
		name   string
		tokens []string
		want   vp.CapabilityMatrix
	}{
		{
			// The agent connected on the live customer host today.
			name:   "agent 0.1.0 declares inventory + power only",
			tokens: []string{"inventory.read", "vm.power"},
			want:   inventoryBits | powerBits,
		},
		{
			// The 0.6.0 hello, i.e. everything that existed before this wave. It must
			// still light up exactly what it did: no snapshot/metrics/network/cluster
			// bit may appear from a token this agent never sent.
			name:   "agent 0.6.0 declares the pre-wave set",
			tokens: []string{"inventory.read", "vm.power", "vm.create", "vm.delete", "iso.cache", "console.native"},
			want: inventoryBits | powerBits | vp.CapCreateVM | vp.CapDeleteVM |
				vp.CapConsole | vp.CapNativeConsole | vp.CapSharedISO,
		},
		{
			// The full hello of server/cmd/hyperv-agent/main_windows.go (0.7.0).
			name: "agent 0.7.0 declares the full set",
			tokens: []string{
				"inventory.read", "vm.power", "vm.create", "vm.delete", "iso.cache",
				"console.native", "metrics", "vm.snapshot", "network.write", "cluster.read",
			},
			want: inventoryBits | powerBits | vp.CapCreateVM | vp.CapDeleteVM |
				vp.CapConsole | vp.CapNativeConsole | vp.CapSharedISO |
				vp.CapMetrics | vp.CapSnapshot | vp.CapRevertSnapshot |
				vp.CapNetworkWrite | vp.CapListClusters | vp.CapNodeState,
		},
		{
			// Each new token in isolation, so a mapping that leaks a neighbouring
			// bit (CapClusterTopology from cluster.read, CapEvents from metrics)
			// fails here rather than in the UI.
			name:   "metrics alone",
			tokens: []string{"metrics"},
			want:   vp.CapMetrics,
		},
		{
			name:   "vm.snapshot alone",
			tokens: []string{"vm.snapshot"},
			want:   vp.CapSnapshot | vp.CapRevertSnapshot,
		},
		{
			name:   "network.write alone",
			tokens: []string{"network.write"},
			want:   vp.CapNetworkWrite,
		},
		{
			name:   "cluster.read alone brings no topology bit",
			tokens: []string{"cluster.read"},
			want:   vp.CapListClusters | vp.CapNodeState,
		},
		{
			// No live session: HasCapability answers false for everything.
			name:   "disconnected agent advertises nothing",
			tokens: nil,
			want:   0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &Provider{id: "agent-1", gateway: stub(tc.tokens...)}
			if got := p.Capabilities(); got != tc.want {
				t.Fatalf("Capabilities() = %v (%v), want %v (%v)", got, got.Strings(), tc.want, tc.want.Strings())
			}
		})
	}
}

// TestUndeclaredOperationsAreUnsupported proves the seam refuses work the agent
// never declared instead of forwarding it: the API's VM mutation handlers do not
// check capability bits, so this guard is the only thing standing between a hidden
// UI button and an opaque failure from the far end.
func TestUndeclaredOperationsAreUnsupported(t *testing.T) {
	ctx := context.Background()
	g := stub("inventory.read")
	p := &Provider{id: "agent-1", gateway: g}

	if _, err := p.CreateVM(ctx, vp.VMSpec{Name: "vm1", VCPUs: 2, MemoryMB: 2048}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("CreateVM without vm.create = %v, want ErrUnsupported", err)
	}
	if _, err := p.DeleteVM(ctx, "vm-1", vp.DeleteOptions{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("DeleteVM without vm.delete = %v, want ErrUnsupported", err)
	}
	if _, err := p.PowerOp(ctx, "vm-1", vp.PowerStart); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("PowerOp without vm.power = %v, want ErrUnsupported", err)
	}
	iso := vp.SharedISO{ID: "iso-1", Name: "win.iso", SizeBytes: 4096, SHA256: "abc"}
	if _, err := p.SyncSharedISO(ctx, "pool-1", iso); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("SyncSharedISO without iso.cache = %v, want ErrUnsupported", err)
	}
	if err := p.NativeConsoleCtrlAltDel(ctx, "vm-1"); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("NativeConsoleCtrlAltDel without console.native = %v, want ErrUnsupported", err)
	}

	// The operations wired in this wave. Each is reachable from the API without a
	// capability check (VMSnapshotCreate/VMSnapshotRevert/VMMetrics/VMClusters call
	// the provider directly), so the token gate is what turns them into a 405.
	if _, err := p.GetMetrics(ctx, "vm-1", vp.MetricWindow{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("GetMetrics without metrics = %v, want ErrUnsupported", err)
	}
	if _, err := p.ListSnapshots(ctx, "vm-1"); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("ListSnapshots without vm.snapshot = %v, want ErrUnsupported", err)
	}
	if _, err := p.Snapshot(ctx, "vm-1", vp.SnapshotOptions{Name: "s"}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("Snapshot without vm.snapshot = %v, want ErrUnsupported", err)
	}
	if _, err := p.RevertSnapshot(ctx, "vm-1", "snap-1"); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("RevertSnapshot without vm.snapshot = %v, want ErrUnsupported", err)
	}
	if _, err := p.DeleteSnapshot(ctx, "vm-1", "snap-1"); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("DeleteSnapshot without vm.snapshot = %v, want ErrUnsupported", err)
	}
	if _, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: "sw"}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("CreateNetwork without network.write = %v, want ErrUnsupported", err)
	}
	if _, err := p.DeleteNetwork(ctx, "sw-1"); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("DeleteNetwork without network.write = %v, want ErrUnsupported", err)
	}
	if _, err := p.ListClusters(ctx); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("ListClusters without cluster.read = %v, want ErrUnsupported", err)
	}
	if _, err := p.NodeState(ctx, "node-1"); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("NodeState without cluster.read = %v, want ErrUnsupported", err)
	}
	if len(g.calls) != 0 {
		t.Errorf("undeclared operations reached the agent: %v", g.calls)
	}

	// An agent that declares no inventory.read has no authoritative inventory to
	// read, and must say so rather than return an empty list that looks like "no VMs".
	noInv := &Provider{id: "agent-1", gateway: stub("vm.power")}
	if _, err := noInv.ListVMs(ctx, vp.ListOptions{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("ListVMs without inventory.read = %v, want ErrUnsupported", err)
	}
}

// TestOperationsWithoutAnRPCStayUnsupported pins the methods this wave did NOT wire.
// They have no handler on the agent and no entry in the gateway allowlist, so they
// must keep failing even for an agent declaring every token — otherwise the seam
// would forward a call the gateway refuses as "method not allowed".
func TestOperationsWithoutAnRPCStayUnsupported(t *testing.T) {
	ctx := context.Background()
	g := stub("inventory.read", "vm.power", "vm.create", "vm.delete", "iso.cache",
		"console.native", "metrics", "vm.snapshot", "network.write", "cluster.read")
	p := &Provider{id: "agent-1", gateway: g}

	if _, err := p.ReconfigureVM(ctx, "vm-1", vp.VMReconfigureSpec{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("ReconfigureVM = %v, want ErrUnsupported", err)
	}
	if _, err := p.Clone(ctx, "vm-1", vp.CloneSpec{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("Clone = %v, want ErrUnsupported", err)
	}
	if _, err := p.MigrateVM(ctx, "vm-1", "host-2", vp.MigrateOptions{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("MigrateVM = %v, want ErrUnsupported", err)
	}
	if _, _, err := p.ExportVM(ctx, "vm-1", ""); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("ExportVM = %v, want ErrUnsupported", err)
	}
	if _, err := p.GetClusterTopology(ctx, "cluster-1"); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("GetClusterTopology with cluster.read = %v, want ErrUnsupported", err)
	}
	if _, err := p.StreamEvents(ctx); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("StreamEvents = %v, want ErrUnsupported", err)
	}
	if len(g.calls) != 0 {
		t.Errorf("an unwired operation reached the agent: %v", g.calls)
	}

	// The bits must stay dark too: a lit CapClusterTopology with an ErrUnsupported
	// GetClusterTopology is exactly the click-then-405 this provider was cleaned of.
	caps := p.Capabilities()
	for _, dark := range []struct {
		name string
		bit  vp.CapabilityMatrix
	}{
		{"CapClusterTopology", vp.CapClusterTopology},
		{"CapReconfigureVM", vp.CapReconfigureVM},
		{"CapClone", vp.CapClone},
		{"CapMigrate", vp.CapMigrate},
		{"CapExport", vp.CapExport},
		{"CapEvents", vp.CapEvents},
		{"CapStorageWrite", vp.CapStorageWrite},
		{"CapPowerReset", vp.CapPowerReset},
	} {
		if caps.Has(dark.bit) {
			t.Errorf("%s is advertised but its method returns ErrUnsupported", dark.name)
		}
	}
}

// TestDeclaredOperationsReachTheirRPC pins the METHOD NAME of every call wired in
// this wave against the gateway allowlist and the agent's handler switch. A typo
// here is invisible at compile time and fails at runtime as "RPC method is not
// allowed" on a customer host, which is precisely the silent failure this wave was
// told to avoid.
func TestDeclaredOperationsReachTheirRPC(t *testing.T) {
	ctx := context.Background()
	tokens := []string{"inventory.read", "metrics", "vm.snapshot", "network.write", "cluster.read"}

	cases := []struct {
		method string
		invoke func(*Provider) error
	}{
		{"vm.get", func(p *Provider) error { _, err := p.GetVM(ctx, "vm-1"); return err }},
		{"metrics.get", func(p *Provider) error {
			_, err := p.GetMetrics(ctx, "vm-1", vp.MetricWindow{StepSecond: 30})
			return err
		}},
		{"snapshot.list", func(p *Provider) error { _, err := p.ListSnapshots(ctx, "vm-1"); return err }},
		{"snapshot.create", func(p *Provider) error {
			_, err := p.Snapshot(ctx, "vm-1", vp.SnapshotOptions{Name: "snap-a"})
			return err
		}},
		{"snapshot.revert", func(p *Provider) error { _, err := p.RevertSnapshot(ctx, "vm-1", "snap-1"); return err }},
		{"snapshot.delete", func(p *Provider) error { _, err := p.DeleteSnapshot(ctx, "vm-1", "snap-1"); return err }},
		{"net.create", func(p *Provider) error {
			_, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: "isolated-1"})
			return err
		}},
		{"net.delete", func(p *Provider) error { _, err := p.DeleteNetwork(ctx, "sw-1"); return err }},
		{"cluster.list", func(p *Provider) error { _, err := p.ListClusters(ctx); return err }},
		{"node.state", func(p *Provider) error { _, err := p.NodeState(ctx, "node-1"); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			g := stub(tokens...)
			p := &Provider{id: "agent-1", gateway: g}
			if err := tc.invoke(p); err != nil {
				t.Fatalf("%s against a declaring agent = %v, want nil", tc.method, err)
			}
			if len(g.calls) != 1 || g.calls[0] != tc.method {
				t.Fatalf("RPCs = %v, want [%s]", g.calls, tc.method)
			}
		})
	}
}

// TestGetVMPrefersTheTargetedRPCAndFallsBackOnlyOnUnsupported covers the one place
// where this provider is allowed to answer from the 60 s inventory cache: an agent
// too old to implement vm.get. Any other failure must surface, because serving a
// cached VM after the host reported something else is the stale read the seam exists
// to prevent.
func TestGetVMPrefersTheTargetedRPCAndFallsBackOnlyOnUnsupported(t *testing.T) {
	ctx := context.Background()

	// 0.7.0 agent: the RPC answers with Raw, and the cache is not consulted — the
	// stub's inventory VM is named "cached" and its vm.get answer is not, so the two
	// sources are distinguishable.
	g := stub("inventory.read")
	p := &Provider{id: "agent-1", gateway: g}
	detail, err := p.GetVM(ctx, "vm-1")
	if err != nil {
		t.Fatalf("GetVM = %v, want the vm.get answer", err)
	}
	if detail.Name == "cached" {
		t.Fatal("GetVM answered from the inventory cache instead of the vm.get RPC")
	}
	if len(detail.Raw) == 0 {
		t.Fatal("GetVM dropped the raw Msvm_ComputerSystem projection vm.get exists to deliver")
	}
	if len(g.calls) != 1 || g.calls[0] != "vm.get" {
		t.Fatalf("GetVM RPCs = %v, want [vm.get]", g.calls)
	}

	// An answer with no identity is refused rather than rendered as an empty VM.
	mute := stub("inventory.read")
	mute.silent = true
	if _, err := (&Provider{id: "agent-1", gateway: mute}).GetVM(ctx, "vm-1"); err == nil {
		t.Fatal("GetVM accepted an identity-less vm.get answer, want an error")
	}

	// Pre-0.7.0 agent: "unsupported RPC method" -> the inventory projection, WITHOUT
	// Raw. This is the non-regression guard for the agent deployed today.
	old := stub("inventory.read")
	old.err = vp.ErrUnsupported
	cached, err := (&Provider{id: "agent-1", gateway: old}).GetVM(ctx, "vm-1")
	if err != nil {
		t.Fatalf("GetVM against a pre-0.7.0 agent = %v, want the cached projection", err)
	}
	if cached.ID != "vm-1" || cached.Name != "cached" {
		t.Fatalf("GetVM fallback returned %+v, want the inventory VM", cached.VM)
	}
	if cached.Raw != nil {
		t.Fatalf("GetVM fallback invented a raw document: %s", cached.Raw)
	}

	// A VM the host says does not exist is NOT re-read from the cache.
	missing := stub("inventory.read")
	missing.err = vp.ErrNotFound
	missP := &Provider{id: "agent-1", gateway: missing}
	if _, err := missP.GetVM(ctx, "vm-1"); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("GetVM on a host-reported 404 = %v, want ErrNotFound", err)
	}
}

// TestEmptyTaskIsRefused pins the no-fake-success rule on the RPCs added in this
// wave: Gateway.Call leaves the task untouched when the agent's response carries no
// result, and returning that zero value would show a success banner for an operation
// nothing on the host confirmed.
func TestEmptyTaskIsRefused(t *testing.T) {
	ctx := context.Background()
	g := stub("vm.snapshot", "network.write")
	g.silent = true
	p := &Provider{id: "agent-1", gateway: g}

	if _, err := p.Snapshot(ctx, "vm-1", vp.SnapshotOptions{Name: "snap-a"}); err == nil {
		t.Error("Snapshot accepted a task-less answer, want an error")
	}
	if _, err := p.RevertSnapshot(ctx, "vm-1", "snap-1"); err == nil {
		t.Error("RevertSnapshot accepted a task-less answer, want an error")
	}
	if _, err := p.DeleteSnapshot(ctx, "vm-1", "snap-1"); err == nil {
		t.Error("DeleteSnapshot accepted a task-less answer, want an error")
	}
	if _, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: "sw"}); err == nil {
		t.Error("CreateNetwork accepted a task-less answer, want an error")
	}
	if _, err := p.DeleteNetwork(ctx, "sw-1"); err == nil {
		t.Error("DeleteNetwork accepted a task-less answer, want an error")
	}
}

// TestGetMetricsRefusesAClosedWindow documents the fidelity limit rather than hiding
// it: the agent reads instantaneous formatted perf counters and keeps no history, so
// a window that already ended cannot be answered — and must not be answered with a
// "now" sample that sits outside it.
func TestGetMetricsRefusesAClosedWindow(t *testing.T) {
	ctx := context.Background()
	g := stub("metrics")
	p := &Provider{id: "agent-1", gateway: g}

	past := time.Now().Add(-2 * time.Hour)
	if _, err := p.GetMetrics(ctx, "vm-1", vp.MetricWindow{Since: past.Add(-time.Hour), Until: past}); !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("GetMetrics on a closed window = %v, want ErrUnsupported", err)
	}
	if len(g.calls) != 0 {
		t.Fatalf("a window the agent cannot serve reached it: %v", g.calls)
	}

	// The live callers (api/alarms.go, api/finops.go) build Until = now and issue the
	// call moments later, so a few seconds of skew must still be served.
	open := vp.MetricWindow{Since: time.Now().Add(-5 * time.Minute), Until: time.Now().Add(-3 * time.Second), StepSecond: 10}
	series, err := p.GetMetrics(ctx, "vm-1", open)
	if err != nil {
		t.Fatalf("GetMetrics on a window ending now = %v, want it served", err)
	}
	if series.EntityID != "vm-1" {
		t.Fatalf("GetMetrics returned a series for %q, want vm-1", series.EntityID)
	}
	if len(g.calls) != 1 || g.calls[0] != "metrics.get" {
		t.Fatalf("RPCs = %v, want [metrics.get]", g.calls)
	}

	// An unnamed series means nothing was measured, and must not be rendered as
	// "this VM has no load".
	mute := stub("metrics")
	mute.silent = true
	if _, err := (&Provider{id: "agent-1", gateway: mute}).GetMetrics(ctx, "vm-1", vp.MetricWindow{}); err == nil {
		t.Fatal("GetMetrics accepted a series with no entity, want an error")
	}
}

// TestPowerResetIsNeverForwarded documents the deliberate gap: there is no reset RPC
// on the agent, so reset must fail loudly even when vm.power is declared.
func TestPowerResetIsNeverForwarded(t *testing.T) {
	ctx := context.Background()
	g := stub("inventory.read", "vm.power")
	p := &Provider{id: "agent-1", gateway: g}

	if _, err := p.PowerOp(ctx, "vm-1", vp.PowerReset); !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("PowerOp(reset) = %v, want ErrUnsupported", err)
	}
	if len(g.calls) != 0 {
		t.Fatalf("reset reached the agent: %v", g.calls)
	}
	if _, err := p.PowerOp(ctx, "vm-1", vp.PowerStart); err != nil {
		t.Fatalf("PowerOp(start) with vm.power declared = %v, want nil", err)
	}
	if len(g.calls) != 1 || g.calls[0] != "vm.power" {
		t.Fatalf("PowerOp(start) RPCs = %v, want [vm.power]", g.calls)
	}
}
