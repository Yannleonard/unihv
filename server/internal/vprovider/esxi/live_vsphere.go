// modeled on server/internal/vprovider/kvm/live_libvirt.go (see CASTOR-REUSE.md)
//
// live_vsphere.go is the REAL VMware vSphere/ESXi backend. It is PURE Go — it speaks
// the official vSphere SOAP API via github.com/vmware/govmomi, which is itself
// CGO-free — so it compiles everywhere and carries NO build tag: the distroless,
// CGO_ENABLED=0 Linux image (D-005 / D-007) stays intact.
//
// This file holds the connection/session handling, the inventory reads, the
// HttpNfcLease export and the vim-fault -> contract-sentinel mapping. The write
// operations live in live_ops.go and the Provider-side wiring in live_provider.go.
//
// RULE: every method that talks to vSphere takes the caller's context and RETURNS
// its error. Nothing on the live path reports success without the vSphere task
// having succeeded, and nothing invents data. The legacy error-less vsphereBackend
// seam (esxi.go) is satisfied only for type compatibility: its read methods delegate
// to the error-returning ones and its write methods refuse (errLiveSeam) — the
// Provider never routes a live operation through them.
package esxi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/fault"
	"github.com/vmware/govmomi/nfc"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/performance"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/session/keepalive"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// keepAliveIdle is how often an idle session is touched so vCenter/ESXi does not
// expire it (the server-side idle timeout defaults to 30 minutes).
const keepAliveIdle = 5 * time.Minute

// errClosed is returned by every live operation after Close.
var errClosed = errors.New("esxi: vSphere connection is closed")

// errLiveSeam is returned by the legacy error-less write seam on the live backend.
var errLiveSeam = errors.New("esxi: internal error: live vSphere writes must go through the context-aware backend API")

// liveBackend is the real, pure-Go govmomi vSphere backend.
type liveBackend struct {
	endpoint string

	mu      sync.RWMutex
	client  *govmomi.Client
	ver     string
	lastErr error
	perf    *performance.Manager
	sess    *sessionRT

	// guestShutdownTimeout bounds how long a graceful stop waits for the guest to
	// power itself off after ShutdownGuest (see powerStop).
	guestShutdownTimeout time.Duration
}

// LiveCaps is what a LIVE vSphere provider advertises: the whole core contract
// (every operation is a real vSphere call, proven against vcsim) plus the optional
// interfaces implemented in live_provider.go:
//
//   - CapHotPlug         DeviceManager   (attach/detach disk + NIC, ISO mount/eject)
//   - CapDiskResize      DiskResizer     (grow a virtual disk)
//   - CapMaintenance     MaintenanceProvider (Enter/ExitMaintenanceMode_Task)
//   - CapTemplates       TemplateManager (MarkAsTemplate / MarkAsVirtualMachine)
//   - CapResourceControl ResourceController (CPU/memory reservation/limit/shares)
//
// Not advertised (not implemented for vSphere): CapConsole, CapNetworkWrite,
// CapStorageWrite, CapGuestAgent, CapDiskQoS, CapStorageMigrate, CapDiskImport.
const LiveCaps = FullCaps | vp.CapHotPlug | vp.CapDiskResize | vp.CapMaintenance |
	vp.CapTemplates | vp.CapResourceControl

// NewLive constructs a Provider backed by a REAL vSphere connection. endpoint is the
// vCenter/ESXi SDK URL ("vcenter.lab.local" or "https://vcenter/sdk"); user/pass are
// the SOAP credentials; insecure skips TLS verification (lab/self-signed certs).
func NewLive(id, endpoint, user, pass string, insecure bool, opts ...Option) (*Provider, error) {
	be, err := newLiveBackend(context.Background(), endpoint, user, pass, insecure)
	if err != nil {
		return nil, err
	}
	// Advertise only what the live backend really does (see LiveCaps).
	opts = append([]Option{WithCaps(LiveCaps)}, opts...)
	opts = append(opts, WithBackend(be))
	return New(id, opts...), nil
}

