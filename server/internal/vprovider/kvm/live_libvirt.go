// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
//
// live_libvirt.go is the REAL libvirt backend. It is PURE Go (it speaks the
// libvirt RPC wire protocol over a socket via github.com/digitalocean/go-libvirt,
// no cgo) so it compiles everywhere and carries NO build tag — the distroless,
// CGO_ENABLED=0 Linux image (D-005 / D-007) stays intact. It satisfies the
// existing libvirtBackend seam (kvm.go) so the pure-Go normalization core in
// kvm.go / libvirt.go is reused verbatim against a real libvirtd.
//
// Official libvirt API surface used (via go-libvirt, 1:1 with libvirt's C API):
//
//	connection : New + Connect / Disconnect, ConnectGetLibVersion
//	host       : ConnectGetHostname, NodeGetInfo
//	inventory  : ConnectListAllDomains, DomainGetState, DomainGetInfo,
//	             DomainGetXMLDesc (parsed for vCPU/mem/disks/NICs/firmware),
//	             ConnectListAllStoragePools + StoragePoolGetInfo +
//	             StoragePoolGetXMLDesc, ConnectListAllNetworks + NetworkGetXMLDesc
//	lifecycle  : DomainCreate, DomainShutdown/DomainDestroy, DomainReset,
//	             DomainSuspend, DomainResume, DomainDefineXML, DomainUndefineFlags,
//	             DomainSetVcpusFlags, DomainSetMemoryFlags
//	snapshots  : DomainSnapshotCreateXML, DomainListAllSnapshots,
//	             DomainRevertToSnapshot
//	migrate    : DomainMigratePerform3Params (URI-based live/offline migration)
//
// The libvirtBackend seam methods are synchronous and DO NOT return errors (they
// mirror an in-memory model). The live backend therefore performs the RPC eagerly,
// records the last transport error, and flips healthy()→false on a hard transport
// failure so HealthCheck surfaces it. Read methods refresh a cached snapshot of
// libvirt objects keyed by UUID so getDomain/getNode resolve native handles for
// the write path.
package kvm

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// liveBackend is the real, pure-Go libvirt RPC backend.
type liveBackend struct {
	endpoint string
	// driverURI is the libvirt driver URI opened on the connection ("" = the default
	// qemu:///system). "test:///default" selects libvirt's official in-memory TEST
	// driver, which implements the full API without a hypervisor.
	driverURI string
	// virtType is the <domain type='...'> this driver accepts ("kvm", or "test").
	virtType string
	// virtNote is a human-readable caveat about virtType (e.g. no KVM acceleration),
	// surfaced by HealthCheck / ListHosts / HostDetails.
	virtNote string
	// es / cfg are the parsed endpoint and the resolved connection options.
	es  endpointSpec
	cfg LiveConfig
	// vncListen is the listen address rendered into new domains' <graphics>.
	vncListen string

	// closedCh is closed by close(); kick wakes the connection supervisor; gen counts
	// connections (it changes on every reconnect).
	closed   bool
	closedCh chan struct{}
	kick     chan struct{}
	gen      int

	// capsMu guards the cached domain capabilities (per machine type).
	capsMu    sync.Mutex
	capsCache map[string]*domCaps

	mu       sync.RWMutex
	l        *libvirt.Libvirt
	conn     net.Conn
	ver      string
	nodeID   string // logical host id == hostname (KVM has no native host id)
	healthOK bool
	lastErr  error

	// handle cache: UUID(string) -> libvirt native handle, refreshed on list.
	domHandles  map[string]libvirt.Domain
	poolHandles map[string]libvirt.StoragePool
	netHandles  map[string]libvirt.Network
}

// NewLive constructs a Provider backed by a REAL libvirt connection at endpoint.
// endpoint is a unix socket path (default /var/run/libvirt/libvirt-sock when
// empty), "tcp://host:port" for libvirt's plain TCP transport, or
// "tls://host:16514" for its TLS transport (see LiveConfig / parseEndpointSpec for
// the options).
func NewLive(endpoint string) (*Provider, error) {
	return NewLiveWithID("kvm-live", endpoint)
}

// NewLiveWithID is like NewLive but uses the given provider id, so the connection-
// management layer can key the registry by the connection id (multiple libvirt
// endpoints then coexist without colliding on a fixed id).
func NewLiveWithID(id, endpoint string) (*Provider, error) {
	return NewLiveWithConfig(id, LiveConfig{Endpoint: endpoint})
}

// NewLiveWithConfig is NewLiveWithID with explicit connection options (TLS
// material, virt type, console listen address).
func NewLiveWithConfig(id string, cfg LiveConfig) (*Provider, error) {
	be, err := newLiveBackendCfg(cfg)
	if err != nil {
		return nil, err
	}
	// The live backend additionally services the extension contracts against the
	// real libvirt API, so the live provider advertises those capability bits on top
	// of FullCaps. The sim-backed kvm.New keeps plain FullCaps (no extBackend).
	caps := LiveCaps
	// Host-to-host migration is implemented but not validated against a second host:
	// it is only reachable when the operator opts in explicitly.
	if v := os.Getenv("UNIHV_KVM_ENABLE_HOST_MIGRATE"); v == "1" || strings.EqualFold(v, "true") {
		caps |= vp.CapHostMigrate
	}
	return New(id, WithBackend(be), WithCaps(caps)), nil
}

// LiveCaps is FullCaps plus the extension capability bits the REAL libvirt backend
// fulfils (each one is exercised by a test against libvirt's test driver and/or a
// real qemu driver).
//
// CapMigrate is REMOVED: a live KVM provider is ONE libvirt connection to ONE
// host, so there is no second node to migrate to. Advertising it made MigrateVM
// (and host evacuation) report success while the VM never moved. CapHostMigrate
// (migration to another libvirt host by URI) is implemented but NOT advertised:
// it has not been validated end to end against a second host.
const LiveCaps = (FullCaps &^ vp.CapMigrate) | vp.CapConsole | vp.CapNetworkWrite | vp.CapStorageWrite | vp.CapHotPlug |
	vp.CapGuestAgent | vp.CapDiskResize | vp.CapResourceControl | vp.CapDiskQoS | vp.CapStorageMigrate |
	vp.CapDiskImport | liveExtraCaps

// newLiveBackend dials libvirt and runs the RPC handshake.
func newLiveBackend(endpoint string) (*liveBackend, error) {
	return newLiveBackendCfg(LiveConfig{Endpoint: endpoint})
}

// newLiveBackendCfg dials libvirt, runs the RPC handshake, detects the virt type
// and starts the connection supervisor (keepalive + automatic reconnect).
func newLiveBackendCfg(cfg LiveConfig) (*liveBackend, error) {
	es, err := cfg.resolve()
	if err != nil {
		return nil, err
	}
	be := &liveBackend{
		endpoint:    cfg.Endpoint,
		driverURI:   es.driverURI,
		es:          es,
		cfg:         cfg,
		closedCh:    make(chan struct{}),
		kick:        make(chan struct{}, 1),
		capsCache:   map[string]*domCaps{},
		domHandles:  map[string]libvirt.Domain{},
		poolHandles: map[string]libvirt.StoragePool{},
		netHandles:  map[string]libvirt.Network{},
	}
	if err := be.connectOnce(); err != nil {
		return nil, err
	}
	l := be.l
	be.virtType, be.virtNote = detectVirtType(l, es.driverURI, cfg.VirtType)
	// Console listen address: explicit, else loopback when libvirt is local to this
	// process (the console proxy runs next to it), else all interfaces (the proxy
	// reaches the hypervisor over the network; the console is password protected).
	be.vncListen = cfg.VNCListen
	if be.vncListen == "" {
		if isLoopbackHost(es.host()) {
			be.vncListen = "127.0.0.1"
		} else {
			be.vncListen = "0.0.0.0"
		}
	}
	// Cache version + hostname (the logical node id).
	if v, err := l.ConnectGetLibVersion(); err == nil {
		be.ver = "libvirt-" + formatLibVersion(v)
	}
	if hn, err := l.ConnectGetHostname(); err == nil {
		be.nodeID = hn
	}
	if be.nodeID == "" {
		be.nodeID = "kvm-host"
	}
	go be.supervise()
	return be, nil
}

// endpointHost extracts the reachable host from a libvirt endpoint for use as the
// console host (so guacd dials a host it can actually reach). Returns "" for unix
// sockets / local connections (the caller then uses loopback/nodeID).
func endpointHost(endpoint string) string {
	es, err := parseEndpointSpec(endpoint)
	if err != nil || es.transport == "unix" {
		return "" // unix socket: VNC is local to the libvirt host
	}
	host := es.host()
	if host == "" || host == "127.0.0.1" || host == "localhost" {
		return ""
	}
	return host
}

// parseEndpoint maps an endpoint string to a net.Dial (network, address) pair.
// "" or an absolute path -> unix socket; "tcp://h:p", "tls://h:p" or "h:p" -> tcp.
func parseEndpoint(endpoint string) (network, addr string) {
	es, err := parseEndpointSpec(endpoint)
	if err != nil || es.transport == "unix" {
		return "unix", es.addr
	}
	return "tcp", es.addr
}

