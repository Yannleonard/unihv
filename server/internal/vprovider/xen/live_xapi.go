// modeled on server/internal/vprovider/kvm/live_libvirt.go (see CASTOR-REUSE.md)
//
// live_xapi.go is the REAL Xen/XAPI backend. It speaks the OFFICIAL XenAPI (XAPI)
// over its XML-RPC wire protocol using ONLY the Go standard library
// (net/http + encoding/xml) — NO external XAPI SDK — so it is CGO-free, carries NO
// build tag, and keeps go.mod lean (D-005 / D-007). It satisfies the existing
// xapiBackend seam (xen.go) so the pure-Go normalization core in xen.go / xapi.go is
// reused verbatim against a real XenServer / XCP-ng pool master (or, in tests,
// against recorded REAL XAPI XML-RPC responses served over httptest — proving the
// real XML-RPC request-encode / response-decode client code, exercised against the
// real wire protocol).
//
// Official XAPI methods used (XML-RPC, POST to https://<master>/ , path "/"):
//   session  : session.login_with_password(user, pass, "", "") -> session ref;
//              session.logout
//   inventory: VM.get_all_records / host.get_all_records / pool.get_all_records /
//              SR.get_all_records / network.get_all_records ;
//              host_metrics.get_all_records (real host liveness + memory, resolved
//              from the `metrics` ref each host record carries)
//   lifecycle: VM.start / VM.clean_shutdown / VM.hard_shutdown / VM.hard_reboot /
//              VM.suspend / VM.resume ; VM.destroy
//   snapshots: VM.snapshot / VM.revert (snapshots are themselves VM objects)
//   clone    : VM.clone (CoW) / VM.copy (full)
//   migrate  : VM.pool_migrate (XenMotion)
//   events   : event.next (long-poll; surfaced via the provider event stream)
//
// XAPI replies are XML-RPC structs with Status="Success"|"Failure"; a Failure
// carries an ErrorDescription string array whose first element is the error code
// (e.g. HANDLE_INVALID, VM_BAD_POWER_STATE). mapXapiErr maps those to the contract
// sentinels. The seam methods are synchronous and DO NOT return errors (they mirror
// an in-memory model), so the live backend performs the RPC eagerly, records the last
// transport error, and flips healthy()->false on a hard transport failure.
package xen

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// liveBackend is the real, pure-Go XAPI XML-RPC backend.
type liveBackend struct {
	url    string
	client *http.Client

	mu       sync.RWMutex
	session  string
	ver      string
	healthOK bool
	lastErr  error
}

// LiveCaps is FullCaps plus the extension capability bits the REAL XAPI backend
// fulfils: storage/ISO write (VDI.create/destroy + HTTP import) and network write
// (network.create/destroy). The sim-backed xen.New keeps plain FullCaps (no
// extBackend behind it), so the default provider does NOT advertise these bits and
// the extension methods return ErrUnsupported.
//
// MINUS CapClone (2026-08-09): neither VM.clone nor VM.copy is called anywhere in this
// package — grep finds them only in comments. Provider.Clone copied the xapiVM struct and
// handed it to createVM, which is a bare VM.create with no VDI.create / VBD.create /
// VIF.create: on a real pool a "clone" produced a diskless, NIC-less VM reported as a
// succeeded task (audit findings §6 and §16). A capability bit is a promise the UI turns
// into an enabled button; the honest state is a greyed-out Clone with a reason. The bit
// returns the day this backend issues a real VM.copy (see Provider.Clone).
const LiveCaps = (FullCaps &^ vp.CapClone) | vp.CapStorageWrite | vp.CapNetworkWrite

// NewLive constructs a Provider backed by a REAL XAPI session. endpoint is the pool
// master URL ("https://xcp-master.example.com" or with a trailing "/"); user/pass are
// the XAPI credentials; insecure skips TLS verification (lab/self-signed certs).
func NewLive(id, endpoint, user, pass string, insecure bool, opts ...Option) (*Provider, error) {
	be, err := newLiveBackend(endpoint, user, pass, insecure)
	if err != nil {
		return nil, err
	}
	// The live XAPI backend services the storage/network extension contract
	// (VDI.create/destroy, network.create/destroy), so advertise LiveCaps.
	opts = append(opts, WithBackend(be), WithCaps(LiveCaps))
	return New(id, opts...), nil
}