// newLiveBackend dials vSphere and runs the official SOAP login, then caches the
// server version. The SOAP transport is wrapped twice:
//
//   - govmomi's session/keepalive handler touches the session while it is idle so
//     it does not expire;
//   - sessionRT re-logs in ONCE and replays the request when the server answers
//     NotAuthenticated (session expired, vCenter restarted, session terminated).
func newLiveBackend(ctx context.Context, endpoint, user, pass string, insecure bool) (*liveBackend, error) {
	u, err := soap.ParseURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("esxi: parse vSphere URL %q: %w", endpoint, err)
	}
	if u == nil {
		return nil, fmt.Errorf("esxi: empty vSphere URL")
	}
	if user != "" {
		u.User = url.UserPassword(user, pass)
	}
	vimClient, err := vim25.NewClient(ctx, soap.NewClient(u, insecure))
	if err != nil {
		return nil, fmt.Errorf("esxi: vSphere SOAP connect: %w", err)
	}
	sess := &sessionRT{creds: u.User}
	if vimClient.ServiceContent.SessionManager != nil {
		sess.sm = *vimClient.ServiceContent.SessionManager
	}
	sess.inner = keepalive.NewHandlerSOAP(vimClient.RoundTripper, keepAliveIdle, nil)
	vimClient.RoundTripper = sess

	c := &govmomi.Client{Client: vimClient, SessionManager: session.NewManager(vimClient)}
	if u.User != nil {
		if err := c.Login(ctx, u.User); err != nil {
			return nil, fmt.Errorf("esxi: vSphere SOAP login: %w", err)
		}
	}
	return &liveBackend{
		endpoint:             endpoint,
		client:               c,
		ver:                  c.ServiceContent.About.FullName,
		sess:                 sess,
		guestShutdownTimeout: 3 * time.Minute,
	}, nil
}

// --- session keep-alive / re-login ---

// sessionRT is a soap.RoundTripper that transparently re-establishes an expired
// session: when a call fails with a NotAuthenticated fault it logs in again with the
// stored credentials and replays the call once. A failed re-login is reported as an
// error; the original fault is never swallowed.
type sessionRT struct {
	inner soap.RoundTripper
	sm    types.ManagedObjectReference
	creds *url.Userinfo

	mu  sync.Mutex
	gen int64 // bumped on every successful re-login
}

func (s *sessionRT) generation() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

func (s *sessionRT) RoundTrip(ctx context.Context, req, res soap.HasFault) error {
	gen := s.generation()
	err := s.inner.RoundTrip(ctx, req, res)
	if err == nil || s.creds == nil || !isNotAuthenticated(err) {
		return err
	}
	switch req.(type) {
	case *methods.LoginBody, *methods.LogoutBody:
		return err
	}
	if lerr := s.relogin(ctx, gen); lerr != nil {
		return fmt.Errorf("esxi: vSphere session expired and re-login failed: %w", lerr)
	}
	resetSOAPBody(res)
	return s.inner.RoundTrip(ctx, req, res)
}

// relogin logs in again unless another goroutine already did so since seenGen.
func (s *sessionRT) relogin(ctx context.Context, seenGen int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != seenGen {
		return nil // someone else already re-established the session
	}
	pass, _ := s.creds.Password()
	_, err := methods.Login(ctx, s.inner, &types.Login{
		This:     s.sm,
		UserName: s.creds.Username(),
		Password: pass,
	})
	if err != nil {
		return err
	}
	s.gen++
	return nil
}

// resetSOAPBody clears the response/fault of a method body so it can be reused for
// a replay (the SOAP decoder would otherwise leave the first attempt's fault set).
func resetSOAPBody(body soap.HasFault) {
	v := reflect.ValueOf(body)
	if v.Kind() != reflect.Ptr || v.Elem().Kind() != reflect.Struct {
		return
	}
	for _, name := range []string{"Res", "Fault_"} {
		if f := v.Elem().FieldByName(name); f.IsValid() && f.CanSet() {
			f.Set(reflect.Zero(f.Type()))
		}
	}
}

func isNotAuthenticated(err error) bool {
	return faultIs(err, &types.NotAuthenticated{})
}