func formatLibVersion(v uint64) string {
	// libvirt encodes version as major*1000000 + minor*1000 + release.
	major := v / 1000000
	minor := (v % 1000000) / 1000
	rel := v % 1000
	return fmt.Sprintf("%d.%d.%d", major, minor, rel)
}

// fail records a transport error. A hard transport failure (connection-level)
// marks the backend unhealthy and wakes the supervisor, which probes the socket
// and reconnects if it is dead; logical libvirt errors (ErrNoDomain, etc.) do not.
func (b *liveBackend) fail(err error) {
	if err == nil {
		return
	}
	transport := isTransportError(err)
	b.mu.Lock()
	b.lastErr = err
	if transport {
		b.healthOK = false
	}
	b.mu.Unlock()
	if transport {
		b.kickSupervisor()
	}
}

// isTransportError reports a connection-level failure (not a logical libvirt
// API error which carries a libvirt.Error code).
func isTransportError(err error) bool {
	var le libvirt.Error
	return !errorAs(err, &le)
}

// --- connection ---

func (b *liveBackend) version() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.ver
}

func (b *liveBackend) healthy() bool {
	b.mu.RLock()
	l, closed := b.l, b.closed
	b.mu.RUnlock()
	if closed || l == nil || !l.IsConnected() {
		b.kickSupervisor()
		return false
	}
	// Active probe: a cheap RPC, bounded in time, confirms the peer still answers
	// (a dead peer is disconnected so the supervisor reconnects).
	b.probe(l)
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.l == l && b.healthOK
}

// healthNote is a caveat surfaced next to the version (e.g. no KVM acceleration).
func (b *liveBackend) healthNote() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.virtNote
}

func (b *liveBackend) close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	close(b.closedCh)
	l, conn := b.l, b.conn
	b.l, b.conn = nil, nil
	b.healthOK = false
	b.mu.Unlock()
	if l != nil && l.IsConnected() {
		_ = l.Disconnect()
	}
	if conn != nil {
		// Disconnect already closes the socket; a second close is not an error.
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) && !strings.Contains(err.Error(), "use of closed") {
			return err
		}
	}
	return nil
}

// --- inventory ---

func (b *liveBackend) listNodes() []*libvirtNode {
	out, _ := b.listNodesE()
	return out
}

// listNodesE is listNodes with the failure reported instead of an empty list.
func (b *liveBackend) listNodesE() ([]*libvirtNode, error) {
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	b.mu.RLock()
	nodeID := b.nodeID
	ver := b.ver
	note := b.virtNote
	b.mu.RUnlock()
	// NodeGetInfo: memory in KiB, cpus, mhz. KVM has one logical host == hostname.
	_, memKiB, cpus, mhz, _, _, _, _, err := l.NodeGetInfo()
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	if note != "" {
		ver += " (qemu TCG: no KVM acceleration)"
	}
	n := &libvirtNode{
		ID:       nodeID,
		Name:     nodeID,
		Online:   true,
		CPUs:     int(cpus),
		MHz:      int(mhz),
		MemoryKB: int64(memKiB),
		Version:  ver,
	}
	n.UsedKB = b.nodeUsedKiB(l)
	return []*libvirtNode{n}, nil
}

// nodeUsedKiB returns the host's used memory (total - free - buffers - cached), 0
// when the driver does not report it.
func (b *liveBackend) nodeUsedKiB(l *libvirt.Libvirt) int64 {
	params, _, err := l.NodeGetMemoryStats(0, int32(libvirt.NodeMemoryStatsAllCells), 0)
	if err != nil {
		return 0
	}
	var total, free, buffers, cached uint64
	for _, p := range params {
		switch p.Field {
		case "total":
			total = p.Value
		case "free":
			free = p.Value
		case "buffers":
			buffers = p.Value
		case "cached":
			cached = p.Value
		}
	}
	if used := int64(total) - int64(free) - int64(buffers) - int64(cached); used > 0 {
		return used
	}
	return 0
}

func (b *liveBackend) getNode(id string) (*libvirtNode, bool) {
	for _, n := range b.listNodes() {
		if n.ID == id {
			return n, true
		}
	}
	return nil, false
}

func (b *liveBackend) listDomains() []*libvirtDomain {
	out, _ := b.listDomainsE()
	return out
}

// listDomainsE lists every domain, or reports why it could not: a broken
// connection must never look like "this host has no VM".
func (b *liveBackend) listDomainsE() ([]*libvirtDomain, error) {
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	b.mu.RLock()
	nodeID := b.nodeID
	b.mu.RUnlock()
	// ConnectListAllDomains(NeedResults=1, Flags=0) -> all domains (active+inactive).
	doms, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	out := make([]*libvirtDomain, 0, len(doms))
	handles := make(map[string]libvirt.Domain, len(doms))
	for _, d := range doms {
		ld := b.describeDomain(l, d, nodeID)
		if ld == nil {
			// The domain vanished between the listing and its description (deleted
			// concurrently) — unless the connection itself just died.
			if !l.IsConnected() {
				return nil, b.connErr()
			}
			continue
		}
		handles[ld.UUID] = d
		out = append(out, ld)
	}
	b.mu.Lock()
	b.domHandles = handles
	b.mu.Unlock()
	return out, nil
}

// describeDomain fuses DomainGetState + DomainGetInfo + DomainGetXMLDesc into the
// libvirtDomain the core normalizes.
func (b *liveBackend) describeDomain(l *libvirt.Libvirt, d libvirt.Domain, nodeID string) *libvirtDomain {
	uuid := uuidString(d.UUID)
	state, _, err := l.DomainGetState(d, 0)
	if err != nil {
		b.fail(err)
		return nil
	}
	_, maxMem, _, nVCPU, _, err := l.DomainGetInfo(d)
	if err != nil {
		b.fail(err)
	}
	ld := &libvirtDomain{
		UUID:     uuid,
		Name:     d.Name,
		State:    libvirtState(state),
		HostID:   nodeID,
		VCPUs:    int(nVCPU),
		MemoryKB: int64(maxMem),
	}
	// DomainGetXMLDesc gives vCPU/mem/disks/NICs/firmware authoritatively. The
	// INACTIVE (persistent) definition is preferred for a stopped domain; a running
	// one reports its live XML.
	if xmlDesc, err := l.DomainGetXMLDesc(d, 0); err == nil {
		applyDomainXML(ld, xmlDesc)
		applyDomainHardwareXML(ld, xmlDesc)
	} else {
		b.fail(err)
	}
	if auto, err := l.DomainGetAutostart(d); err == nil && auto != 0 {
		if ld.HW == nil {
			ld.HW = &vp.HardwareSpec{}
		}
		ld.HW.Autostart = true
	}
	b.fillDiskCapacities(l, ld)
	// Best-effort guest IPs: prefer the qemu-guest-agent, fall back to the DHCP
	// lease source, then ARP. ALL of these fail silently when the guest is off or
	// the agent is absent — they only ENRICH the VM, never block normalization.
	if libvirtState(state) == domRunning {
		ld.IPs = b.domainIPs(l, d)
	}
	return ld
}

// fillDiskCapacities reads each disk's virtual size (and owning pool) from its
// storage volume, so GetVM reports the real capacity rather than 0.
func (b *liveBackend) fillDiskCapacities(l *libvirt.Libvirt, ld *libvirtDomain) {
	for i := range ld.Disks {
		dk := &ld.Disks[i]
		if dk.Source == "" || dk.SrcType == "network" {
			continue
		}
		var vol libvirt.StorageVol
		var err error
		if dk.SrcType == "volume" {
			// A pool volume has no host path: resolve it by pool + name.
			pool, perr := l.StoragePoolLookupByName(dk.Pool)
			if perr != nil {
				continue
			}
			vol, err = l.StorageVolLookupByName(pool, dk.Source)
		} else {
			vol, err = l.StorageVolLookupByPath(dk.Source)
		}
		if err != nil {
			continue
		}
		if _, capBytes, _, ierr := l.StorageVolGetInfo(vol); ierr == nil {
			dk.CapBytes = int64(capBytes)
		}
		if dk.Pool == "" {
			dk.Pool = vol.Pool
		}
	}
}

// domainIPs returns the guest IPs (loopback filtered) via, in order:
// DomainInterfaceAddresses source=AGENT (qemu-ga), then source=LEASE (libvirt
// dnsmasq leases), then source=ARP. Returns nil silently when none answer.
func (b *liveBackend) domainIPs(l *libvirt.Libvirt, d libvirt.Domain) []string {
	for _, src := range []libvirt.DomainInterfaceAddressesSource{
		libvirt.DomainInterfaceAddressesSrcAgent,
		libvirt.DomainInterfaceAddressesSrcLease,
		libvirt.DomainInterfaceAddressesSrcArp,
	} {
		ifaces, err := l.DomainInterfaceAddresses(d, uint32(src), 0)
		if err != nil {
			continue // source unavailable (e.g. no agent) -> try the next one
		}
		ips := ipsFromInterfaces(ifaces)
		if len(ips) > 0 {
			return ips
		}
	}
	return nil
}

// ipsFromInterfaces flattens DomainInterface addresses, skipping loopback.
func ipsFromInterfaces(ifaces []libvirt.DomainInterface) []string {
	var out []string
	for _, iface := range ifaces {
		for _, a := range iface.Addrs {
			ip := strings.TrimSpace(a.Addr)
			if ip == "" || strings.HasPrefix(ip, "127.") || ip == "::1" {
				continue
			}
			out = append(out, ip)
		}
	}
	return out
}