// newLiveBackend dials XAPI and performs the official session.login_with_password
// handshake, caching the session ref + pool master version.
func newLiveBackend(endpoint, user, pass string, insecure bool) (*liveBackend, error) {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		return nil, fmt.Errorf("xen: empty XAPI endpoint")
	}
	tr := &http.Transport{}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	be := &liveBackend{
		url:    endpoint + "/",
		client: &http.Client{Timeout: 60 * time.Second, Transport: tr},
	}
	sess, err := be.login(user, pass)
	if err != nil {
		return nil, fmt.Errorf("xen: XAPI session.login_with_password: %w", err)
	}
	be.mu.Lock()
	be.session = sess
	be.healthOK = true
	be.mu.Unlock()
	// Best-effort: cache the pool master software version.
	if v := be.poolMasterVersion(); v != "" {
		be.mu.Lock()
		be.ver = v
		be.mu.Unlock()
	}
	return be, nil
}

// login performs session.login_with_password(user, pass, "", "") and returns the
// session opaque ref.
func (b *liveBackend) login(user, pass string) (string, error) {
	val, err := b.call("session.login_with_password",
		xmlrpcString(user), xmlrpcString(pass), xmlrpcString(""), xmlrpcString(""))
	if err != nil {
		return "", err
	}
	return val.text(), nil
}

// poolMasterVersion fetches host.get_all_records and returns the first host's
// product version (best-effort, used for HealthStatus.Version).
func (b *liveBackend) poolMasterVersion() string {
	for _, h := range b.listHosts() {
		if h.Version != "" {
			return h.Version
		}
	}
	return ""
}

// fail records a transport error; a hard transport failure marks the backend
// unhealthy. Logical XAPI failures (mapped via mapXapiErr) do not.
func (b *liveBackend) fail(err error) {
	if err == nil {
		return
	}
	b.mu.Lock()
	b.lastErr = err
	if isTransportError(err) {
		b.healthOK = false
	}
	b.mu.Unlock()
}

// isTransportError reports a connection/HTTP-level failure (not a logical XAPI
// Failure, which is an *xapiFault).
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	_, isFault := err.(*xapiFault)
	return !isFault
}

// --- connection / session ---

func (b *liveBackend) version() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.ver
}

func (b *liveBackend) healthy() bool {
	b.mu.RLock()
	sess := b.session
	ok := b.healthOK
	b.mu.RUnlock()
	if !ok || sess == "" {
		return false
	}
	// Active probe: session.get_uuid round-trips and validates the session.
	if _, err := b.callSession("session.get_uuid", xmlrpcString(sess)); err != nil {
		b.fail(err)
		return false
	}
	return true
}

func (b *liveBackend) close() error {
	b.mu.Lock()
	sess := b.session
	b.session = ""
	b.healthOK = false
	b.mu.Unlock()
	if sess != "" {
		_, _ = b.call("session.logout", xmlrpcString(sess))
	}
	return nil
}

// callSession invokes an XAPI method whose FIRST argument is the session ref. It
// carries no caller context (the seam methods it serves have none), so the request
// is bound to the http.Client timeout only.
func (b *liveBackend) callSession(method string, rest ...xmlrpcValue) (*xmlrpcValue, error) {
	return b.callSessionCtx(context.Background(), method, rest...)
}

// callSessionCtx is callSession bound to a caller context, so an API cancellation
// aborts the in-flight XML-RPC request. Used by the seam methods that DO receive a
// ctx (migrateVM, resetVM).
func (b *liveBackend) callSessionCtx(ctx context.Context, method string, rest ...xmlrpcValue) (*xmlrpcValue, error) {
	b.mu.RLock()
	sess := b.session
	b.mu.RUnlock()
	args := append([]xmlrpcValue{xmlrpcString(sess)}, rest...)
	return b.callCtx(ctx, method, args...)
}