// faultIs reports whether err carries a vim fault of exactly target's type, whether
// it arrived as a task error, a wrapped vim fault or a raw SOAP fault (whose detail
// govmomi may decode as a value rather than a pointer).
func faultIs(err error, target types.BaseMethodFault) bool {
	if err == nil {
		return false
	}
	if fault.Is(err, target) {
		return true
	}
	var detail any
	switch {
	case soap.IsSoapFault(err):
		detail = soap.ToSoapFault(err).VimFault()
	case soap.IsVimFault(err):
		detail = soap.ToVimFault(err)
	}
	if detail == nil {
		return false
	}
	rt := reflect.TypeOf(detail)
	if rt.Kind() != reflect.Ptr {
		rt = reflect.PointerTo(rt)
	}
	return rt == reflect.TypeOf(target)
}

// --- connection ---

// vim returns the vim25 client, or errClosed once the backend is closed.
func (b *liveBackend) vim() (*vim25.Client, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.client == nil {
		return nil, errClosed
	}
	return b.client.Client, nil
}

// note records the last error seen (surfaced by HealthCheck) and returns it.
func (b *liveBackend) note(err error) error {
	if err != nil {
		b.mu.Lock()
		b.lastErr = err
		b.mu.Unlock()
	}
	return err
}

// opCtx applies a default deadline when the caller's context carries none, so a
// hung vCenter can never block an operation forever.
func opCtx(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, has := ctx.Deadline(); has {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

func (b *liveBackend) version() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.ver
}

// probe round-trips to the server and verifies an authenticated session exists,
// re-logging in if it was lost. It returns nil only when the connection is usable.
func (b *liveBackend) probe(ctx context.Context) error {
	b.mu.RLock()
	c := b.client
	b.mu.RUnlock()
	if c == nil {
		return errClosed
	}
	ctx, cancel := opCtx(ctx, 10*time.Second)
	defer cancel()
	if _, err := methods.GetCurrentTime(ctx, c.Client); err != nil {
		return b.note(fmt.Errorf("esxi: vSphere unreachable: %w", err))
	}
	active, err := c.SessionManager.UserSession(ctx)
	if err != nil {
		return b.note(fmt.Errorf("esxi: vSphere session check: %w", err))
	}
	if active != nil {
		return nil
	}
	if b.sess == nil || b.sess.creds == nil {
		return b.note(errors.New("esxi: no authenticated vSphere session"))
	}
	if err := b.sess.relogin(ctx, b.sess.generation()); err != nil {
		return b.note(fmt.Errorf("esxi: vSphere re-login failed: %w", err))
	}
	return nil
}

func (b *liveBackend) healthy() bool { return b.probe(context.Background()) == nil }

func (b *liveBackend) close() error {
	b.mu.Lock()
	c := b.client
	b.client = nil
	b.perf = nil
	b.mu.Unlock()
	if c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return c.Logout(ctx)
	}
	return nil
}

// --- inventory walks (view.Manager + property.Collector) ---

// retrieve walks a ContainerView of one managed-object kind and fills dst (a pointer
// to a slice of mo.* structs) using the property collector. This is the canonical
// govmomi inventory pattern. A failure is RETURNED — never turned into an empty list.
func (b *liveBackend) retrieve(ctx context.Context, kind string, props []string, dst any) error {
	c, err := b.vim()
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, 60*time.Second)
	defer cancel()
	v, err := view.NewManager(c).CreateContainerView(ctx, c.ServiceContent.RootFolder, []string{kind}, true)
	if err != nil {
		return b.note(fmt.Errorf("esxi: list %s: %w", kind, mapVimErr(err)))
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer dcancel()
		_ = v.Destroy(dctx)
	}()
	if err := v.Retrieve(ctx, []string{kind}, props, dst); err != nil {
		return b.note(fmt.Errorf("esxi: list %s: %w", kind, mapVimErr(err)))
	}
	return nil
}

// retrieveOne reads properties of a single managed object. An unknown reference is
// reported as vp.ErrNotFound.
func (b *liveBackend) retrieveOne(ctx context.Context, ref types.ManagedObjectReference, props []string, dst any) error {
	c, err := b.vim()
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, 30*time.Second)
	defer cancel()
	gen := int64(0)
	if b.sess != nil {
		gen = b.sess.generation()
	}
	err = property.DefaultCollector(c).RetrieveOne(ctx, ref, props, dst)
	// Some servers answer an unauthenticated property read with a per-property
	// NotAuthenticated "missing set" instead of a SOAP fault, which the transport
	// wrapper cannot see: re-login here and read again.
	if err != nil && isNotAuthenticated(err) && b.sess != nil && b.sess.creds != nil {
		if lerr := b.sess.relogin(ctx, gen); lerr != nil {
			return fmt.Errorf("esxi: vSphere session expired and re-login failed: %w", lerr)
		}
		err = property.DefaultCollector(c).RetrieveOne(ctx, ref, props, dst)
	}
	if err != nil {
		return mapVimErr(err)
	}
	return nil
}