func (b *liveBackend) getDomain(uuid string) (*libvirtDomain, bool) {
	d, err := b.getDomainE(uuid)
	return d, err == nil && d != nil
}

// getDomainE resolves ONE domain by UUID with a direct lookup (no full listing).
// A missing domain is (nil, nil); a transport failure is an error.
func (b *liveBackend) getDomainE(uuid string) (*libvirtDomain, error) {
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	u, perr := parseUUID(uuid)
	if perr != nil {
		return nil, nil
	}
	dom, err := l.DomainLookupByUUID(u)
	if err != nil {
		if isTransportError(err) {
			b.fail(err)
			return nil, b.connErr()
		}
		return nil, nil
	}
	b.mu.RLock()
	nodeID := b.nodeID
	b.mu.RUnlock()
	ld := b.describeDomain(l, dom, nodeID)
	if ld == nil {
		if !l.IsConnected() {
			return nil, b.connErr()
		}
		return nil, nil
	}
	b.mu.Lock()
	b.domHandles[uuid] = dom
	b.mu.Unlock()
	return ld, nil
}

func (b *liveBackend) listPools() []*libvirtPool {
	out, _ := b.listPoolsE()
	return out
}

func (b *liveBackend) listPoolsE() ([]*libvirtPool, error) {
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	b.mu.RLock()
	nodeID := b.nodeID
	b.mu.RUnlock()
	pools, _, err := l.ConnectListAllStoragePools(1, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	out := make([]*libvirtPool, 0, len(pools))
	handles := make(map[string]libvirt.StoragePool, len(pools))
	for _, p := range pools {
		uuid := uuidString(p.UUID)
		st, cap, _, avail, err := l.StoragePoolGetInfo(p)
		if err != nil {
			b.fail(err)
			continue
		}
		lp := &libvirtPool{
			UUID:       uuid,
			Name:       p.Name,
			CapBytes:   int64(cap),
			AvailBytes: int64(avail),
			Active:     libvirt.StoragePoolState(st) == libvirt.StoragePoolRunning,
			Hosts:      []string{nodeID},
		}
		if xmlDesc, err := l.StoragePoolGetXMLDesc(p, 0); err == nil {
			lp.Type = poolTypeFromXML(xmlDesc)
			lp.TargetPath = poolTargetPathFromXML(xmlDesc)
		}
		if auto, err := l.StoragePoolGetAutostart(p); err == nil {
			lp.Autostart = auto != 0
		}
		handles[uuid] = p
		out = append(out, lp)
	}
	b.mu.Lock()
	b.poolHandles = handles
	b.mu.Unlock()
	return out, nil
}

func (b *liveBackend) listNets() []*libvirtNet {
	out, _ := b.listNetsE()
	return out
}

func (b *liveBackend) listNetsE() ([]*libvirtNet, error) {
	l, err := b.lv()
	if err != nil {
		return nil, err
	}
	nets, _, err := l.ConnectListAllNetworks(1, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	out := make([]*libvirtNet, 0, len(nets))
	handles := make(map[string]libvirt.Network, len(nets))
	for _, n := range nets {
		uuid := uuidString(n.UUID)
		ln := &libvirtNet{UUID: uuid, Name: n.Name}
		if xmlDesc, err := l.NetworkGetXMLDesc(n, 0); err == nil {
			applyNetworkXML(ln, xmlDesc)
		}
		if act, err := l.NetworkIsActive(n); err == nil {
			ln.Active = act != 0
		}
		handles[uuid] = n
		out = append(out, ln)
	}
	b.mu.Lock()
	b.netHandles = handles
	b.mu.Unlock()
	return out, nil
}

// --- lifecycle ---

func (b *liveBackend) setDomainState(uuid string, s libvirtState) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	var err error
	switch s {
	case domRunning:
		// Resume a paused/pmsuspended domain; otherwise start it. Reset handled by
		// the provider's PowerReset which also routes here as domRunning, so prefer
		// a graceful path: try resume, fall back to create.
		cur, _, sErr := l.DomainGetState(dom, 0)
		if sErr == nil && libvirtState(cur) == domPaused {
			err = l.DomainResume(dom)
		} else if sErr == nil && (libvirtState(cur) == domRunning || libvirtState(cur) == domBlocked) {
			err = l.DomainReset(dom, 0) // already running -> treat as reset
		} else {
			err = l.DomainCreate(dom)
		}
	case domShutoff:
		// Graceful shutdown; if that is unsupported the caller's force path will
		// have already destroyed it.
		if err = l.DomainShutdown(dom); err != nil {
			err = l.DomainDestroy(dom)
		}
	case domPMSuspended, domPaused:
		err = l.DomainSuspend(dom)
	}
	if err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

// reconfigureDomain applies a vCPU and/or memory change to the REAL domain.
//
//   - vCPUs: DomainSetVcpusFlags with VCPU_CONFIG (persistent). When the new count
//     exceeds the domain's persisted MAXIMUM, libvirt rejects it ("requested vcpus
//     is greater than max allowable"); we raise the CONFIG MAXIMUM first, then set
//     the live count. When the domain is running we also apply VCPU_LIVE so the
//     change takes effect without a reboot (best-effort; running guests cannot
//     always hot-add, in which case the CONFIG change still persists).
//   - memory: DomainSetMemoryFlags with MEM_CONFIG. Raising current memory above
//     the persisted maximum requires bumping MEM_MAXIMUM first.
//
// Any hard libvirt rejection is returned (mapped to a contract sentinel) so the
// API surfaces a 409/422 instead of a false success.
func (b *liveBackend) reconfigureDomain(uuid string, vcpus *int, memMB *int64) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	running := false
	if st, _, err := l.DomainGetState(dom, 0); err == nil {
		s := libvirtState(st)
		running = s == domRunning || s == domBlocked
	}

	if vcpus != nil {
		n := uint32(*vcpus)
		// Persisted maximum vCPUs (CONFIG|MAXIMUM); if we're asking for more, raise
		// the max in the persistent config first (only valid while shut off).
		maxCfg, err := l.DomainGetVcpusFlags(dom, uint32(libvirt.DomainVCPUConfig|libvirt.DomainVCPUMaximum))
		if err == nil && int32(n) > maxCfg {
			if running {
				// Cannot grow the maximum of a live domain; libvirt requires it be
				// shut off. Surface a clear conflict.
				return fmt.Errorf("%w: cannot raise maximum vCPUs above %d while the domain is running (stop it first)", vp.ErrConflict, maxCfg)
			}
			if err := l.DomainSetVcpusFlags(dom, n, uint32(libvirt.DomainVCPUConfig|libvirt.DomainVCPUMaximum)); err != nil {
				b.fail(err)
				return mapLibvirtErr(err)
			}
		}
		// Set the persistent (CONFIG) vCPU count.
		if err := l.DomainSetVcpusFlags(dom, n, uint32(libvirt.DomainVCPUConfig)); err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
		// Apply to the running instance too (best-effort: a guest may refuse a
		// hot (un)plug, but the persisted config is already correct).
		if running {
			if err := l.DomainSetVcpusFlags(dom, n, uint32(libvirt.DomainVCPULive)); err != nil {
				b.fail(err)
			}
		}
	}

	if memMB != nil {
		memKiB := uint64(*memMB) * 1024 //nolint:gosec // memMB validated > 0 by caller
		// Raise the persisted MAXIMUM memory if needed (shut off only).
		maxMem, err := l.DomainGetMaxMemory(dom)
		if err == nil && memKiB > maxMem {
			if running {
				return fmt.Errorf("%w: cannot raise memory above the maximum %d KiB while the domain is running (stop it first)", vp.ErrConflict, maxMem)
			}
			if err := l.DomainSetMemoryFlags(dom, memKiB, uint32(libvirt.DomainMemConfig|libvirt.DomainMemMaximum)); err != nil {
				b.fail(err)
				return mapLibvirtErr(err)
			}
		} else if err == nil && memKiB < maxMem && !running {
			// SHRINKING a stopped VM: lower the maximum too. Otherwise the domain
			// keeps its old <memory> and only the balloon target changes, so the VM
			// is still configured (and reported) with the old size.
			if err := l.DomainSetMemoryFlags(dom, memKiB, uint32(libvirt.DomainMemConfig|libvirt.DomainMemMaximum)); err != nil {
				b.fail(err)
				return mapLibvirtErr(err)
			}
		}
		if err := l.DomainSetMemoryFlags(dom, memKiB, uint32(libvirt.DomainMemConfig)); err != nil {
			b.fail(err)
			return mapLibvirtErr(err)
		}
		if running {
			if err := l.DomainSetMemoryFlags(dom, memKiB, uint32(libvirt.DomainMemLive)); err != nil {
				b.fail(err)
			}
		}
	}
	return nil
}

func (b *liveBackend) domainsOnHost(hostID string) int {
	n := 0
	for _, d := range b.listDomains() {
		if d.HostID == hostID {
			n++
		}
	}
	return n
}

// markTemplate sets/clears the UniHV template marker on a domain via the official
// libvirt DomainSetMetadata RPC (Lot 4A). It writes a custom <unihv:template>true</>
// element under the domain's <metadata> (DomainMetadataElement, namespace
// unihvMetadataNS, prefix "unihv") with DomainAffectConfig so it persists. Passing
// an empty metadata removes the element (unmark). This is the libvirt-recommended
// way to attach app metadata WITHOUT re-rendering (and risking dropping devices on)
// the full domain XML.
func (b *liveBackend) markTemplate(uuid string, isTemplate bool) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	meta := libvirt.OptString{} // empty -> remove the element (unmark)
	if isTemplate {
		meta = libvirt.OptString{"<template>true</template>"}
	}
	if err := l.DomainSetMetadata(
		dom,
		int32(libvirt.DomainMetadataElement),
		meta,
		libvirt.OptString{"unihv"},
		libvirt.OptString{unihvMetadataNS},
		libvirt.DomainAffectConfig,
	); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

// --- snapshots ---

func (b *liveBackend) listSnapshots(uuid string) []vp.Snapshot {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		return nil
	}
	snaps, _, err := l.DomainListAllSnapshots(dom, 1, 0)
	if err != nil {
		b.fail(err)
		return nil
	}
	// Resolve the CURRENT snapshot name once (DomainHasCurrentSnapshot tells us one
	// exists; its name is the one whose XML carries <active>1</active>, which we read
	// per-snapshot below).
	out := make([]vp.Snapshot, 0, len(snaps))
	for _, s := range snaps {
		snap := vp.Snapshot{ID: s.Name, VMID: uuid, Name: s.Name}
		// DomainSnapshotGetXMLDesc gives <parent>, <description>, <state> (memory),
		// <creationTime> and <active> (== current) so the UI can render a TREE.
		if raw, xerr := l.DomainSnapshotGetXMLDesc(s, 0); xerr == nil {
			applySnapshotXML(&snap, raw)
			applySnapshotDetail(&snap, raw)
		}
		// The public snapshot XML carries no "current" marker: ask libvirt.
		if cur, cerr := l.DomainSnapshotIsCurrent(s, 0); cerr == nil {
			snap.IsCurrent = cur != 0
		}
		out = append(out, snap)
	}
	return out
}

