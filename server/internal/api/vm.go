package api

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/agentgateway"
	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// vmProviderError maps a vprovider error to the canonical API error, mirroring the
// container side's ErrUnsupported->405 / ErrNotFound->404 / ErrConflict->409 /
// ErrInvalidSpec->422 contract (ADR-UNIHV-002 §"uniform errors"), plus
// "backend not reachable" -> 503.
//
// It also PRESERVES the provider's own explanation. A hypervisor error is written
// by the thing that actually refused the operation ("VM is running; enable force
// removal to power it off first"), and that sentence is the difference between an
// operator fixing the problem in ten seconds and filing a ticket. Only the
// sentinel's own boilerplate is stripped (the envelope code already carries it),
// and the remainder is sanitized by authz.SanitizeMessage.
//
// Errors we cannot classify are returned unchanged on purpose: authz.WriteError
// then logs the real cause against the request id and answers a generic 500. An
// invented status would be a lie of exactly the kind this codebase forbids.
func vmProviderError(err error) error {
	switch {
	case err == nil:
		return nil
	case isAgentUnavailable(err):
		// The request never reached a hypervisor, so 500 would be false and 404
		// would be worse (the VM exists; we simply cannot see it right now).
		return authz.Errorf(authz.ErrUnavailable, agentUnavailableMessage(err))
	case errors.Is(err, vprovider.ErrUnsupported):
		return vmErrorWithDetail(authz.ErrMethodNotAllowed, err, vprovider.ErrUnsupported)
	case errors.Is(err, vprovider.ErrNotFound):
		return vmErrorWithDetail(authz.ErrNotFound, err, vprovider.ErrNotFound)
	case errors.Is(err, vprovider.ErrConflict):
		return vmErrorWithDetail(authz.ErrConflict, err, vprovider.ErrConflict)
	case errors.Is(err, vprovider.ErrInvalidSpec):
		return vmErrorWithDetail(authz.Errorf(authz.ErrValidation, "Invalid specification for this hypervisor."), err, vprovider.ErrInvalidSpec)
	default:
		var rpc *agentgateway.RPCError
		if errors.As(err, &rpc) {
			// The agent refused, but with a message this build does not model.
			// Surface its text (a 500 is honest: we do not know what went wrong)
			// rather than the generic envelope sentence, and let WriteError log
			// the same error against the request id.
			return authz.Errorf(authz.ErrInternal, "Hyper-V agent: "+authz.SanitizeMessage(rpc.Message))
		}
		return err
	}
}

// vmErrorWithDetail returns base carrying the provider's own explanation, or base
// unchanged when the error says nothing the canonical message does not already.
func vmErrorWithDetail(base *authz.APIError, err, sentinel error) error {
	if detail := providerDetail(err, sentinel); detail != "" {
		return authz.Errorf(base, detail)
	}
	return base
}

// providerDetail extracts the operator-facing part of a provider error: the text
// minus the sentinel boilerplate, wherever fmt.Errorf put it —
//
//	"kvm: domain web01: vprovider: entity not found"
//	  -> "kvm: domain web01"                                     (trailing %w)
//	"hyperv agent: vprovider: operation not supported…: the connected agent did
//	 not declare the \"inventory.read\" capability"
//	  -> "hyperv agent: the connected agent did not declare…"     (embedded %w)
//
// The envelope's code already carries what the sentinel says, so repeating it
// only pushes the useful half out of the operator's view. It returns "" when
// nothing but the sentinel is left, and the caller then keeps the canonical
// message instead of echoing "vprovider: entity not found" at the user.
func providerDetail(err, sentinel error) string {
	msg := strings.TrimSpace(err.Error())
	if s := sentinel.Error(); s != "" {
		msg = strings.ReplaceAll(msg, s+": ", "")
		msg = strings.TrimSpace(strings.TrimSuffix(msg, s))
		msg = strings.TrimSpace(strings.TrimSuffix(msg, ":"))
	}
	return authz.SanitizeMessage(msg)
}

// hypervAgentUnavailablePrefix is the stable prefix of hypervagent's unexported
// errUnavailable ("hyperv agent: authoritative inventory unavailable (agent
// disconnected, or no inventory frame received yet)"). That error is a bare
// errors.New with nothing to unwrap, so a prefix match is the only handle the API
// has on it. TEMPORARY: once hypervagent wraps agentgateway.ErrAgentDisconnected
// this constant and its use below must go.
const hypervAgentUnavailablePrefix = "hyperv agent: authoritative inventory unavailable"

// isAgentUnavailable reports whether err means "the Windows Hyper-V agent behind
// this provider cannot serve this request right now", which is a 503 and not a
// 500: Castor is healthy, the agent is not, and retrying later is correct advice.
//
// Two sources, because the provider seam is only half-typed today:
//
//   - agentgateway.ErrAgentDisconnected, returned (wrapped) by Gateway.Call when
//     no live mTLS session owns the agent id. Matched with errors.Is.
//   - hypervagent's errUnavailable, returned by the inventory-backed read methods
//     (ListVMs/ListHosts/ListStorage/ListNetworks), matched by prefix.
func isAgentUnavailable(err error) bool {
	return errors.Is(err, agentgateway.ErrAgentDisconnected) ||
		strings.HasPrefix(err.Error(), hypervAgentUnavailablePrefix)
}