// --- inventory (*.get_all_records) ---

// listHosts reads host.get_all_records and then RESOLVES REAL LIVENESS from the
// host_metrics objects those records point at.
//
// Why the second call: a XAPI host record has no "is this host alive" field. It carries
// a `metrics` opaque ref to a host_metrics object whose `live` field is the pool
// master's verdict (and whose memory_total/memory_free are the host's real memory
// figures). One host_metrics.get_all_records covers the whole pool, so this costs a
// single extra XML-RPC round-trip regardless of pool size.
//
// If that call fails, or a host's metrics object is missing from the answer, the host
// is left with LiveKnown=false and normalizeHost reports NodeUnknown. It is NEVER
// assumed live — that assumption is exactly what made a dead pool member read as
// healthy before 2026-08-09 (audit 2026-08-08, finding #4).
func (b *liveBackend) listHosts() []*xapiHost {
	val, err := b.callSession("host.get_all_records")
	if err != nil {
		b.fail(err)
		return nil
	}
	var out []*xapiHost
	for ref, rec := range val.structMap() {
		out = append(out, parseHostRecord(ref, rec))
	}
	b.resolveHostLiveness(out)
	return out
}

// resolveHostLiveness fills Live/LiveKnown (+ real memory) on every host whose
// host_metrics record can be read, via host_metrics.get_all_records keyed by the
// metrics opaque ref each host record carries. Hosts whose metrics record is absent or
// unreadable keep LiveKnown=false — an honest "unknown", never an optimistic "up".
func (b *liveBackend) resolveHostLiveness(hosts []*xapiHost) {
	if len(hosts) == 0 {
		return
	}
	val, err := b.callSession("host_metrics.get_all_records")
	if err != nil {
		b.fail(err)
		return // liveness stays unknown for every host: reported as NodeUnknown
	}
	byRef := val.structMap()
	if len(byRef) == 0 {
		return
	}
	for _, h := range hosts {
		if h.MetricsRef == "" {
			continue // host record carried no metrics ref -> liveness unknown
		}
		if rec, ok := byRef[h.MetricsRef]; ok {
			applyHostMetricsRecord(h, rec)
		}
	}
}

func (b *liveBackend) getHost(ref string) (*xapiHost, bool) {
	for _, h := range b.listHosts() {
		if h.Ref == ref {
			return h, true
		}
	}
	return nil, false
}

func (b *liveBackend) listVMs() []*xapiVM {
	val, err := b.callSession("VM.get_all_records")
	if err != nil {
		b.fail(err)
		return nil
	}
	var out []*xapiVM
	for ref, rec := range val.structMap() {
		v := parseVMRecord(ref, rec)
		if v == nil {
			continue // skip control domains/templates/snapshots per parse rules
		}
		out = append(out, v)
	}
	return out
}

func (b *liveBackend) getVM(ref string) (*xapiVM, bool) {
	for _, v := range b.listVMs() {
		if v.Ref == ref {
			return v, true
		}
	}
	return nil, false
}

func (b *liveBackend) listSRs() []*xapiSR {
	val, err := b.callSession("SR.get_all_records")
	if err != nil {
		b.fail(err)
		return nil
	}
	var out []*xapiSR
	for ref, rec := range val.structMap() {
		out = append(out, parseSRRecord(ref, rec))
	}
	return out
}

func (b *liveBackend) listNetworks() []*xapiNetwork {
	val, err := b.callSession("network.get_all_records")
	if err != nil {
		b.fail(err)
		return nil
	}
	var out []*xapiNetwork
	for ref, rec := range val.structMap() {
		out = append(out, parseNetworkRecord(ref, rec))
	}
	return out
}

func (b *liveBackend) pool() *xapiPool {
	val, err := b.callSession("pool.get_all_records")
	if err != nil {
		b.fail(err)
		return nil
	}
	for ref, rec := range val.structMap() {
		pl := parsePoolRecord(ref, rec)
		// The pool record references its master host; enrich HostRefs from hosts.
		if hosts := b.listHosts(); len(hosts) > 0 {
			pl.HostRefs = pl.HostRefs[:0]
			for _, h := range hosts {
				pl.HostRefs = append(pl.HostRefs, h.Ref)
			}
		}
		return pl
	}
	return nil
}