// snapshotXML is the subset of a <domainsnapshot> we read for the tree.
type snapshotXML struct {
	Name         string `xml:"name"`
	Description  string `xml:"description"`
	State        string `xml:"state"`        // "running"/"paused" => has memory; "shutoff"/"disk-snapshot" => no memory
	CreationTime int64  `xml:"creationTime"` // unix seconds
	Active       int    `xml:"active"`       // 1 == current snapshot
	Parent       struct {
		Name string `xml:"name"`
	} `xml:"parent"`
	Memory struct {
		Snapshot string `xml:"snapshot,attr"` // "internal"/"external" when memory captured; "no" otherwise
	} `xml:"memory"`
}

// applySnapshotXML enriches a Snapshot from its <domainsnapshot> XML.
func applySnapshotXML(s *vp.Snapshot, raw string) {
	var sx snapshotXML
	if err := xml.Unmarshal([]byte(raw), &sx); err != nil {
		return
	}
	if sx.Description != "" {
		s.Description = sx.Description
	}
	s.ParentID = sx.Parent.Name
	s.IsCurrent = sx.Active == 1
	// A snapshot has memory state when it was taken on a running/paused domain (its
	// <state> is running/paused) or it explicitly recorded a <memory snapshot=.../>.
	switch strings.ToLower(sx.State) {
	case "running", "paused", "pmsuspended":
		s.HasMemory = true
	}
	if sx.Memory.Snapshot != "" && !strings.EqualFold(sx.Memory.Snapshot, "no") {
		s.HasMemory = true
	}
	if sx.CreationTime > 0 {
		s.CreatedAt = time.Unix(sx.CreationTime, 0).UTC()
	}
}

// deleteSnapshot removes a SINGLE snapshot (DomainSnapshotDelete with no flags).
// libvirt re-parents the deleted snapshot's children and consolidates the disk
// chain (a DomainBlockCommit-equivalent) internally for external/disk snapshots.
func (b *liveBackend) deleteSnapshot(uuid, snapID string) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	snap := libvirt.DomainSnapshot{Name: snapID, Dom: dom}
	if err := l.DomainSnapshotDelete(snap, 0); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

func (b *liveBackend) setCurrentSnapshot(uuid, snapID string) (bool, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return false, errNoConn
		}
		return false, vp.ErrNotFound
	}
	snap := libvirt.DomainSnapshot{Name: snapID, Dom: dom}
	if err := l.DomainRevertToSnapshot(snap, 0); err != nil {
		b.fail(err)
		// A missing snapshot maps to ErrNotFound (-> provider returns it); other
		// libvirt failures (e.g. revert-while-running constraints) propagate too.
		return false, mapLibvirtErr(err)
	}
	return true, nil
}

// --- guest agent (qemu-guest-agent over libvirt) ---

// guestInfo queries the in-guest agent for hostname + OS (DomainGetGuestInfo) and
// guest IPs (DomainInterfaceAddresses source=AGENT). When the agent is not present
// it returns AgentConnected=false WITHOUT an error (the contract's soft fallback);
// the only hard errors returned are connection/not-found ones.
func (b *liveBackend) guestInfo(uuid string) (*vp.GuestInfo, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return nil, errNoConn
		}
		return nil, vp.ErrNotFound
	}
	gi := &vp.GuestInfo{}
	// DomainGetGuestInfo(types=HOSTNAME|OS). A missing/disconnected agent makes this
	// fail with VIR_ERR_AGENT_UNRESPONSIVE / "guest agent is not connected" — treat
	// that as the soft "agent absent" state, not a transport failure.
	types := uint32(libvirt.DomainGuestInfoHostname | libvirt.DomainGuestInfoOs)
	params, err := l.DomainGetGuestInfo(dom, types, 0)
	if err != nil {
		gi.AgentConnected = false
		gi.Note = "qemu-guest-agent not connected: " + friendlyAgentErr(err)
		return gi, nil
	}
	gi.AgentConnected = true
	for _, p := range params {
		val := typedParamString(p.Value)
		switch p.Field {
		case libvirt.DomainGuestInfoHostnameHostname:
			gi.Hostname = val
		case libvirt.DomainGuestInfoOsPrettyName:
			gi.OS = val
		case libvirt.DomainGuestInfoOsName:
			if gi.OS == "" {
				gi.OS = val
			}
		}
	}
	// Guest IPs from the agent (best-effort; the agent answered above so this should
	// too, but tolerate a partial reply).
	if ifaces, ierr := l.DomainInterfaceAddresses(dom, uint32(libvirt.DomainInterfaceAddressesSrcAgent), 0); ierr == nil {
		gi.IPAddresses = ipsFromInterfaces(ifaces)
	}
	return gi, nil
}

// guestShutdown attempts a graceful shutdown through the qemu-guest-agent first
// (DomainShutdownFlags GUEST_AGENT — a clean OS shutdown), falling back to ACPI
// (the power button) and finally a hard destroy if neither is honored. Returns
// whether the agent path was taken.
func (b *liveBackend) guestShutdown(uuid string) (bool, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return false, errNoConn
		}
		return false, vp.ErrNotFound
	}
	// 1) Guest-agent driven clean shutdown.
	if err := l.DomainShutdownFlags(dom, libvirt.DomainShutdownGuestAgent); err == nil {
		return true, nil
	}
	// 2) ACPI power button (works without the agent if the guest has acpid).
	if err := l.DomainShutdownFlags(dom, libvirt.DomainShutdownAcpiPowerBtn); err == nil {
		return false, nil
	}
	// 3) Plain shutdown (libvirt picks a method), else hard destroy.
	if err := l.DomainShutdown(dom); err == nil {
		return false, nil
	}
	if err := l.DomainDestroy(dom); err != nil {
		b.fail(err)
		return false, mapLibvirtErr(err)
	}
	return false, nil
}

// typedParamString extracts the string value out of a libvirt TypedParamValue
// (its concrete value lives in the .I interface field).
func typedParamString(v libvirt.TypedParamValue) string {
	switch t := v.I.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", t)
	}
}

// friendlyAgentErr extracts the libvirt message for an agent failure.
func friendlyAgentErr(err error) string {
	var le libvirt.Error
	if errorAs(err, &le) {
		return le.Message
	}
	return err.Error()
}

// --- online disk resize ---

