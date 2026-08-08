package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gtek-it/castor/server/internal/agentgateway"
	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// asAPIError fails the test unless err is an *authz.APIError.
func asAPIError(t *testing.T, err error) *authz.APIError {
	t.Helper()
	var ae *authz.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("expected an *authz.APIError, got %T (%v)", err, err)
	}
	return ae
}

// TestVMProviderErrorPreservesProviderText locks the contract this wave restored:
// a hypervisor's own explanation must reach the operator with the right status.
// Previously the status was right only for bare sentinels and the explanation was
// discarded entirely, so "VM is running; enable force removal" arrived as
// 500 "An internal error occurred."
func TestVMProviderErrorPreservesProviderText(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantText   string
	}{
		{
			name:       "wrapped not found keeps the provider context",
			err:        fmt.Errorf("kvm-lab1: domain web01: %w", vprovider.ErrNotFound),
			wantStatus: http.StatusNotFound,
			wantText:   "kvm-lab1: domain web01",
		},
		{
			name:       "bare sentinel keeps the canonical message",
			err:        vprovider.ErrNotFound,
			wantStatus: http.StatusNotFound,
			wantText:   authz.ErrNotFound.Message,
		},
		{
			name:       "agent conflict surfaces the agent sentence",
			err:        agentRPCError(t, "vm.delete", "VM is running; enable force removal to power it off first"),
			wantStatus: http.StatusConflict,
			wantText:   "Hyper-V agent: VM is running; enable force removal to power it off first",
		},
		{
			name:       "agent not-found is 404, not 500",
			err:        agentRPCError(t, "vm.power", "VM not found"),
			wantStatus: http.StatusNotFound,
			wantText:   "Hyper-V agent: VM not found",
		},
		{
			// hypervagent.requireToken wraps the sentinel in the MIDDLE of the
			// sentence; the reason must survive, the boilerplate must not.
			name:       "capability refusal keeps the reason, drops the sentinel",
			err:        fmt.Errorf("hyperv agent: %w: the connected agent did not declare the %q capability", vprovider.ErrUnsupported, "inventory.read"),
			wantStatus: http.StatusMethodNotAllowed,
			wantText:   `hyperv agent: the connected agent did not declare the "inventory.read" capability`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ae := asAPIError(t, vmProviderError(tc.err))
			if ae.Status != tc.wantStatus {
				t.Errorf("status = %d want %d (%s)", ae.Status, tc.wantStatus, ae.Message)
			}
			if ae.Message != tc.wantText {
				t.Errorf("message = %q want %q", ae.Message, tc.wantText)
			}
		})
	}
}

// TestUnavailableAgentIs503 covers both shapes of "the agent cannot serve this":
// the gateway sentinel and the hypervagent inventory error. Neither is a 500 —
// Castor is fine, the agent is not — and the two must not claim the same cause.
func TestUnavailableAgentIs503(t *testing.T) {
	gatewayErr := fmt.Errorf("agent gateway: agent-1 rpc %q: %w", "vm.power", agentgateway.ErrAgentDisconnected)
	// The error hypervagent's read methods return today (unexported there, matched
	// by prefix in isAgentUnavailable).
	providerErr := errors.New("hyperv agent: authoritative inventory unavailable (agent disconnected, or no inventory frame received yet)")

	for _, err := range []error{gatewayErr, providerErr} {
		ae := asAPIError(t, vmProviderError(err))
		if ae.Status != http.StatusServiceUnavailable {
			t.Errorf("%v mapped to %d, want 503", err, ae.Status)
		}
		if ae.Code != "unavailable" {
			t.Errorf("code = %q want unavailable", ae.Code)
		}
	}
	// The session-level failure may assert "disconnected"; the inventory-level one
	// may not, because a connected agent that has not reported yet lands there too.
	if !strings.Contains(vmProviderError(gatewayErr).(*authz.APIError).Message, "disconnected") {
		t.Error("gateway sentinel should state that the agent is disconnected")
	}
	if msg := vmProviderError(providerErr).(*authz.APIError).Message; !strings.Contains(msg, "not reported yet") {
		t.Errorf("inventory error must not claim a certain cause; got %q", msg)
	}
}

// TestUnclassifiedProviderErrorStaysInternal proves we do not invent a status for
// an error we do not understand: it is returned unchanged so authz.WriteError
// logs it against the request id and answers a generic 500.
func TestUnclassifiedProviderErrorStaysInternal(t *testing.T) {
	err := errors.New("libvirt: connection reset by peer")
	if got := vmProviderError(err); got != err {
		t.Fatalf("unclassified error was rewritten to %v; it must pass through", got)
	}
	if mapError(err) != authz.ErrInternal {
		t.Errorf("mapError should answer a generic 500 for an unclassified error")
	}
}

// agentRPCError builds the error Gateway.Call produces for an agent "error"
// response frame that carries no machine-readable code (today's agents), i.e. the
// classification comes from the message text.
func agentRPCError(t *testing.T, method, message string) error {
	t.Helper()
	return &agentgateway.RPCError{AgentID: "agent-1", Method: method, Message: message}
}
