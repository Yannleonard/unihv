package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/cache"
	"github.com/gtek-it/castor/server/internal/provider"
	"github.com/gtek-it/castor/server/internal/provider/docker"
)

type providerView struct {
	ID           string   `json:"id"`
	Kind         string   `json:"kind"`
	Capabilities []string `json:"capabilities"`
	// Available is false for a container provider (Docker/Swarm) whose engine is
	// not connected: it then advertises NO capability, so the UI never offers an
	// action that can only fail. Message says why.
	Available bool   `json:"available"`
	Message   string `json:"message,omitempty"`
}

// Providers returns the registered providers and their capabilities. The UI
// greys out a write action iff the owning provider lacks the matching cap.
func (s *Server) Providers(w http.ResponseWriter, r *http.Request) {
	provs := s.reg.List()
	_, _, engineConnected, engineMessage := s.localEngineStatus(cache.HostID)
	out := make([]providerView, 0, len(provs))
	for _, p := range provs {
		caps, available, message := p.Capabilities().Strings(), true, ""
		if k := p.Kind(); (k == provider.KindDocker || k == provider.KindSwarm) && !engineConnected {
			caps, available, message = nil, false, engineMessage
		}
		if caps == nil {
			caps = []string{}
		}
		out = append(out, providerView{
			ID:           p.ID(),
			Kind:         string(p.Kind()),
			Capabilities: caps,
			Available:    available,
			Message:      message,
		})
	}
	ok(w, out)
}

// Host engine statuses (hostView.Status for the local host).
const (
	hostStatusConnected    = "connected"     // the container engine answered the last poll
	hostStatusNotConnected = "not_connected" // no container engine has answered since startup (none installed/running)
	hostStatusDown         = "down"          // the engine was reachable and stopped answering (stale data served)
)

// msgNoEngine is the neutral explanation shown for a host without a container
// engine — an expected state on hypervisor-only deployments, not an error.
const msgNoEngine = "No container engine (Docker) is connected on this host. Container features are unavailable; hypervisor features are not affected."

// localEngineStatus derives the local host's status/degraded/message from the
// cache's engine state.
func (s *Server) localEngineStatus(hostID string) (status string, degraded bool, connected bool, message string) {
	es := s.manager.Store().EngineState(hostID)
	switch {
	case es.Connected:
		noteEngineReachable()
		return hostStatusConnected, false, true, ""
	case es.EverConnected:
		return hostStatusDown, true, false, "The container engine (Docker) stopped answering; showing the last known state."
	default:
		return hostStatusNotConnected, false, false, msgNoEngine
	}
}

type hostView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	Connection  string   `json:"connection"`
	Status      string   `json:"status"`
	ProviderIDs []string `json:"providerIds"`
	// Degraded is true ONLY when a previously reachable engine stopped answering.
	Degraded bool `json:"degraded"`
	// EngineConnected: the container engine answered the last poll. With
	// status=not_connected this is the normal "no Docker here" state.
	EngineConnected bool `json:"engineConnected"`
	// EngineMessage explains a not-connected/down engine in plain words.
	EngineMessage string             `json:"engineMessage,omitempty"`
	Engine        *docker.EngineInfo `json:"engine,omitempty"`
}

// Hosts returns registered hosts with live status and the providers they own.
func (s *Server) Hosts(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.store.ListHosts(r.Context())
	if err != nil {
		writeMapped(w, r, err)
		return
	}
	providerIDs := make([]string, 0)
	for _, p := range s.reg.List() {
		providerIDs = append(providerIDs, p.ID())
	}

	out := make([]hostView, 0, len(hosts))
	for _, h := range hosts {
		status := h.Status
		degraded := false
		engineConnected, engineMessage := false, ""
		var engine *docker.EngineInfo
		if h.ID == cache.HostID {
			status, degraded, engineConnected, engineMessage = s.localEngineStatus(h.ID)
			if snap, ok := s.manager.Store().Get(h.ID); ok {
				engine = snap.Engine
			}
		}
		out = append(out, hostView{
			ID:              h.ID,
			Name:            h.Name,
			Kind:            h.Kind,
			Connection:      h.Connection,
			Status:          status,
			ProviderIDs:     providerIDs,
			Degraded:        degraded,
			EngineConnected: engineConnected,
			EngineMessage:   engineMessage,
			Engine:          engine,
		})
	}
	ok(w, out)
}

// HostDetail returns one host plus summary counts derived from the cache.
func (s *Server) HostDetail(w http.ResponseWriter, r *http.Request) {
	hostID := chi.URLParam(r, "hostID")
	h, err := s.store.GetHost(r.Context(), hostID)
	if err != nil {
		writeMapped(w, r, err)
		return
	}

	snap, _ := s.manager.Store().Get(hostID)
	running := 0
	for _, wl := range snap.Workloads {
		if wl.State == "running" {
			running++
		}
	}
	summary := map[string]any{
		"containers": len(snap.Workloads),
		"running":    running,
		"images":     len(snap.Images),
		"networks":   len(snap.Networks),
		"volumes":    len(snap.Volumes),
		"swarmTasks": len(snap.Swarm),
		"k8sPods":    len(snap.Kube),
	}

	providerIDs := make([]string, 0)
	for _, p := range s.reg.List() {
		providerIDs = append(providerIDs, p.ID())
	}

	status, degraded, engineConnected, engineMessage := h.Status, false, false, ""
	if hostID == cache.HostID {
		status, degraded, engineConnected, engineMessage = s.localEngineStatus(hostID)
	}
	authz.WriteJSON(w, http.StatusOK, map[string]any{
		"id":              h.ID,
		"name":            h.Name,
		"kind":            h.Kind,
		"connection":      h.Connection,
		"status":          status,
		"providerIds":     providerIDs,
		"degraded":        degraded,
		"engineConnected": engineConnected,
		"engineMessage":   engineMessage,
		"summary":         summary,
		"engine":          snap.Engine,
	})
}