var (
	vmProps   = []string{"name", "config", "runtime", "guest", "snapshot"}
	hostProps = []string{"name", "parent", "runtime", "hardware.cpuInfo", "hardware.memorySize",
		"summary", "config.product", "vm"}
)

func vmRef(id string) types.ManagedObjectReference {
	return types.ManagedObjectReference{Type: "VirtualMachine", Value: id}
}

func hostRef(id string) types.ManagedObjectReference {
	return types.ManagedObjectReference{Type: "HostSystem", Value: id}
}

// hostClusters maps every HostSystem moRef to its owning ClusterComputeResource
// moRef ("" for a standalone host).
func (b *liveBackend) hostClusters(ctx context.Context) (map[string]string, error) {
	var hosts []mo.HostSystem
	if err := b.retrieve(ctx, "HostSystem", []string{"parent"}, &hosts); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(hosts))
	for i := range hosts {
		cl := ""
		if p := hosts[i].Parent; p != nil && p.Type == "ClusterComputeResource" {
			cl = p.Value
		}
		out[hosts[i].Self.Value] = cl
	}
	return out, nil
}

// vms lists every VirtualMachine (templates included, flagged by a label).
func (b *liveBackend) vms(ctx context.Context) ([]*vsphereVM, error) {
	var list []mo.VirtualMachine
	if err := b.retrieve(ctx, "VirtualMachine", vmProps, &list); err != nil {
		return nil, err
	}
	clusters, err := b.hostClusters(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*vsphereVM, 0, len(list))
	for i := range list {
		vm := convertVM(&list[i])
		vm.ClusterID = clusters[vm.HostRef]
		out = append(out, vm)
	}
	return out, nil
}

// vm reads one VirtualMachine by moRef (vp.ErrNotFound when it does not exist).
func (b *liveBackend) vm(ctx context.Context, id string) (*vsphereVM, error) {
	if strings.TrimSpace(id) == "" {
		return nil, vp.ErrNotFound
	}
	var moVM mo.VirtualMachine
	if err := b.retrieveOne(ctx, vmRef(id), vmProps, &moVM); err != nil {
		return nil, err
	}
	if moVM.Self.Value == "" {
		return nil, vp.ErrNotFound
	}
	vm := convertVM(&moVM)
	if vm.HostRef != "" {
		var h mo.HostSystem
		if err := b.retrieveOne(ctx, hostRef(vm.HostRef), []string{"parent"}, &h); err == nil &&
			h.Parent != nil && h.Parent.Type == "ClusterComputeResource" {
			vm.ClusterID = h.Parent.Value
		}
	}
	return vm, nil
}

func (b *liveBackend) hosts(ctx context.Context) ([]*vsphereHost, error) {
	var list []mo.HostSystem
	if err := b.retrieve(ctx, "HostSystem", hostProps, &list); err != nil {
		return nil, err
	}
	out := make([]*vsphereHost, 0, len(list))
	for i := range list {
		out = append(out, convertHost(&list[i]))
	}
	return out, nil
}

func (b *liveBackend) host(ctx context.Context, id string) (*vsphereHost, error) {
	if strings.TrimSpace(id) == "" {
		return nil, vp.ErrNotFound
	}
	var h mo.HostSystem
	if err := b.retrieveOne(ctx, hostRef(id), hostProps, &h); err != nil {
		return nil, err
	}
	if h.Self.Value == "" {
		return nil, vp.ErrNotFound
	}
	return convertHost(&h), nil
}

func (b *liveBackend) clusters(ctx context.Context) ([]*vsphereCluster, error) {
	var cls []mo.ClusterComputeResource
	if err := b.retrieve(ctx, "ClusterComputeResource", []string{"name", "host", "configuration"}, &cls); err != nil {
		return nil, err
	}
	out := make([]*vsphereCluster, 0, len(cls))
	for i := range cls {
		out = append(out, convertCluster(&cls[i]))
	}
	return out, nil
}