// --- lifecycle ---

func (b *liveBackend) createVM(v *xapiVM) {
	// XAPI VM.create requires a large record; real provisioning typically clones a
	// template. The frozen core builds an xapiVM and expects the backend to register
	// it. We issue VM.create with the essential fields; XAPI assigns the opaque ref.
	rec := xmlrpcStruct(map[string]xmlrpcValue{
		"name_label":            xmlrpcString(v.NameLabel),
		"name_description":      xmlrpcString(""),
		"user_version":          xmlrpcString("1"),
		"is_a_template":         xmlrpcBool(false),
		"memory_static_max":     xmlrpcString(strconv.FormatInt(v.MemoryB, 10)),
		"memory_dynamic_max":    xmlrpcString(strconv.FormatInt(v.MemoryB, 10)),
		"memory_dynamic_min":    xmlrpcString(strconv.FormatInt(v.MemoryB, 10)),
		"memory_static_min":     xmlrpcString(strconv.FormatInt(v.MemoryB, 10)),
		"VCPUs_max":             xmlrpcString(strconv.Itoa(v.VCPUsMax)),
		"VCPUs_at_startup":      xmlrpcString(strconv.Itoa(v.VCPUsMax)),
		"actions_after_shutdown": xmlrpcString("destroy"),
		"actions_after_reboot":  xmlrpcString("restart"),
		"actions_after_crash":   xmlrpcString("restart"),
		"HVM_boot_policy":       xmlrpcString(hvmPolicy(v)),
		"PV_bootloader":         xmlrpcString(""),
	})
	val, err := b.callSession("VM.create", rec)
	if err != nil {
		b.fail(err)
		return
	}
	if ref := val.text(); ref != "" {
		v.Ref = ref
	}
}

func hvmPolicy(v *xapiVM) string {
	if v.HVM {
		return "BIOS order"
	}
	return ""
}

func (b *liveBackend) destroyVM(ref string) {
	if _, err := b.callSession("VM.destroy", xmlrpcString(ref)); err != nil {
		b.fail(err)
	}
}

// setPowerState is the core xapiBackend seam method, which by construction returns no
// error. It delegates to powerVM and DISCARDS the answer — powerVM has already recorded
// the failure via fail(), which is what flips healthy() on a transport error, but the
// caller of this method has no way to learn the pool refused.
//
// NOTHING should call this when it needs to know whether the pool obeyed:
// Provider.PowerOp takes the powerBackend seam precisely so a refused VM.start /
// VM.clean_shutdown / VM.suspend can no longer be reported as a succeeded task. The
// remaining caller inside this package is DeleteVM's force shutdown (xen.go), which
// still discards the answer — see the honest note there.
func (b *liveBackend) setPowerState(ref string, s xapiPowerState) {
	_ = b.powerVM(context.Background(), ref, s)
}