// agentUnavailableMessage says WHICH kind of unavailable this is. The two are not
// interchangeable: "disconnected" is a fact about the mTLS session, while the
// inventory error also covers a connected agent that has not reported yet, and
// telling an operator their agent is down when it is up would send them hunting
// the wrong problem.
func agentUnavailableMessage(err error) string {
	if errors.Is(err, agentgateway.ErrAgentDisconnected) {
		return "The Hyper-V agent for this provider is disconnected. The request was not attempted; retry once the agent reconnects."
	}
	return "No authoritative Hyper-V inventory is available for this provider: the agent is disconnected, or it has connected but not reported yet."
}

// scopeFromProvider derives the RBAC scope from the {providerID} URL param so VM
// actions can be host/provider-scoped (a global grant still matches everything),
// mirroring scopeFromHost on the container side.
func scopeFromProvider(r *http.Request) authz.Scope {
	if id := chi.URLParam(r, "providerID"); id != "" {
		return authz.Scope{Type: "host", ID: id}
	}
	return authz.Scope{Type: "global"}
}

// resolveVMProvider fetches the provider named by {providerID}, or writes 404 —
// except when the id belongs to an enrolled Hyper-V agent that is currently
// disconnected, which is a 503 with that fact stated.
//
// The distinction matters since agent providers are deregistered the moment their
// mTLS session drops (see SetOnDisconnect in cmd/castor/main.go): without it, an
// agent losing its network would tell the operator "Unknown hypervisor provider",
// i.e. "you made that up", instead of "your agent is offline". A provider id for
// an agent IS the agent id (hypervagent.New(agentID, …)), so one lookup in the
// hyperv_agents table separates the two cases.
func (s *Server) resolveVMProvider(w http.ResponseWriter, r *http.Request) (vprovider.HypervisorProvider, bool) {
	id := chi.URLParam(r, "providerID")
	p, ok := s.vreg.Get(id)
	if !ok {
		authz.WriteError(w, r, s.unknownVMProviderError(r, id))
		return nil, false
	}
	return p, true
}

// unknownVMProviderError builds the error for an unregistered provider id.
func (s *Server) unknownVMProviderError(r *http.Request, id string) error {
	if s.store != nil && id != "" {
		// Revoked agents stay 404: they were deliberately removed, so "unknown"
		// is the truth. Only an enrolled, non-revoked agent is "disconnected".
		if a, err := s.store.GetHyperVAgent(r.Context(), id); err == nil && a != nil && a.RevokedAt == 0 {
			return authz.Errorf(authz.ErrUnavailable, "Hyper-V agent "+authz.SanitizeMessage(a.Name)+" is disconnected; its VMs cannot be reached until it reconnects.")
		}
	}
	return authz.Errorf(authz.ErrNotFound, "Unknown hypervisor provider: "+authz.SanitizeMessage(id))
}

// --- unified inventory ---

// UnifiedInventory returns the merged VM + container inventory (the single-pane view).
func (s *Server) UnifiedInventory(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()
	u := s.agg.All(ctx, time.Now().UTC())
	ok(w, u)
}

// --- providers & clusters ---

// VMProviders lists the registered hypervisor providers + their capabilities (so
// the UI greys out unsupported actions pre-flight, like /providers for containers).
func (s *Server) VMProviders(w http.ResponseWriter, r *http.Request) {
	type provInfo struct {
		ID           string   `json:"id"`
		Kind         string   `json:"kind"`
		Capabilities []string `json:"capabilities"`
	}
	out := []provInfo{}
	for _, p := range s.vreg.List() {
		out = append(out, provInfo{ID: p.ID(), Kind: string(p.Kind()), Capabilities: p.Capabilities().Strings()})
	}
	ok(w, out)
}

// VMClusters lists clusters for a provider with their topology-capable flag.
func (s *Server) VMClusters(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	cls, err := p.ListClusters(ctx)
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, cls)
}

// VMClusterTopology returns a cluster's node/placement topology.
func (s *Server) VMClusterTopology(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	top, err := p.GetClusterTopology(ctx, chi.URLParam(r, "clusterID"))
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, top)
}

// --- VM reads ---

// VMs lists the VMs of a provider.
func (s *Server) VMs(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	vms, err := p.ListVMs(ctx, vprovider.ListOptions{
		HostID:    r.URL.Query().Get("host"),
		ClusterID: r.URL.Query().Get("cluster"),
		State:     vprovider.VMState(r.URL.Query().Get("state")),
	})
	if err != nil {
		log.Printf("castor: hypervisor provider=%s operation=list-vms error=%v", p.ID(), err)
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, vms)
}

// VMDetailHandler returns one VM with its raw engine document.
func (s *Server) VMDetailHandler(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	d, err := p.GetVM(ctx, chi.URLParam(r, "vmID"))
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, d)
}

// VMSnapshots lists a VM's snapshots.
func (s *Server) VMSnapshots(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	snaps, err := p.ListSnapshots(ctx, chi.URLParam(r, "vmID"))
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, snaps)
}

// VMMetrics returns a VM's metric series.
func (s *Server) VMMetrics(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	ms, err := p.GetMetrics(ctx, chi.URLParam(r, "vmID"), vprovider.MetricWindow{StepSecond: 30})
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, ms)
}

// VMHosts lists a provider's hosts.
func (s *Server) VMHosts(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	hosts, err := p.ListHosts(ctx)
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, hosts)
}

// VMStorage lists a provider's storage pools/datastores.
func (s *Server) VMStorage(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	sp, err := p.ListStorage(ctx)
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, sp)
}

// VMNetworks lists a provider's networks.
func (s *Server) VMNetworks(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	nets, err := p.ListNetworks(ctx)
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
		return
	}
	ok(w, nets)
}