func (b *liveBackend) cluster(ctx context.Context, id string) (*vsphereCluster, error) {
	cls, err := b.clusters(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range cls {
		if c.MoRef == id {
			return c, nil
		}
	}
	return nil, vp.ErrNotFound
}

func (b *liveBackend) datastores(ctx context.Context) ([]*vsphereDatastore, error) {
	var dss []mo.Datastore
	if err := b.retrieve(ctx, "Datastore", []string{"name", "summary", "host"}, &dss); err != nil {
		return nil, err
	}
	out := make([]*vsphereDatastore, 0, len(dss))
	for i := range dss {
		out = append(out, convertDatastore(&dss[i]))
	}
	return out, nil
}

func (b *liveBackend) networks(ctx context.Context) ([]*vsphereNetwork, error) {
	var nets []mo.Network
	if err := b.retrieve(ctx, "Network", []string{"name"}, &nets); err != nil {
		return nil, err
	}
	out := make([]*vsphereNetwork, 0, len(nets))
	for i := range nets {
		out = append(out, convertNetwork(&nets[i]))
	}
	return out, nil
}

// --- legacy error-less seam (type compatibility only; see file header) ---

func (b *liveBackend) listHosts() []*vsphereHost {
	out, _ := b.hosts(context.Background())
	return out
}

func (b *liveBackend) getHost(moRef string) (*vsphereHost, bool) {
	h, err := b.host(context.Background(), moRef)
	return h, err == nil
}

func (b *liveBackend) listVMs() []*vsphereVM {
	out, _ := b.vms(context.Background())
	return out
}

func (b *liveBackend) getVM(moRef string) (*vsphereVM, bool) {
	vm, err := b.vm(context.Background(), moRef)
	return vm, err == nil
}

func (b *liveBackend) listClusters() []*vsphereCluster {
	out, _ := b.clusters(context.Background())
	return out
}

func (b *liveBackend) getCluster(moRef string) (*vsphereCluster, bool) {
	c, err := b.cluster(context.Background(), moRef)
	return c, err == nil
}

func (b *liveBackend) listDatastores() []*vsphereDatastore {
	out, _ := b.datastores(context.Background())
	return out
}

func (b *liveBackend) listNetworks() []*vsphereNetwork {
	out, _ := b.networks(context.Background())
	return out
}

func (b *liveBackend) vmsOnHost(hostID string) int {
	h, err := b.host(context.Background(), hostID)
	if err != nil || h.VMCount == nil {
		return 0
	}
	return *h.VMCount
}

func (b *liveBackend) listSnapshots(moRef string) []vp.Snapshot {
	out, _ := b.snapshots(context.Background(), moRef)
	return out
}

func (b *liveBackend) createVM(*vsphereVM) error                { return errLiveSeam }
func (b *liveBackend) destroyVM(string) error                   { return errLiveSeam }
func (b *liveBackend) setPower(string, powerState) error        { return errLiveSeam }
func (b *liveBackend) createSnapshot(string, vp.Snapshot) error { return errLiveSeam }
func (b *liveBackend) setCurrentSnapshot(string, string) bool   { return false }

// --- OVF/VMDK export via HttpNfcLease ---

// exportLeaseReader streams the disk(s) of an exported VM through the device URLs
// handed out by an HttpNfcLease, then completes the lease on Close. It is the REAL
// export transport: bytes come straight off the ESXi/vCenter host's NFC export
// endpoint (the same mechanism ovftool / `govc export.ovf` use). It NEVER fabricates
// content — a transport or lease failure surfaces as a read/close error.
type exportLeaseReader struct {
	ctx    context.Context
	client *vim25.Client
	lease  *nfc.Lease
	items  []nfc.FileItem

	cur     io.ReadCloser // body of the disk currently being streamed
	idx     int           // index into items of the disk currently being streamed
	keeper  *leaseKeeper  // periodically reports progress so the lease does not expire
	doneErr error         // sticky terminal error
	done    bool
}

func (r *exportLeaseReader) Read(p []byte) (int, error) {
	if r.done {
		if r.doneErr != nil {
			return 0, r.doneErr
		}
		return 0, io.EOF
	}
	for {
		if r.cur == nil {
			if r.idx >= len(r.items) {
				// All device files streamed: complete the lease so the host releases it.
				r.finish(nil)
				if r.doneErr != nil {
					return 0, r.doneErr
				}
				return 0, io.EOF
			}
			item := r.items[r.idx]
			// GET the device URL: the host streams the disk as a stream-optimized
			// VMDK. This is the same NFC export endpoint ovftool/govc download from.
			body, _, err := r.client.Download(r.ctx, item.URL, &soap.Download{Method: "GET"})
			if err != nil {
				r.finish(err)
				return 0, r.doneErr
			}
			r.cur = body
		}
		n, err := r.cur.Read(p)
		if n > 0 {
			return n, nil
		}
		if err == io.EOF {
			_ = r.cur.Close()
			r.cur = nil
			r.idx++
			continue // move to the next disk (or EOF/complete)
		}
		if err != nil {
			r.finish(err)
			return 0, r.doneErr
		}
		// n==0, err==nil: loop and read again.
	}
}

// finish completes (or, on error, aborts) the lease exactly once and stops the keeper.
func (r *exportLeaseReader) finish(streamErr error) {
	if r.done {
		return
	}
	r.done = true
	if r.cur != nil {
		_ = r.cur.Close()
		r.cur = nil
	}
	if r.keeper != nil {
		r.keeper.stop()
	}
	if streamErr != nil {
		_ = r.lease.Abort(r.ctx, nil)
		r.doneErr = fmt.Errorf("esxi: export stream failed: %w", streamErr)
		return
	}
	if err := r.lease.Complete(r.ctx); err != nil {
		r.doneErr = fmt.Errorf("esxi: export lease complete: %w", err)
	}
}

func (r *exportLeaseReader) Close() error {
	r.finish(nil)
	if r.doneErr != nil && r.doneErr != io.EOF {
		return r.doneErr
	}
	return nil
}

// leaseKeeper drives HttpNfcLeaseProgress in the background so an in-flight export
// lease is not reclaimed by the host while a slow consumer drains the stream.
type leaseKeeper struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func startLeaseKeeper(lease *nfc.Lease) *leaseKeeper {
	ctx, cancel := context.WithCancel(context.Background())
	k := &leaseKeeper{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(k.done)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = lease.Progress(ctx, 50)
			}
		}
	}()
	return k
}