// powerVM drives ref to the requested XAPI power_state with the OFFICIAL XenAPI calls
// and RETURNS what the pool answered, mapped to a contract sentinel by mapXapiErr
// (typically VM_BAD_POWER_STATE -> ErrConflict). It satisfies the powerBackend seam
// consumed by Provider.PowerOp.
//
// Two-call branches and what their outcome means:
//
//   - psRunning: XAPI has no single "power on" call — a Suspended VM needs VM.resume
//     and a Halted one needs VM.start. We try VM.resume first and fall back to VM.start,
//     so the error returned is the SECOND call's: if both fault (e.g. the VM is already
//     Running) the caller gets that fault, not silence.
//   - psHalted: VM.clean_shutdown asks the guest via the PV drivers; when that faults
//     (no tools installed, guest ignoring the request) we fall back to VM.hard_shutdown.
//     Returning nil there is truthful — the VM really did stop, just abruptly. Only a
//     failed hard_shutdown is reported as a failure.
//
// b.fail() is called on the error actually returned (never on the benign first-probe
// fault of a two-call branch): it is what marks the backend unhealthy on a
// connection-level failure. The difference with the pre-2026-08-09 code is that the
// error is ALSO returned, so the caller can no longer report a success the pool refused.
func (b *liveBackend) powerVM(ctx context.Context, ref string, s xapiPowerState) error {
	switch s {
	case psRunning:
		if _, rerr := b.callSessionCtx(ctx, "VM.resume",
			xmlrpcString(ref), xmlrpcBool(false), xmlrpcBool(false)); rerr == nil {
			return nil
		}
		if _, err := b.callSessionCtx(ctx, "VM.start",
			xmlrpcString(ref), xmlrpcBool(false), xmlrpcBool(false)); err != nil {
			b.fail(err)
			return mapXapiErr(err)
		}
		return nil
	case psHalted:
		if _, serr := b.callSessionCtx(ctx, "VM.clean_shutdown", xmlrpcString(ref)); serr == nil {
			return nil
		}
		if _, err := b.callSessionCtx(ctx, "VM.hard_shutdown", xmlrpcString(ref)); err != nil {
			b.fail(err)
			return mapXapiErr(err)
		}
		return nil
	case psSuspended:
		if _, err := b.callSessionCtx(ctx, "VM.suspend", xmlrpcString(ref)); err != nil {
			b.fail(err)
			return mapXapiErr(err)
		}
		return nil
	default:
		// No XenAPI call drives a VM to Paused via this seam (VM.pause exists but is
		// not part of the contract's PowerOp set), and a reset is VM.hard_reboot,
		// served by resetVM below. Refusing beats doing nothing and reporting OK.
		return fmt.Errorf("%w: xen: no power transition for target state %q", vp.ErrInvalidSpec, string(s))
	}
}

func (b *liveBackend) vmsOnHost(hostRef string) int {
	n := 0
	for _, v := range b.listVMs() {
		if v.ResidentOn == hostRef {
			n++
		}
	}
	return n
}

// --- snapshots ---

func (b *liveBackend) listSnapshots(ref string) []vp.Snapshot {
	// VM.get_snapshots returns the snapshot VM refs; fetch each record for detail.
	val, err := b.callSession("VM.get_snapshots", xmlrpcString(ref))
	if err != nil {
		b.fail(err)
		return nil
	}
	var out []vp.Snapshot
	for _, sv := range val.arrayValues() {
		snapRef := sv.text()
		if snapRef == "" || snapRef == "OpaqueRef:NULL" {
			continue
		}
		rec, rerr := b.callSession("VM.get_record", xmlrpcString(snapRef))
		if rerr != nil {
			continue
		}
		m := rec.structMapFlat()
		out = append(out, vp.Snapshot{
			ID:          snapRef,
			VMID:        ref,
			Name:        m["name_label"],
			Description: m["name_description"],
			ParentID:    ref,
			CreatedAt:   parseXapiTime(m["snapshot_time"]),
		})
	}
	return out
}

func (b *liveBackend) createSnapshot(ref string, snap vp.Snapshot) {
	if _, err := b.callSession("VM.snapshot", xmlrpcString(ref), xmlrpcString(snap.Name)); err != nil {
		b.fail(err)
	}
}

func (b *liveBackend) setCurrentSnapshot(ref, snapID string) bool {
	// VM.revert(snapshot_ref) reverts the parent VM to the snapshot's state.
	if _, err := b.callSession("VM.revert", xmlrpcString(snapID)); err != nil {
		b.fail(err)
		return false
	}
	return true
}

// --- optional seams consumed by the Provider (migration / reset / power) ---