// resizeDisk grows the disk identified by diskID to newCapacityGB via
// DomainBlockResize on the live domain block device. The underlying StorageVol is
// grown first (StorageVolResize) so the qcow2/raw file actually has room. Shrinking
// is rejected (ErrInvalidSpec) before any write. Works on a RUNNING domain (online
// resize); also valid while shut off (CONFIG-only effect).
func (b *liveBackend) resizeDisk(uuid, diskID string, newCapacityGB float64) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	dk, found := b.findDisk(l, dom, diskID)
	if !found {
		return vp.ErrNotFound
	}
	newBytes := uint64(newCapacityGB * bytesPerGB)
	// Determine current capacity (to reject a shrink) and whether the domain is live.
	running := false
	if st, _, serr := l.DomainGetState(dom, 0); serr == nil {
		s := libvirtState(st)
		running = s == domRunning || s == domBlocked
	}
	volResized := false
	if dk.source != "" {
		if vol, verr := l.StorageVolLookupByPath(dk.source); verr == nil {
			if _, capBytes, _, ierr := l.StorageVolGetInfo(vol); ierr == nil {
				if newBytes < capBytes {
					return fmt.Errorf("%w: cannot shrink disk from %d to %d bytes (online shrink is unsafe)", vp.ErrInvalidSpec, capBytes, newBytes)
				}
			}
			// Grow the backing volume ONLY when the domain is shut off. While the
			// domain is RUNNING, qemu holds an exclusive write lock on the image, so a
			// separate StorageVolResize (qemu-img resize) would fail "Failed to get
			// write lock". In that case DomainBlockResize below grows the qcow2 in
			// place through the running qemu process itself, which is the correct
			// online path. For raw/offline disks the volume resize is what extends the
			// file, so we keep it for the shut-off case.
			if !running {
				if rerr := l.StorageVolResize(vol, newBytes, 0); rerr != nil {
					b.fail(rerr)
					return mapResizeErr(rerr)
				}
				volResized = true
			}
		}
	}
	if !running {
		// A shut-off domain has no block device to resize: libvirt answers
		// "Requested operation is not valid: domain is not running" (seen on a real
		// KVM host). The volume resize above IS the offline resize; without a storage
		// volume behind the disk there is nothing we can grow.
		if volResized {
			return nil
		}
		return fmt.Errorf("%w: the disk is not a libvirt storage volume, so it can only be resized while the VM is running", vp.ErrConflict)
	}
	// DomainBlockResize takes the disk's TARGET dev (e.g. "vda") and a size; with the
	// BYTES flag the size is interpreted as bytes (default is KiB). On a RUNNING
	// domain qemu grows the qcow2 in place and surfaces the new size to the guest
	// (true online resize); on a shut-off domain it resizes the just-grown image.
	if err := l.DomainBlockResize(dom, dk.target, newBytes, libvirt.DomainBlockResizeBytes); err != nil {
		b.fail(err)
		return mapResizeErr(err)
	}
	return nil
}

// mapResizeErr maps a block-resize failure to a contract sentinel, recognizing the
// libvirt "shrink" rejection as an invalid spec (422) rather than an opaque 500.
func mapResizeErr(err error) error {
	if err == nil {
		return nil
	}
	var le libvirt.Error
	if errorAs(err, &le) {
		m := strings.ToLower(le.Message)
		if strings.Contains(m, "shrink") || strings.Contains(m, "smaller") || strings.Contains(m, "cannot decrease") {
			return fmt.Errorf("%w: %s", vp.ErrInvalidSpec, le.Message)
		}
	}
	return mapLibvirtErr(err)
}

// --- host/cluster identity ---

func (b *liveBackend) hostIDs() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.nodeID == "" {
		return nil
	}
	return []string{b.nodeID}
}

func (b *liveBackend) clusterName() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.nodeID != "" {
		return "kvm-" + b.nodeID
	}
	return "kvm-live"
}

// --- helpers ---

// domainHandle resolves a native domain handle by UUID (cache first, then a direct
// DomainLookupByUUID — never a full inventory listing).
func (b *liveBackend) domainHandle(uuid string) (*libvirt.Libvirt, libvirt.Domain, bool) {
	b.mu.RLock()
	l := b.l
	dom, ok := b.domHandles[uuid]
	b.mu.RUnlock()
	if l == nil {
		return nil, libvirt.Domain{}, false
	}
	if ok {
		return l, dom, true
	}
	u, err := parseUUID(uuid)
	if err != nil {
		return l, libvirt.Domain{}, false
	}
	dom, err = l.DomainLookupByUUID(u)
	if err != nil {
		if isTransportError(err) {
			b.fail(err)
		}
		return l, libvirt.Domain{}, false
	}
	b.mu.Lock()
	b.domHandles[uuid] = dom
	b.mu.Unlock()
	return l, dom, true
}

// uuidString formats a libvirt 16-byte UUID as the canonical 8-4-4-4-12 string.
func uuidString(u libvirt.UUID) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// errNoConn signals the live backend has no active libvirt connection (closed or
// never dialed). It surfaces as a transport-level failure to the caller.
var errNoConn = fmt.Errorf("kvm: libvirt connection unavailable")

// mapLibvirtErr maps libvirt RPC error codes to the contract sentinels.
func mapLibvirtErr(err error) error {
	if err == nil {
		return nil
	}
	var le libvirt.Error
	if !errorAs(err, &le) {
		return err
	}
	switch libvirt.ErrorNumber(le.Code) {
	case libvirt.ErrNoDomain, libvirt.ErrNoDomainSnapshot:
		// The addressed VM/snapshot itself doesn't exist -> 404.
		return vp.ErrNotFound
	case libvirt.ErrNoNetwork, libvirt.ErrNoStoragePool, libvirt.ErrNoStorageVol:
		// A REFERENCED object (network/pool/volume) is missing. This happens e.g. on
		// DomainCreate when the VM's <interface> points at a deleted network. The VM
		// exists, so 404 ("resource not found") is misleading; surface a clear config
		// error (422) carrying the libvirt message instead.
		return fmt.Errorf("%w: %s", vp.ErrInvalidSpec, le.Message)
	case libvirt.ErrNetworkExist, libvirt.ErrDomExist, libvirt.ErrStorageVolExist,
		libvirt.ErrOperationInvalid:
		// Duplicate-name / already-exists and "operation invalid in this state"
		// are conflicts (HTTP 409). libvirt returns ErrNetworkExist (37) for a
		// duplicate network name on NetworkDefineXML/NetworkCreate.
		return fmt.Errorf("%w: %s", vp.ErrConflict, le.Message)
	case libvirt.ErrInvalidArg, libvirt.ErrXMLError, libvirt.ErrXMLDetail,
		libvirt.ErrConfigUnsupported:
		// Bad spec / unacceptable config (e.g. "requested vcpus is greater than
		// max allowable", or a diskless internal-snapshot request) -> 422.
		// The libvirt message is kept: without it the operator only sees "invalid
		// specification" with no way to know what to change.
		return fmt.Errorf("%w: %s", vp.ErrInvalidSpec, le.Message)
	case libvirt.ErrNoSupport, libvirt.ErrOperationUnsupported, libvirt.ErrArgumentUnsupported:
		// The hypervisor driver has no implementation of this call.
		return fmt.Errorf("%w: %s", vp.ErrUnsupported, le.Message)
	case libvirt.ErrOperationFailed:
		// ErrOperationFailed (9) is generic; disambiguate on the message and surface
		// an actionable 409 instead of an opaque 500 where we can.
		//   - duplicate-name collision (NetworkDefineXML "... already exists ...")
		//   - hot-plug unsupported on i440fx ("Bus 'pci.0' does not support hotplugging")
		//   - disk lock contention ("Failed to get ... lock")
		if isAlreadyExistsMsg(le.Message) || isHotplugUnsupportedMsg(le.Message) || isLockMsg(le.Message) {
			return fmt.Errorf("%w: %s", vp.ErrConflict, friendlyLibvirtMsg(le.Message))
		}
		return err
	default:
		return err
	}
}

// isAlreadyExistsMsg reports whether a libvirt error message describes a
// duplicate-name / already-exists collision (which libvirt sometimes reports
// under the generic ErrOperationFailed code rather than a dedicated *Exist code).
func isAlreadyExistsMsg(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "already exists")
}

// isHotplugUnsupportedMsg detects the i440fx PCI-hotplug limitation.
func isHotplugUnsupportedMsg(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "does not support hotplug") || strings.Contains(m, "no more available pci slots")
}

// isLockMsg detects disk-lock contention (e.g. attaching a disk already in use).
func isLockMsg(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "lock")
}

// friendlyLibvirtMsg turns a raw libvirt message into an actionable hint.
func friendlyLibvirtMsg(msg string) string {
	switch {
	case isHotplugUnsupportedMsg(msg):
		return "this VM's machine type (i440fx) does not support hot-plug; recreate the VM as q35, or stop the VM to attach the device offline"
	case isLockMsg(msg):
		return "the disk is already in use (locked) by this or another VM"
	case isAlreadyExistsMsg(msg):
		return "an object with that name already exists"
	default:
		return msg
	}
}