func (k *leaseKeeper) stop() {
	if k == nil {
		return
	}
	k.cancel()
	<-k.done
}

// exportLease obtains the HttpNfcLease that backs the export. The PRIMARY, production
// path is VirtualMachine.ExportVm (full-VM OVF/VMDK export) — exactly what a real
// ESXi/vCenter host implements. Some servers (notably govmomi's vcsim simulator, used
// in CI) do not implement ExportVm on a VirtualMachine but DO implement the identical
// HttpNfcLease export on a snapshot (ExportSnapshot); when ExportVm is rejected with
// "does not implement", we transparently fall back to exporting the VM's current
// snapshot (creating an ephemeral one if none exists). Both yield the SAME lease ->
// device-URL download mechanism, so the streaming code is exercised identically.
func (b *liveBackend) exportLease(ctx context.Context, vm *object.VirtualMachine) (*nfc.Lease, error) {
	lease, err := vm.Export(ctx)
	if err == nil {
		return lease, nil
	}
	if !strings.Contains(strings.ToLower(err.Error()), "does not implement") {
		return nil, err
	}
	// Fallback (e.g. vcsim): export via the current snapshot's HttpNfcLease.
	snapRef, serr := b.currentOrEphemeralSnapshot(ctx, vm)
	if serr != nil {
		return nil, err // surface the original ExportVm error
	}
	return vm.ExportSnapshot(ctx, snapRef)
}

