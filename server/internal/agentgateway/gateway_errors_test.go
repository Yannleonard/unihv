package agentgateway

import (
	"errors"
	"testing"

	"github.com/gtek-it/castor/server/internal/vprovider"
)

// TestRPCErrorCarriesSentinelAndText proves the property the API layer depends on:
// an error frame from the agent produces an error that (a) still contains the
// agent's own sentence and (b) matches a vprovider sentinel via errors.Is. Before
// this, Call returned an untyped fmt.Errorf string, so every agent refusal became
// HTTP 500 "An internal error occurred."
func TestRPCErrorCarriesSentinelAndText(t *testing.T) {
	cases := []struct {
		name     string
		code     string
		message  string
		sentinel error
	}{
		// Machine-readable code: authoritative, no text matching involved.
		{"code wins", "not_found", "anything at all", vprovider.ErrNotFound},
		{"code conflict", "conflict", "busy", vprovider.ErrConflict},
		{"code invalid", "invalid_spec", "nope", vprovider.ErrInvalidSpec},
		{"code unsupported", "unsupported", "nope", vprovider.ErrUnsupported},
		{"code unavailable", "unavailable", "agent shutting down", ErrAgentDisconnected},
		// Legacy agents (no code): the literal strings they emit today.
		{"legacy vm missing", "", "VM not found", vprovider.ErrNotFound},
		{"legacy delete missing", "", "Hyper-V deletion failed: VM 'web01' was not found", vprovider.ErrNotFound},
		{"legacy running", "", "Hyper-V deletion failed: VM is running; enable force removal to power it off first", vprovider.ErrConflict},
		{"legacy bad params", "", "invalid vm.power parameters", vprovider.ErrInvalidSpec},
		{"legacy missing disk", "", "Hyper-V provisioning failed: Source VHDX not found: D:\\VMs\\web01.vhdx", vprovider.ErrInvalidSpec},
		{"legacy unsupported", "", "clusters are not supported by this standalone Hyper-V agent", vprovider.ErrUnsupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := newRPCError("agent-1", "vm.delete", tc.code, tc.message)
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("errors.Is(%q/%q) did not match the expected sentinel; got %v", tc.code, tc.message, err.Unwrap())
			}
			if err.Message != tc.message {
				t.Errorf("agent message was altered: got %q want %q", err.Message, tc.message)
			}
			if err.Method != "vm.delete" || err.AgentID != "agent-1" {
				t.Errorf("lost correlation data: method=%q agent=%q", err.Method, err.AgentID)
			}
		})
	}
}

// TestUnclassifiableAgentErrorStaysUnclassified is the no-fake-success half: an
// agent message we do not model must NOT be assigned a status. It stays
// unclassified so the API answers a logged 500 rather than a confident 404.
func TestUnclassifiableAgentErrorStaysUnclassified(t *testing.T) {
	for _, message := range []string{
		"Hyper-V returned an unexpected WMI result",
		"the host is in an inconsistent state",
	} {
		err := newRPCError("agent-1", "vm.power", "", message)
		if err.Classified() {
			t.Errorf("message %q was classified as %v; unmodelled messages must stay unclassified", message, errors.Unwrap(err))
		}
		if errors.Is(err, vprovider.ErrNotFound) || errors.Is(err, vprovider.ErrConflict) {
			t.Errorf("message %q matched a sentinel it should not", message)
		}
	}
	// An unknown machine code must not silently fall back to text matching: a
	// protocol mismatch is not an invitation to guess.
	err := newRPCError("agent-1", "vm.power", "teapot", "VM not found")
	if err.Classified() {
		t.Errorf("unknown code %q was classified as %v", err.Code, err.Unwrap())
	}
}

// TestCallWithoutSessionIsDisconnectedSentinel proves a call made while no agent
// session exists reports "disconnected" (mapped to 503) and not a generic error.
func TestCallWithoutSessionIsDisconnectedSentinel(t *testing.T) {
	g := &Gateway{sessions: map[string]*agentSession{}, inventory: map[string]Inventory{}}
	err := g.Call(t.Context(), "agent-1", "vm.power", nil, nil)
	if !errors.Is(err, ErrAgentDisconnected) {
		t.Fatalf("Call without a session = %v, want ErrAgentDisconnected", err)
	}
}