// errorAs is errors.As specialized to avoid importing errors twice across files.
func errorAs(err error, target *libvirt.Error) bool {
	for err != nil {
		if e, ok := err.(libvirt.Error); ok {
			*target = e
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

var _ libvirtBackend = (*liveBackend)(nil)
var _ extBackend = (*liveBackend)(nil)

// =============================================================================
// extension surface (console / network write / storage write) over the REAL
// libvirt API. These are the methods behind the extBackend seam (kvm.go).
// =============================================================================

// --- console: read <graphics> from DomainGetXMLDesc ---

// --- network write ---

func (b *liveBackend) deleteNetwork(id string) error {
	net, err := b.networkHandle(id)
	if err != nil {
		return err
	}
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return errNoConn
	}
	// Destroy (stop) if active, then undefine (remove persistent config).
	_ = l.NetworkDestroy(net)
	if err := l.NetworkUndefine(net); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	b.mu.Lock()
	delete(b.netHandles, uuidString(net.UUID))
	b.mu.Unlock()
	return nil
}

// networkHandle resolves a network by UUID string or by name.
func (b *liveBackend) networkHandle(id string) (libvirt.Network, error) {
	b.mu.RLock()
	l := b.l
	net, ok := b.netHandles[id]
	b.mu.RUnlock()
	if l == nil {
		return libvirt.Network{}, errNoConn
	}
	if ok {
		return net, nil
	}
	// Try UUID, then name.
	if u, perr := parseUUID(id); perr == nil {
		if n, err := l.NetworkLookupByUUID(u); err == nil {
			return n, nil
		}
	}
	n, err := l.NetworkLookupByName(id)
	if err != nil {
		b.fail(err)
		return libvirt.Network{}, mapLibvirtErr(err)
	}
	return n, nil
}

// --- storage write ---

func (b *liveBackend) poolHandle(id string) (libvirt.StoragePool, error) {
	b.mu.RLock()
	l := b.l
	pool, ok := b.poolHandles[id]
	b.mu.RUnlock()
	if l == nil {
		return libvirt.StoragePool{}, errNoConn
	}
	if ok {
		return pool, nil
	}
	if u, perr := parseUUID(id); perr == nil {
		if p, err := l.StoragePoolLookupByUUID(u); err == nil {
			return p, nil
		}
	}
	p, err := l.StoragePoolLookupByName(id)
	if err != nil {
		// "default" is only a convention: a host may have no pool of that name
		// (libvirt's test driver calls it "default-pool"). Fall back to the first
		// ACTIVE pool rather than failing every disk operation.
		if id == "default" {
			if pools, _, lerr := l.ConnectListAllStoragePools(1, libvirt.ConnectListStoragePoolsActive); lerr == nil && len(pools) > 0 {
				return pools[0], nil
			}
		}
		b.fail(err)
		return libvirt.StoragePool{}, mapLibvirtErr(err)
	}
	return p, nil
}

func (b *liveBackend) listVolumes(storageID string) ([]vp.Volume, error) {
	pool, err := b.poolHandle(storageID)
	if err != nil {
		return nil, err
	}
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return nil, errNoConn
	}
	vols, _, err := l.StoragePoolListAllVolumes(pool, 1, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	out := make([]vp.Volume, 0, len(vols))
	for _, v := range vols {
		_, capBytes, allocBytes, ierr := l.StorageVolGetInfo(v)
		if ierr != nil {
			b.fail(ierr)
		}
		format := vp.DiskQcow2
		path := v.Key
		if x, xerr := l.StorageVolGetXMLDesc(v, 0); xerr == nil {
			if f := volFormatFromXML(x); f != "" {
				format = normalizeDiskFormat(f)
			}
			if pth := volPathFromXML(x); pth != "" {
				path = pth
			}
		}
		out = append(out, vp.Volume{
			// ID is the volume NAME (unique within a pool) so the API URL carries a
			// simple token, not a URL-encoded absolute path. volHandle resolves it via
			// StorageVolLookupByName (fast path); the real path is in .Path.
			ID:         v.Name,
			Name:       v.Name,
			StorageID:  storageID,
			Format:     format,
			CapacityGB: float64(capBytes) / bytesPerGB,
			AllocGB:    float64(allocBytes) / bytesPerGB,
			IsISO:      isISOName(v.Name),
			Path:       path,
		})
	}
	return out, nil
}

// provisionVolume creates a backing volume in poolName and returns its on-disk
// path (for use as a domain disk <source file>). Used by defineDomain to back
// size-only disks. The volume is always NEW: if volName is taken a free variant
// is used, so a VM never inherits another VM's image.
func (b *liveBackend) provisionVolume(poolName, volName string, capBytes int64, format string) (string, error) {
	return b.provisionVolumeProv(poolName, volName, capBytes, format, false)
}

// provisionVolumeProv is provisionVolume with an explicit thick/thin choice: thick
// emits <allocation>==<capacity> + <preallocation> so qemu-img fully preallocates
// the image (vs the default sparse/thin allocation==0). Lot 5A.
func (b *liveBackend) provisionVolumeProv(poolName, volName string, capBytes int64, format string, thick bool) (string, error) {
	pool, err := b.poolHandle(poolName)
	if err != nil {
		return "", err
	}
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return "", errNoConn
	}
	if format != "raw" {
		format = "qcow2"
	}
	// Never reuse an existing volume: a fresh disk must be a fresh image. If the
	// name is taken (another VM, or a deleted VM's leftover disk) pick a free one.
	volName = uniqueVolName(l, pool, volName)
	xmlDesc := renderVolumeXMLProv(volName, format, uint64(capBytes), thick)
	vol, err := l.StorageVolCreateXML(pool, xmlDesc, 0)
	if err != nil {
		b.fail(err)
		return "", mapLibvirtErr(err)
	}
	path, err := l.StorageVolGetPath(vol)
	if err != nil {
		b.fail(err)
		return "", mapLibvirtErr(err)
	}
	return path, nil
}

func (b *liveBackend) deleteVolume(storageID, volumeID string) error {
	vol, err := b.volHandle(storageID, volumeID)
	if err != nil {
		return err
	}
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return errNoConn
	}
	if err := l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}

// volHandle resolves a StorageVol by name within a pool. volumeID is matched
// against the vol Key (path) first, then its Name.
func (b *liveBackend) volHandle(storageID, volumeID string) (libvirt.StorageVol, error) {
	pool, err := b.poolHandle(storageID)
	if err != nil {
		return libvirt.StorageVol{}, err
	}
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return libvirt.StorageVol{}, errNoConn
	}
	// Direct name lookup is the fast path.
	if v, err := l.StorageVolLookupByName(pool, volumeID); err == nil {
		return v, nil
	}
	// Otherwise match by Key (libvirt's volume id is the path) across the pool.
	vols, _, lerr := l.StoragePoolListAllVolumes(pool, 1, 0)
	if lerr != nil {
		b.fail(lerr)
		return libvirt.StorageVol{}, mapLibvirtErr(lerr)
	}
	for _, v := range vols {
		if v.Key == volumeID || v.Name == volumeID {
			return v, nil
		}
	}
	return libvirt.StorageVol{}, vp.ErrNotFound
}

// uploadISO creates a raw volume of the given size and streams the ISO bytes into
// it via the official libvirt vol-upload stream API (StorageVolUpload, which takes
// an io.Reader and pumps it over a libvirt Stream).
func (b *liveBackend) uploadISO(storageID, name string, size int64, r io.Reader) (*vp.Volume, error) {
	pool, err := b.poolHandle(storageID)
	if err != nil {
		return nil, err
	}
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return nil, errNoConn
	}
	if size <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	xmlDesc := renderVolumeXML(name, "raw", uint64(size))
	vol, err := l.StorageVolCreateXML(pool, xmlDesc, 0)
	if err != nil {
		b.fail(err)
		return nil, mapLibvirtErr(err)
	}
	// Official streaming upload: go-libvirt's StorageVolUpload reads from r and
	// drives the libvirt Stream protocol (virStreamSend) under the hood.
	if err := l.StorageVolUpload(vol, r, 0, uint64(size), 0); err != nil {
		b.fail(err)
		_ = l.StorageVolDelete(vol, libvirt.StorageVolDeleteNormal)
		return nil, mapLibvirtErr(err)
	}
	gb := float64(size) / bytesPerGB
	return &vp.Volume{
		ID:         vol.Key,
		Name:       vol.Name,
		StorageID:  storageID,
		Format:     vp.DiskRaw,
		CapacityGB: gb,
		AllocGB:    gb,
		IsISO:      true,
		Path:       vol.Key,
	}, nil
}

// =============================================================================
// hot-plug device management (DeviceManager) over the REAL libvirt API.
//
// All operations use the LIVE|CONFIG modify flags so the change is applied to the
// RUNNING domain AND persisted to the domain config (survives a power cycle):
//   - attach : DomainAttachDeviceFlags(<device xml>, LIVE|CONFIG)
//   - detach : DomainDetachDeviceFlags(<device xml>, LIVE|CONFIG)
//   - ISO    : DomainUpdateDeviceFlags(<cdrom xml>, LIVE|CONFIG) — update-device
//              semantics swap the media inside the EXISTING cdrom (insert/eject)
//              rather than adding/removing the cdrom device itself.
// =============================================================================

// --- hot-plug helpers: resolve targets / locate devices from the live XML ---

// domXMLDevices parses the live domain XML into the disk/NIC subset.
func (b *liveBackend) domXMLDevices(l *libvirt.Libvirt, dom libvirt.Domain) (domainXML, bool) {
	var dx domainXML
	raw, err := l.DomainGetXMLDesc(dom, 0)
	if err != nil {
		b.fail(err)
		return dx, false
	}
	if err := xml.Unmarshal([]byte(raw), &dx); err != nil {
		return dx, false
	}
	return dx, true
}

// --- extension XML rendering / parsing helpers ---

// defaultNATCIDR returns a deterministic private /24 for a managed NAT/route network
// when the caller gives no CIDR. The third octet is derived from the name hash to
// reduce collisions across multiple auto-created networks (range 100..199).
func defaultNATCIDR(name string) string {
	var h uint32 = 2166136261
	for i := 0; i < len(name); i++ {
		h ^= uint32(name[i])
		h *= 16777619
	}
	octet := 100 + int(h%100) // 100..199
	return fmt.Sprintf("192.168.%d.0/24", octet)
}