// currentOrEphemeralSnapshot returns the VM's current snapshot moRef, creating a
// throwaway one if the VM has none (the ephemeral snapshot is left in place for the
// export; a real host uses ExportVm and never reaches here).
func (b *liveBackend) currentOrEphemeralSnapshot(ctx context.Context, vm *object.VirtualMachine) (*types.ManagedObjectReference, error) {
	var moVM mo.VirtualMachine
	if err := b.retrieveOne(ctx, vm.Reference(), []string{"snapshot"}, &moVM); err != nil {
		return nil, err
	}
	if moVM.Snapshot != nil && moVM.Snapshot.CurrentSnapshot != nil {
		ref := *moVM.Snapshot.CurrentSnapshot
		return &ref, nil
	}
	t, err := vm.CreateSnapshot(ctx, "unihv-export", "ephemeral export snapshot", false, false)
	if err != nil {
		return nil, err
	}
	res, err := t.WaitForResult(ctx, nil)
	if err != nil {
		return nil, err
	}
	ref, ok := res.Result.(types.ManagedObjectReference)
	if !ok {
		return nil, fmt.Errorf("esxi: CreateSnapshot returned no snapshot ref")
	}
	return &ref, nil
}

// export performs a REAL OVF/VMDK export of the VM via HttpNfcLease
// (VirtualMachine.ExportVm -> HttpNfcLease -> device URL download). It returns a
// streaming io.ReadCloser over the VM's disk file(s) plus the lease-reported total
// size and disk count. On any failure (host refuses the lease, VM in a state that
// forbids export, transport error) it returns a clear error and NEVER a placeholder.
//
// The lease and the returned reader deliberately live on a background context: the
// stream is drained long after ExportVM returned, by a backup/V2V job whose own
// context governs how long it keeps reading. Closing the reader ends the lease.
func (b *liveBackend) export(moRef string) (io.ReadCloser, int64, int, error) {
	client, err := b.vim()
	if err != nil {
		return nil, 0, 0, err
	}
	vm := object.NewVirtualMachine(client, vmRef(moRef))
	ctx := context.Background()
	lease, err := b.exportLease(ctx, vm)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("esxi: start export lease: %w", mapVimErr(b.note(err)))
	}
	// Wait for the lease to become ready and resolve the device URLs (export => nil
	// import items).
	info, err := lease.Wait(ctx, nil)
	if err != nil {
		_ = lease.Abort(ctx, nil)
		return nil, 0, 0, fmt.Errorf("esxi: export lease not ready: %w", mapVimErr(err))
	}
	if len(info.Items) == 0 {
		_ = lease.Abort(ctx, nil)
		return nil, 0, 0, fmt.Errorf("esxi: export lease returned no device files for %s", moRef)
	}
	var size int64
	for _, it := range info.Items {
		size += it.Size
	}
	if size == 0 {
		size = info.TotalDiskCapacityInKB * 1024
	}
	r := &exportLeaseReader{
		ctx:    ctx,
		client: client,
		lease:  lease,
		items:  info.Items,
		keeper: startLeaseKeeper(lease),
	}
	return r, size, len(info.Items), nil
}

// --- vim fault -> contract sentinel mapping ---

// mapVimErr maps a vim25/SOAP fault (direct SOAP fault or task error) to a contract
// sentinel, keeping the original message as detail. Unknown errors pass through
// unchanged — they are never converted into a success.
func mapVimErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, vp.ErrNotFound) || errors.Is(err, vp.ErrConflict) ||
		errors.Is(err, vp.ErrInvalidSpec) || errors.Is(err, vp.ErrUnsupported) {
		return err
	}
	is := func(targets ...types.BaseMethodFault) bool {
		for _, t := range targets {
			if faultIs(err, t) {
				return true
			}
		}
		return false
	}
	switch {
	case is(&types.ManagedObjectNotFound{}, &types.NotFound{}):
		return fmt.Errorf("%w: %v", vp.ErrNotFound, err)
	case is(&types.InvalidPowerState{}, &types.InvalidState{}, &types.ConcurrentAccess{},
		&types.ResourceInUse{}, &types.FileLocked{}, &types.DuplicateName{},
		&types.AlreadyExists{}, &types.FileAlreadyExists{}, &types.TaskInProgress{},
		&types.ToolsUnavailable{}, &types.VmConfigFault{}):
		return fmt.Errorf("%w: %v", vp.ErrConflict, err)
	case is(&types.InvalidArgument{}, &types.InvalidVmConfig{}, &types.InvalidDeviceSpec{},
		&types.InvalidDeviceOperation{}, &types.InvalidDatastore{}, &types.InvalidName{},
		&types.NotSupported{}, &types.InvalidRequest{}):
		return fmt.Errorf("%w: %v", vp.ErrInvalidSpec, err)
	}
	return err
}

var _ vsphereBackend = (*liveBackend)(nil)
