// Package api wires the chi router and the REST/WebSocket handlers. Handlers
// here NEVER import the docker/k8s SDKs directly — reads come from the cache
// snapshot and mutations go through the provider.Registry / cache.Manager.
package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/gtek-it/castor/server/internal/alarms"
	"github.com/gtek-it/castor/server/internal/agentgateway"
	"github.com/gtek-it/castor/server/internal/authz"
	bk "github.com/gtek-it/castor/server/internal/backup"
	"github.com/gtek-it/castor/server/internal/cache"
	"github.com/gtek-it/castor/server/internal/config"
	"github.com/gtek-it/castor/server/internal/inventory"
	"github.com/gtek-it/castor/server/internal/migrate"
	"github.com/gtek-it/castor/server/internal/provider"
	"github.com/gtek-it/castor/server/internal/replication"
	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// Server bundles the dependencies shared by all handlers.
type Server struct {
	cfg     *config.Config
	store   *store.Store
	authz   *authz.Deps
	guard   *authz.Guard
	manager *cache.Manager
	reg     *provider.Registry

	// UniHV VM domain: the hypervisor provider registry and the unified
	// (VM + container) inventory aggregator. vreg may be empty (no hypervisors
	// configured); agg is always set (it tolerates nil domains).
	vreg   *vprovider.Registry
	agg    *inventory.Aggregator
	migEng *migrate.Engine
	// replEng drives cross-hypervisor VM replication (DR): scheduled V2V cycles +
	// RPO tracking + failover. It reuses the V2V migrate pipeline under the hood.
	replEng *replication.Engine
	// alarmEng drives vSphere-style threshold ALARMS: a ticker evaluates user
	// definitions over the unified inventory/metrics, raises/clears stateful
	// instances and fires notification channels. Started in StartAlarmEngine.
	alarmEng *alarms.Engine
	// backupEng drives scheduled VM BACKUPS (Lot 5B): snapshot -> export -> store to
	// a storage backend, with retention pruning + restore. Scheduling starts in
	// LoadVMBackupPolicies (called from main after providers are registered).
	backupEng *bk.Engine
	// netDevs is the live PHYSICAL-network device cache (OVS / SNMP switches /
	// HAProxy load balancers): a fast in-memory map of connected handles keyed by
	// device id — the network-domain twin of provider.Registry. Populated at boot
	// by LoadNetworkDevices and on enrollment (CreateNetworkDevice); read by the
	// VLAN / load-balancer / topology handlers. See network_physical.go.
	netDevs *networkDeviceCache
	agents  *agentgateway.Manager
}

// SetAgentManager enables the Hyper-V agent administration routes. The
// enrollment and mTLS connection endpoints remain isolated on the dedicated
// gateway listener rather than the browser/API listener.
func (s *Server) SetAgentManager(m *agentgateway.Manager) { s.agents = m }

// NewServer constructs the API server. vreg is the hypervisor registry (may be an
// empty registry); it is wired into the unified inventory aggregator alongside the
// container cache.
func NewServer(cfg *config.Config, st *store.Store, az *authz.Deps, guard *authz.Guard, mgr *cache.Manager, reg *provider.Registry, vreg *vprovider.Registry) *Server {
	if vreg == nil {
		vreg = vprovider.NewRegistry()
	}
	s := &Server{
		cfg:     cfg,
		store:   st,
		authz:   az,
		guard:   guard,
		manager: mgr,
		reg:     reg,
		vreg:    vreg,
	}
	s.agg = inventory.New(vreg, containerSnapshotAdapter{mgr: mgr})
	// nil converter -> the strict qemu-img converter. There is no passthrough
	// fallback any more: without qemu-img the conversion errors instead of copying
	// the bytes through unchanged and calling the result a converted disk.
	s.migEng = migrate.New(vreg, nil)
	// Replication engine reuses the SAME converter selection as the V2V engine and
	// persists per-policy DR summaries to the store. Scheduling starts in
	// LoadReplicationPolicies (called from main after providers are registered).
	s.replEng = replication.New(vreg, nil, st)
	// Alarms engine: evaluates threshold rules over the unified inventory + per-VM/
	// host metrics. The store adapter bridges the durable alarm tables; the metrics
	// adapter resolves the latest metric sample via the hypervisor registry.
	s.alarmEng = alarms.New(
		s.agg,
		alarmMetricsAdapter{vreg: vreg},
		alarmStoreAdapter{st: st, secretKey: cfg.SecretKey},
		alarms.NewHTTPNotifier(cfg),
		30*time.Second,
	)
	// Backup engine (Lot 5B): snapshot -> export -> encrypt -> store to a storage
	// backend. Resolves storage backends (opening sealed secrets) + persists backup
	// rows via the API adapters; reuses the qemu-img converter.
	//
	// It is constructed WITHOUT an encryption key and refuses every backup until one
	// is installed (bk.ErrEncryptionKeyMissing) rather than shipping a plaintext
	// qcow2 to S3/Azure/NFS. LoadVMBackupPolicies — called from main after providers
	// are registered — installs the sealed key from the settings table and starts the
	// scheduler.
	s.backupEng = bk.New(vreg, backupBackendResolver{s: s}, backupRecorder{s: s}, nil, store.NewUUID)
	// Physical-network device cache (OVS / SNMP switches / HAProxy). Pre-initialized
	// here; filled by LoadNetworkDevices at boot and by CreateNetworkDevice on enroll.
	s.netDevs = newNetworkDeviceCache()
	return s
}

// containerSnapshotAdapter adapts the container cache.Manager to the inventory
// package's ContainerSnapshots interface, keeping inventory decoupled from cache
// internals. In V1 the container cache models a single "local" host.
type containerSnapshotAdapter struct{ mgr *cache.Manager }

func (a containerSnapshotAdapter) ContainerHostSnapshots() []inventory.ContainerHostSnapshot {
	if a.mgr == nil {
		return nil
	}
	snap, ok := a.mgr.Store().Get("local")
	if !ok {
		return nil
	}
	return []inventory.ContainerHostSnapshot{{
		HostID:    "local",
		Workloads: snap.Workloads,
		Swarm:     snap.Swarm,
		Kube:      snap.Kube,
		Degraded:  snap.Degraded,
	}}
}

// maxBodyBytes caps request bodies to a sane size (anti-DoS).
const maxBodyBytes = 1 << 20 // 1 MiB

// decodeJSON strictly decodes a JSON request body into dst, enforcing the body
// size cap and rejecting unknown fields and trailing data.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if err == io.EOF {
			return authz.Errorf(authz.ErrValidation, "Request body is empty.")
		}
		return authz.Errorf(authz.ErrValidation, "Invalid request body: "+err.Error())
	}
	// Ensure there is no trailing JSON.
	if dec.More() {
		return authz.Errorf(authz.ErrValidation, "Unexpected trailing data in request body.")
	}
	return nil
}

// noContent writes a 204 with no-store.
func noContent(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// ok writes a 200 JSON response.
func ok(w http.ResponseWriter, v any) { authz.WriteJSON(w, http.StatusOK, v) }

// created writes a 201 JSON response.
func created(w http.ResponseWriter, v any) { authz.WriteJSON(w, http.StatusCreated, v) }

// ActionResult is the body for a successful mutating action.
type ActionResult struct {
	OK bool `json:"ok"`
}

// contextWithTimeout derives a timeout context from the request.
func contextWithTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}

// readPlainLines reads newline-delimited text and invokes fn per line (no
// stdcopy demux). Used for K8s logs, which are already plain text.
func readPlainLines(rc io.Reader, fn func(line string)) {
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		fn(sc.Text())
	}
}