// renderVolumeXML builds a libvirt <volume> for StorageVolCreateXML (thin/sparse).
func renderVolumeXML(name, format string, sizeBytes uint64) string {
	return renderVolumeXMLProv(name, format, sizeBytes, false)
}

// renderVolumeXMLProv builds a libvirt <volume>. thick=true preallocates the full
// capacity (<allocation>==<capacity> + <permissions>-free full <preallocation>),
// thin (default) leaves <allocation>0 so the image is sparse. Lot 5A.
func renderVolumeXMLProv(name, format string, sizeBytes uint64, thick bool) string {
	alloc := uint64(0)
	if thick {
		alloc = sizeBytes
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "<volume>\n")
	fmt.Fprintf(&sb, "  <name>%s</name>\n", xmlEscape(name))
	fmt.Fprintf(&sb, "  <capacity unit='bytes'>%d</capacity>\n", sizeBytes)
	fmt.Fprintf(&sb, "  <allocation unit='bytes'>%d</allocation>\n", alloc)
	fmt.Fprintf(&sb, "  <target>\n")
	fmt.Fprintf(&sb, "    <format type='%s'/>\n", xmlEscape(format))
	// preallocation=full forces qemu-img to allocate every block (thick); omitted for
	// thin so the image stays sparse.
	if thick {
		fmt.Fprintf(&sb, "    <allocation>full</allocation>\n")
	}
	fmt.Fprintf(&sb, "  </target>\n")
	fmt.Fprintf(&sb, "</volume>\n")
	return sb.String()
}

// volFormatFromXML reads <volume><target><format type='...'>.
func volFormatFromXML(raw string) string {
	var vx struct {
		Target struct {
			Format struct {
				Type string `xml:"type,attr"`
			} `xml:"format"`
		} `xml:"target"`
	}
	if err := xml.Unmarshal([]byte(raw), &vx); err != nil {
		return ""
	}
	return vx.Target.Format.Type
}

// volPathFromXML reads <volume><target><path>.
func volPathFromXML(raw string) string {
	var vx struct {
		Target struct {
			Path string `xml:"path"`
		} `xml:"target"`
	}
	if err := xml.Unmarshal([]byte(raw), &vx); err != nil {
		return ""
	}
	return vx.Target.Path
}

// isISOName reports whether a volume name/path looks like an ISO image.
func isISOName(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".iso")
}

// sanitizeBridge derives a short, valid bridge-name fragment from a network name.
func sanitizeBridge(name string) string {
	var sb strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		}
		if sb.Len() >= 8 {
			break
		}
	}
	if sb.Len() == 0 {
		return "net0"
	}
	return sb.String()
}

// atoiSafe parses a base-10 int, returning 0 on any error or for libvirt's "-1"
// (autoport-not-yet-assigned) sentinel.
func atoiSafe(s string) int {
	s = strings.TrimSpace(s)
	if s == "" || s == "-1" {
		return 0
	}
	n := 0
	neg := false
	for i, r := range s {
		if i == 0 && r == '-' {
			neg = true
			continue
		}
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	if neg {
		return 0
	}
	return n
}

// parseUUID parses a canonical 8-4-4-4-12 UUID string into a libvirt.UUID.
func parseUUID(s string) (libvirt.UUID, error) {
	var u libvirt.UUID
	hex := strings.ReplaceAll(s, "-", "")
	if len(hex) != 32 {
		return u, fmt.Errorf("kvm: bad uuid %q", s)
	}
	for i := 0; i < 16; i++ {
		hi, err1 := hexVal(hex[i*2])
		lo, err2 := hexVal(hex[i*2+1])
		if err1 != nil || err2 != nil {
			return u, fmt.Errorf("kvm: bad uuid %q", s)
		}
		u[i] = hi<<4 | lo
	}
	return u, nil
}

func hexVal(c byte) (byte, error) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', nil
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, nil
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, nil
	default:
		return 0, fmt.Errorf("bad hex %q", c)
	}
}

// --- domain XML parsing/rendering (official libvirt domain XML format) ---

// domainXML is the subset of libvirt's <domain> XML we read.
type domainXML struct {
	XMLName xml.Name `xml:"domain"`
	Name    string   `xml:"name"`
	UUID    string   `xml:"uuid"`
	VCPU    struct {
		// chardata is the MAXIMUM vCPUs; current attr (when present) is the active
		// count after a DomainSetVcpusFlags(...CONFIG) without raising the maximum.
		Current string `xml:"current,attr"`
		Max     int    `xml:",chardata"`
	} `xml:"vcpu"`
	Memory struct {
		Unit  string `xml:"unit,attr"`
		Value int64  `xml:",chardata"`
	} `xml:"memory"`
	OS struct {
		Type struct {
			Arch    string `xml:"arch,attr"`
			Machine string `xml:"machine,attr"`
			Value   string `xml:",chardata"`
		} `xml:"type"`
		Loader struct {
			Type     string `xml:"type,attr"`
			Readonly string `xml:"readonly,attr"`
			Value    string `xml:",chardata"`
		} `xml:"loader"`
		Firmware string `xml:"firmware,attr"`
	} `xml:"os"`
	// CPU topology + model (Lot 4A). Mode is host-passthrough/host-model/custom; the
	// <topology> gives sockets/cores/threads; <model> the named CPU model (custom).
	CPU struct {
		Mode     string `xml:"mode,attr"`
		Model    string `xml:"model"`
		Topology struct {
			Sockets int `xml:"sockets,attr"`
			Cores   int `xml:"cores,attr"`
			Threads int `xml:"threads,attr"`
		} `xml:"topology"`
	} `xml:"cpu"`
	// Metadata carries UniHV's custom <unihv:template> element. The local-name match
	// (any-namespace 'template') reads the template marker set via DomainSetMetadata.
	Metadata struct {
		Template string `xml:"template"`
	} `xml:"metadata"`
	// CPUTune / MemTune carry the Lot 5A resource-control values surfaced back to GetVM.
	CPUTune struct {
		Shares int64 `xml:"shares"`
		Period int64 `xml:"period"`
		Quota  int64 `xml:"quota"`
	} `xml:"cputune"`
	MemTune struct {
		HardLimit    tuneVal `xml:"hard_limit"`
		SoftLimit    tuneVal `xml:"soft_limit"`
		MinGuarantee tuneVal `xml:"min_guarantee"`
	} `xml:"memtune"`
	Devices struct {
		Disks []struct {
			Device string `xml:"device,attr"`
			Driver struct {
				Type    string `xml:"type,attr"`
				Discard string `xml:"discard,attr"`
			} `xml:"driver"`
			Source struct {
				File string `xml:"file,attr"`
				Dev  string `xml:"dev,attr"`
				Pool string `xml:"pool,attr"`
			} `xml:"source"`
			Target struct {
				Dev string `xml:"dev,attr"`
			} `xml:"target"`
			IoTune struct {
				ReadIOPS      int64 `xml:"read_iops_sec"`
				WriteIOPS     int64 `xml:"write_iops_sec"`
				TotalIOPS     int64 `xml:"total_iops_sec"`
				ReadBytesSec  int64 `xml:"read_bytes_sec"`
				WriteBytesSec int64 `xml:"write_bytes_sec"`
				TotalBytesSec int64 `xml:"total_bytes_sec"`
			} `xml:"iotune"`
		} `xml:"disk"`
		Interfaces []struct {
			Type string `xml:"type,attr"`
			MAC  struct {
				Address string `xml:"address,attr"`
			} `xml:"mac"`
			Source struct {
				Network string `xml:"network,attr"`
				Bridge  string `xml:"bridge,attr"`
			} `xml:"source"`
			Model struct {
				Type string `xml:"type,attr"`
			} `xml:"model"`
			Link struct {
				State string `xml:"state,attr"`
			} `xml:"link"`
		} `xml:"interface"`
	} `xml:"devices"`
}

// tuneVal is a <memtune> sub-element carrying a value + optional unit attr (KiB by
// default; libvirt also accepts bytes/MiB...). kib() returns the value in KiB.
type tuneVal struct {
	Unit  string `xml:"unit,attr"`
	Value int64  `xml:",chardata"`
}

func (t tuneVal) kib() int64 {
	if t.Value <= 0 {
		return 0
	}
	return toKiB(t.Value, t.Unit)
}