// powerBackend is the OPTIONAL seam an xapiBackend may satisfy to perform a REAL power
// transition AND report what the pool answered. It exists for exactly the same reason
// as migrateBackend / resetBackend: the core xapiBackend.setPowerState returns nothing,
// so a VM.start / VM.clean_shutdown / VM.suspend the pool REFUSED (VM_BAD_POWER_STATE,
// HOST_NOT_ENOUGH_FREE_MEMORY, OPERATION_NOT_ALLOWED) used to be parked in
// liveBackend.lastErr — a field read NOWHERE in this repository — while PowerOp still
// handed the caller a TaskSucceeded (audit 2026-08-08, "racine commune" of findings
// 14/15/16 applied to xen.go:43-70). The live XML-RPC backend implements it; the
// simBackend does NOT, so Provider.PowerOp only touches the in-memory model for the sim
// and takes this transport for anything live.
type powerBackend interface {
	// powerVM drives vmID to the target XAPI power_state and returns the pool's answer
	// mapped to a contract sentinel — never a fabricated success.
	powerVM(ctx context.Context, vmID string, s xapiPowerState) error
}

// migrateBackend is the OPTIONAL seam an xapiBackend may satisfy to perform a REAL
// XenMotion. The live XML-RPC backend implements it; the simBackend does NOT, so
// Provider.MigrateVM re-places the VM inside the in-memory model for the sim and
// takes this transport for anything live. It is declared with an error return
// precisely because the core xapiBackend seam has none: a migration that fails must
// be able to say so.
type migrateBackend interface {
	// migrateVM moves vmID onto targetHost (a host opaque ref). A transport error or
	// XAPI Failure surfaces as a mapped contract sentinel — never a fabricated
	// success.
	migrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) error
}

// resetBackend is the OPTIONAL seam an xapiBackend may satisfy to perform a REAL
// hard power-cycle (VM.hard_reboot). The live XML-RPC backend implements it; the
// simBackend does NOT, so Provider.PowerOp(PowerReset) only touches the in-memory
// model for the sim and takes this transport for anything live.
type resetBackend interface {
	// resetVM hard-reboots vmID. The caller has already verified the VM is Running
	// (XAPI faults with VM_BAD_POWER_STATE otherwise).
	resetVM(ctx context.Context, vmID string) error
}

// migrateVM performs a REAL XenMotion via VM.pool_migrate(vm, host, options). It
// satisfies the migrateBackend seam consumed by Provider.MigrateVM.
//
// opts.Live is passed straight into XAPI's own "live" option key — the exact knob
// `xe vm-migrate live=…` sets — so XAPI, not this code, decides the mechanics. We
// make no claim about them.
//
// opts.TargetStorage is REFUSED rather than ignored: moving a VM's VDIs to another
// SR is VM.migrate_send (storage XenMotion), which needs a full VDI/VIF destination
// map and a network receive-token from the destination host. That transport is not
// implemented here, and pool_migrate cannot change SR — silently migrating the VM
// while leaving its disks on the old SR would be a fake success.
func (b *liveBackend) migrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) error {
	if strings.TrimSpace(opts.TargetStorage) != "" {
		return fmt.Errorf("%w: xen storage migration needs VM.migrate_send (not implemented); VM.pool_migrate cannot change SR",
			vp.ErrUnsupported)
	}
	xopts := xmlrpcStruct(map[string]xmlrpcValue{"live": xmlrpcString(strconv.FormatBool(opts.Live))})
	if _, err := b.callSessionCtx(ctx, "VM.pool_migrate",
		xmlrpcString(vmID), xmlrpcString(targetHost), xopts); err != nil {
		return mapXapiErr(err)
	}
	return nil
}

// resetVM performs a REAL hard power-cycle via VM.hard_reboot (the API behind
// `xe vm-reboot --force`). It satisfies the resetBackend seam consumed by
// Provider.PowerOp. An XAPI Failure (typically VM_BAD_POWER_STATE on a VM that is
// not Running) surfaces as a mapped contract sentinel — never a fabricated success.
func (b *liveBackend) resetVM(ctx context.Context, vmID string) error {
	if _, err := b.callSessionCtx(ctx, "VM.hard_reboot", xmlrpcString(vmID)); err != nil {
		return mapXapiErr(err)
	}
	return nil
}

