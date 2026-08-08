package hypervagent

import (
	"context"
	"errors"
	"testing"

	"github.com/gtek-it/castor/server/internal/agentgateway"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// stubGateway declares exactly the hello tokens a test names, so the token ->
// capability mapping can be asserted without a live mTLS agent session. It records
// every RPC so a test can prove that a gated operation never reached the wire.
type stubGateway struct {
	declared map[string]bool
	calls    []string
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
	return agentgateway.Inventory{}, true
}
func (s *stubGateway) Call(_ context.Context, _, method string, _ any, _ any) error {
	s.calls = append(s.calls, method)
	return nil
}

// TestCapabilitiesFollowDeclaredHelloTokens pins the whole matrix, so an extra bit
// creeping back in (notably CapStorageWrite / CapPowerReset, which have no code
// behind them) fails here instead of greying-in a button that answers 405.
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
			// The full hello of server/cmd/hyperv-agent/main_windows.go (0.6.0).
			name:   "agent 0.6.0 declares the full set",
			tokens: []string{"inventory.read", "vm.power", "vm.create", "vm.delete", "iso.cache", "console.native"},
			want: inventoryBits | powerBits | vp.CapCreateVM | vp.CapDeleteVM |
				vp.CapConsole | vp.CapNativeConsole | vp.CapSharedISO,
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