// applyDomainXML enriches a libvirtDomain from its <domain> XML.
func applyDomainXML(d *libvirtDomain, raw string) {
	var dx domainXML
	if err := xml.Unmarshal([]byte(raw), &dx); err != nil {
		return
	}
	// Prefer the current (active) vCPU count when libvirt records one (e.g. after a
	// CONFIG vcpu change that did not raise the maximum: <vcpu current='2'>4</vcpu>),
	// else fall back to the maximum chardata.
	if cur := atoiSafe(dx.VCPU.Current); cur > 0 {
		d.VCPUs = cur
	} else if dx.VCPU.Max > 0 {
		d.VCPUs = dx.VCPU.Max
	}
	if dx.Memory.Value > 0 {
		d.MemoryKB = toKiB(dx.Memory.Value, dx.Memory.Unit)
	}
	if dx.OS.Type.Value != "" {
		d.OSType = dx.OS.Type.Value
	}
	// Firmware: explicit firmware="efi" attr, or a loader/OVMF path => UEFI.
	if strings.EqualFold(dx.OS.Firmware, "efi") ||
		strings.Contains(strings.ToLower(dx.OS.Loader.Value), "ovmf") ||
		strings.Contains(strings.ToLower(dx.OS.Loader.Value), "efi") {
		d.Firmware = vp.FirmwareUEFI
	} else {
		d.Firmware = vp.FirmwareBIOS
	}
	// CPU topology + model (Lot 4A): surface an explicit <cpu><topology> back into the
	// model so GetVM/ListVMs reflect sockets/cores/threads + the CPU model (via Labels).
	if t := dx.CPU.Topology; t.Sockets > 0 || t.Cores > 0 || t.Threads > 0 || dx.CPU.Mode != "" || dx.CPU.Model != "" {
		model := strings.TrimSpace(dx.CPU.Model)
		if model == "" {
			model = strings.TrimSpace(dx.CPU.Mode) // host-passthrough/host-model
		}
		d.CPU = &vp.CPUSpec{
			Sockets:        t.Sockets,
			CoresPerSocket: t.Cores,
			ThreadsPerCore: t.Threads,
			Model:          model,
		}
	}
	// Template marker (Lot 4A): the <unihv:template>true</> metadata element set via
	// DomainSetMetadata.
	if strings.EqualFold(strings.TrimSpace(dx.Metadata.Template), "true") {
		d.IsTemplate = true
	}
	// Resource control (Lot 5A): reflect <cputune>/<memtune> back so GetVM surfaces the
	// applied reservation/limit/shares (via Labels in normalizeDomain).
	if ct := dx.CPUTune; ct.Shares > 0 || ct.Quota > 0 || ct.Period > 0 {
		if d.Resources == nil {
			d.Resources = &vp.ResourceSpec{}
		}
		d.Resources.CPUShares = ct.Shares
		if ct.Quota > 0 && ct.Period > 0 {
			d.Resources.CPULimitMHz = (ct.Quota * hostCPUMHzForTune) / ct.Period
		}
	}
	if mt := dx.MemTune; mt.HardLimit.kib() > 0 || mt.SoftLimit.kib() > 0 || mt.MinGuarantee.kib() > 0 {
		if d.Resources == nil {
			d.Resources = &vp.ResourceSpec{}
		}
		d.Resources.MemoryLimitMB = mt.HardLimit.kib() / 1024
		d.Resources.MemoryReservationMB = mt.MinGuarantee.kib() / 1024
		if mt.SoftLimit.kib() > 0 {
			d.Resources.MemoryShares = mt.SoftLimit.kib() / 1024
		}
	}
	for _, dk := range dx.Devices.Disks {
		if dk.Device == "cdrom" {
			continue
		}
		src := dk.Source.File
		if src == "" {
			src = dk.Source.Dev
		}
		ld := libvirtDisk{
			Target:  dk.Target.Dev,
			Driver:  dk.Driver.Type,
			Source:  src,
			Pool:    dk.Source.Pool,
			Discard: strings.EqualFold(dk.Driver.Discard, "unmap"),
		}
		// Per-disk QoS (Lot 5A): surface the live <iotune> back.
		it := dk.IoTune
		if it.ReadIOPS > 0 || it.WriteIOPS > 0 || it.TotalIOPS > 0 ||
			it.ReadBytesSec > 0 || it.WriteBytesSec > 0 || it.TotalBytesSec > 0 {
			ld.QoS = &vp.DiskQoS{
				ReadIOPS: it.ReadIOPS, WriteIOPS: it.WriteIOPS, TotalIOPS: it.TotalIOPS,
				ReadBytesSec: it.ReadBytesSec, WriteBytesSec: it.WriteBytesSec, TotalBytesSec: it.TotalBytesSec,
			}
		}
		d.Disks = append(d.Disks, ld)
	}
	for _, nic := range dx.Devices.Interfaces {
		net := nic.Source.Network
		if net == "" {
			net = nic.Source.Bridge
		}
		link := true
		if nic.Link.State == "down" {
			link = false
		}
		d.NICs = append(d.NICs, libvirtNIC{
			MAC:     nic.MAC.Address,
			Network: net,
			Model:   nic.Model.Type,
			Link:    link,
		})
	}
}

func toKiB(value int64, unit string) int64 {
	switch strings.ToLower(unit) {
	case "", "kib", "k", "kb":
		return value
	case "mib", "m", "mb":
		return value * 1024
	case "gib", "g", "gb":
		return value * 1024 * 1024
	case "bytes", "b":
		return value / 1024
	default:
		return value
	}
}

// poolTypeFromXML extracts the type attr from <pool type='...'>.
func poolTypeFromXML(raw string) string {
	var px struct {
		Type string `xml:"type,attr"`
	}
	if err := xml.Unmarshal([]byte(raw), &px); err != nil {
		return ""
	}
	return px.Type
}

// renderDomainXML builds a minimal-but-valid libvirt domain XML for define/create.
// Secure-boot OVMF firmware paths (confirmed present on the WSL libvirt host).
//   - secureBootCodePath    : the read-only OVMF CODE built with secure-boot support.
//   - secureBootVarsTemplate: the VARS template PRE-ENROLLED with Microsoft's KEK/db
//     keys, so a guest can verify Windows' Microsoft-signed bootloader out of the box.
//     libvirt copies it to a per-VM nvram file on first define.
const (
	secureBootCodePath     = "/usr/share/OVMF/OVMF_CODE_4M.secboot.fd"
	secureBootVarsTemplate = "/usr/share/OVMF/OVMF_VARS_4M.ms.fd"
	// secureBootNVRAMDir is libvirt's default per-VM nvram location.
	secureBootNVRAMDir = "/var/lib/libvirt/images"
)

// secureBootNVRAMPath is the per-VM nvram (VARS) copy path. Each VM gets its own
// writable copy of the MS-keys VARS template so their secure-boot state is isolated.
// The path is derived from the (libvirt-unique) domain name, sanitized to a safe
// filename — NOT truncated, so distinct VMs never collide on the same nvram file.
func secureBootNVRAMPath(name string) string {
	// A path on the HYPERVISOR (always POSIX), whatever OS UniHV itself runs on.
	return secureBootNVRAMDir + "/" + sanitizeFilename(name) + "_VARS.fd"
}

// sanitizeFilename keeps [A-Za-z0-9._-] from name (replacing other runes with '-')
// so the result is a safe, collision-free filename component. Unlike sanitizeBridge
// it does NOT cap the length, preserving uniqueness across VM names.
func sanitizeFilename(name string) string {
	var sb strings.Builder
	for _, r := range name {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-':
			sb.WriteRune(r)
		default:
			sb.WriteRune('-')
		}
	}
	if sb.Len() == 0 {
		return "vm"
	}
	return sb.String()
}

// renderSnapshotXML builds a <domainsnapshot> for DomainSnapshotCreateXML.
func renderSnapshotXML(snap vp.Snapshot) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "<domainsnapshot>\n")
	if snap.Name != "" {
		fmt.Fprintf(&sb, "  <name>%s</name>\n", xmlEscape(snap.Name))
	}
	if snap.Description != "" {
		fmt.Fprintf(&sb, "  <description>%s</description>\n", xmlEscape(snap.Description))
	}
	fmt.Fprintf(&sb, "</domainsnapshot>\n")
	return sb.String()
}

func xmlEscape(s string) string {
	var sb strings.Builder
	_ = xml.EscapeText(&sb, []byte(s))
	return sb.String()
}

// networkName turns a NIC's network reference into the NAME libvirt wants in
// <source network='…'>. ListNetworks identifies a network by its UUID, so that is
// what an API caller sends back; libvirt only resolves the name there, and a domain
// defined with the UUID is accepted but can never start ("no network with matching
// name"). A reference that is not the UUID of a known network is returned as it is
// (it is then a name, and libvirt reports it if it does not exist).
func (b *liveBackend) networkName(ref string) string {
	u, err := parseUUID(ref)
	if err != nil {
		return ref
	}
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil {
		return ref
	}
	n, err := l.NetworkLookupByUUID(u)
	if err != nil || n.Name == "" {
		return ref
	}
	return n.Name
}

// resolveNICNetwork applies networkName to a NIC attached to a libvirt network.
func (b *liveBackend) resolveNICNetwork(n libvirtNIC) libvirtNIC {
	if (n.SrcType == "" || n.SrcType == "network") && n.Network != "" {
		n.Network = b.networkName(n.Network)
	}
	return n
}

// forceOff hard-powers a domain off (DomainDestroy): the guest gets no shutdown
// request. A domain that is already shut off is a conflict, never a silent success.
func (b *liveBackend) forceOff(uuid string) error {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return errNoConn
		}
		return vp.ErrNotFound
	}
	if st, _, err := l.DomainGetState(dom, 0); err == nil && libvirtState(st) == domShutoff {
		return fmt.Errorf("%w: the VM is already powered off", vp.ErrConflict)
	}
	if err := l.DomainDestroy(dom); err != nil {
		b.fail(err)
		return mapLibvirtErr(err)
	}
	return nil
}