// --- VM export (XVA over the XAPI HTTP handler) ---
//
// XenServer / XCP-ng do NOT export a VM via XML-RPC. Instead XAPI exposes a plain
// HTTP handler on the SAME host as the XML-RPC endpoint:
//
//	GET https://<master>/export?session_id=<sid>&uuid=<vm-uuid>
//	  (equivalently ...&ref=<vm-opaque-ref>)
//
// authenticated by an EXISTING XML-RPC session (the same session.login_with_password
// ref this backend already holds). The response body is the VM's XVA archive — a tar
// stream of the VM metadata + VHD disk images — streamed as it is produced. The XVA is
// what `xe vm-export` writes and what the import handler (/import) consumes, so this is
// the canonical V2V / backup artifact.
//
// exportStream builds that URL from the cached session + the VM uuid, issues the
// authenticated GET (honoring the same insecure-TLS http.Client as every other call),
// and returns the live response body as an io.ReadCloser the caller streams to disk —
// NEVER buffering it in memory. On any non-200 (401/403 = session refused, 404 =
// unknown VM, 500 = XAPI export error) it drains+closes the body and returns a CLEAR
// error carrying the HTTP status, never a placeholder. Content-Length (usually absent
// for a chunked XVA stream) is returned so the caller can show size when known.
func (b *liveBackend) exportStream(ctx context.Context, vmUUID string) (io.ReadCloser, int64, error) {
	b.mu.RLock()
	sess := b.session
	b.mu.RUnlock()
	if sess == "" {
		return nil, 0, fmt.Errorf("xen: export: no active XAPI session")
	}
	if strings.TrimSpace(vmUUID) == "" {
		return nil, 0, fmt.Errorf("xen: export: empty VM uuid")
	}
	// b.url is "<endpoint>/" (the XML-RPC path); the export handler lives on the same
	// host. Derive the base and hang /export off it.
	base := strings.TrimRight(b.url, "/")
	exportURL := base + "/export?session_id=" + url.QueryEscape(sess) +
		"&uuid=" + url.QueryEscape(vmUUID)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, exportURL, nil)
	if err != nil {
		return nil, 0, err
	}
	// XVA is an opaque binary tar stream.
	req.Header.Set("Accept", "application/octet-stream")

	resp, err := b.client.Do(req)
	if err != nil {
		b.fail(err)
		return nil, 0, fmt.Errorf("xen: export GET: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// Read a small slice of the error body for diagnostics, then close.
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		msg := strings.TrimSpace(string(snippet))
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, 0, fmt.Errorf("xen: export refused: HTTP %d (session rejected): %s",
				resp.StatusCode, msg)
		case http.StatusNotFound:
			return nil, 0, fmt.Errorf("xen: export: VM not found: HTTP %d: %s", resp.StatusCode, msg)
		default:
			return nil, 0, fmt.Errorf("xen: export failed: HTTP %d: %s", resp.StatusCode, msg)
		}
	}
	size := resp.ContentLength // -1 when the XVA is chunked (the common case)
	return resp.Body, size, nil
}

// --- XML-RPC transport ---

// call POSTs an XML-RPC methodCall to the XAPI endpoint and returns the decoded XAPI
// response value (the inner value of the {Status,Value} struct), or an *xapiFault.
func (b *liveBackend) call(method string, params ...xmlrpcValue) (*xmlrpcValue, error) {
	return b.callCtx(context.Background(), method, params...)
}

// callCtx is call bound to a caller context so an API cancellation aborts the
// in-flight request.
func (b *liveBackend) callCtx(ctx context.Context, method string, params ...xmlrpcValue) (*xmlrpcValue, error) {
	body, err := encodeMethodCall(method, params)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml")
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("xen: XAPI HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return decodeMethodResponse(raw)
}

// compile-time assertions: the live backend satisfies the core seam plus the
// migration / reset / power seams the Provider consults before it will touch its model.
var (
	_ xapiBackend    = (*liveBackend)(nil)
	_ migrateBackend = (*liveBackend)(nil)
	_ resetBackend   = (*liveBackend)(nil)
	_ powerBackend   = (*liveBackend)(nil)
)
