package api

import (
	"net/http"
	"sort"
	"time"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// vmProviderError / writeVMError (the provider-error -> API-error mapping) live in
// hverrors.go.

// scopeFromProvider derives the RBAC scope from the {providerID} URL param so VM
// actions can be host/provider-scoped (a global grant still matches everything),
// mirroring scopeFromHost on the container side.
func scopeFromProvider(r *http.Request) authz.Scope {
	if id := pathParam(r, "providerID"); id != "" {
		return authz.Scope{Type: "host", ID: id}
	}
	return authz.Scope{Type: "global"}
}

// resolveVMProvider fetches the provider named by {providerID}, or writes 404.
func (s *Server) resolveVMProvider(w http.ResponseWriter, r *http.Request) (vprovider.HypervisorProvider, bool) {
	id := pathParam(r, "providerID")
	p, ok := s.vreg.Get(id)
	if !ok {
		authz.WriteError(w, r, authz.Errorf(authz.ErrNotFound, "Unknown hypervisor provider: "+id))
		return nil, false
	}
	return p, true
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

// vmProviderInfo is one entry of GET /vm/providers.
type vmProviderInfo struct {
	ID string `json:"id"`
	// Name is the display name of the hypervisor connection that registered this
	// provider (store.HypervisorConn.Name). A provider's id IS its connection id.
	// It falls back to the id for a provider with no connection row.
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Capabilities []string `json:"capabilities"`
}

// VMProviders lists the registered hypervisor providers + their capabilities (so
// the UI greys out unsupported actions pre-flight, like /providers for containers).
func (s *Server) VMProviders(w http.ResponseWriter, r *http.Request) {
	// id -> display name, from the persisted connections (the registry itself only
	// knows provider ids). A store failure degrades to id-as-name, never a 500.
	names := map[string]string{}
	if conns, err := s.store.ListHypervisorConns(r.Context()); err == nil {
		for _, c := range conns {
			names[c.ID] = c.Name
		}
	}
	out := []vmProviderInfo{}
	for _, p := range s.vreg.List() {
		name := names[p.ID()]
		if name == "" {
			name = p.ID()
		}
		out = append(out, vmProviderInfo{ID: p.ID(), Name: name, Kind: string(p.Kind()), Capabilities: p.Capabilities().Strings()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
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
		if reason, unavailable := vmReadUnavailable(err); unavailable {
			writeUnavailableList(w, reason)
			return
		}
		writeVMError(w, r, err)
		return
	}
	okList(w, cls)
}

// VMClusterTopology returns a cluster's node/placement topology.
func (s *Server) VMClusterTopology(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	top, err := p.GetClusterTopology(ctx, pathParam(r, "clusterID"))
	if err != nil {
		writeVMError(w, r, err)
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
		writeVMError(w, r, err)
		return
	}
	okList(w, vms)
}

// VMDetailHandler returns one VM with its raw engine document.
func (s *Server) VMDetailHandler(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	d, err := p.GetVM(ctx, pathParam(r, "vmID"))
	if err != nil {
		writeVMError(w, r, err)
		return
	}
	ok(w, d)
}

// VMSnapshots lists a VM's snapshots. A hypervisor without snapshot support
// answers 200 [] with the X-UniHV-Unavailable reason header (not a 405): "no
// snapshots can exist here" is the honest answer to this read.
func (s *Server) VMSnapshots(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	snaps, err := p.ListSnapshots(ctx, pathParam(r, "vmID"))
	if err != nil {
		if reason, unavailable := vmReadUnavailable(err); unavailable {
			writeUnavailableList(w, reason)
			return
		}
		writeVMError(w, r, err)
		return
	}
	if snaps == nil {
		snaps = []vprovider.Snapshot{}
	}
	ok(w, snaps)
}

// vmMetricsView is GET .../metrics: the provider's series plus an explicit
// availability flag. available=false (with unavailableReason and NO samples)
// means the hypervisor cannot report metrics for this VM right now — e.g. the
// provider has no metrics source or the VM is powered off. samples is always an
// array, never null, and never synthesized.
type vmMetricsView struct {
	EntityID          string                   `json:"entityId"`
	Samples           []vprovider.MetricSample `json:"samples"`
	Available         bool                     `json:"available"`
	UnavailableReason string                   `json:"unavailableReason,omitempty"`
}

// VMMetrics returns a VM's metric series.
func (s *Server) VMMetrics(w http.ResponseWriter, r *http.Request) {
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	vmID := pathParam(r, "vmID")
	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()
	ms, err := p.GetMetrics(ctx, vmID, vprovider.MetricWindow{StepSecond: 30})
	if err != nil {
		if reason, unavailable := vmReadUnavailable(err); unavailable {
			ok(w, vmMetricsView{EntityID: vmID, Samples: []vprovider.MetricSample{}, UnavailableReason: reason})
			return
		}
		writeVMError(w, r, err)
		return
	}
	view := vmMetricsView{EntityID: vmID, Samples: []vprovider.MetricSample{}, Available: true}
	if ms != nil {
		if ms.EntityID != "" {
			view.EntityID = ms.EntityID
		}
		if ms.Samples != nil {
			view.Samples = ms.Samples
		}
	}
	ok(w, view)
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
		writeVMError(w, r, err)
		return
	}
	okList(w, hosts)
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
		writeVMError(w, r, err)
		return
	}
	okList(w, sp)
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
		writeVMError(w, r, err)
		return
	}
	okList(w, nets)
}
