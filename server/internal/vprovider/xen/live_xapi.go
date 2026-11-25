// modeled on server/internal/vprovider/kvm/live_libvirt.go (see CASTOR-REUSE.md)
//
// live_xapi.go is the transport + session layer of the REAL Xen/XAPI backend. It
// speaks the XenAPI (XAPI) XML-RPC wire protocol using ONLY the Go standard library
// (net/http + encoding/xml), so it is CGO-free and adds nothing to go.mod.
//
// Design rules (owner rule #1: no fabricated data, no false success):
//   - every operation returns an error; nothing is swallowed. liveBackend
//     deliberately does NOT implement the void xapiBackend seam used by the
//     in-memory simulator, so the compiler guarantees the live path can never go
//     through a method that cannot report failure.
//   - the caller's context is propagated to every HTTP request.
//   - an expired session (XAPI Failure SESSION_INVALID) triggers ONE re-login and
//     ONE retry of the call (the failed call was not executed, so this is safe for
//     mutating calls too).
//   - XAPI Failures are mapped to the contract sentinels by mapXapiErr.
//
// The operations themselves live in live_records.go, live_ops.go, live_storage.go,
// live_guest.go, live_metrics.go, live_events.go and live_export.go.
package xen

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// LiveCaps is what a LIVE XAPI provider advertises: every operation below is
// implemented against XAPI and exercised by the wire-protocol tests
// (live_*_test.go). Beyond the core contract: host maintenance, templates, disk
// resize, hot-plug + ISO mount, storage volumes (list / create / delete), guest info
// from the Xen guest tools and CPU / memory resource control.
//
// The graphical console is offered as a stream (vp.ConsoleStreamProvider,
// CapConsoleStream): XAPI tunnels VNC over an HTTP CONNECT.
//
// Deliberately absent: CapConsole (there is no dialable VNC port, which is what the
// host:port ConsoleEndpoint describes), network write,
// disk QoS, storage migration, disk import.
const LiveCaps = FullCaps | vp.CapMaintenance | vp.CapTemplates | vp.CapDiskResize | vp.CapHotPlug |
	vp.CapStorageWrite | vp.CapGuestAgent | vp.CapResourceControl | vp.CapConsoleStream

const (
	// rpcTimeout bounds an ordinary XML-RPC call.
	rpcTimeout = 60 * time.Second
	// rpcLongTimeout bounds XAPI calls that are synchronous for the whole duration
	// of the operation (a full VM.copy, an evacuation, a clean shutdown...). The
	// caller's context still cuts them earlier.
	rpcLongTimeout = 6 * time.Hour
	// eventPollSeconds is the event.from long-poll window.
	eventPollSeconds = 30.0
)

// longRunning lists the XAPI messages that block until the operation completes.
var longRunning = map[string]bool{
	"VM.start": true, "VM.start_on": true, "VM.clean_shutdown": true, "VM.hard_shutdown": true,
	"VM.clean_reboot": true, "VM.hard_reboot": true, "VM.suspend": true, "VM.resume": true,
	"VM.snapshot": true, "VM.snapshot_with_quiesce": true, "VM.checkpoint": true,
	"VM.revert": true, "VM.clone": true, "VM.copy": true, "VM.provision": true,
	"VM.pool_migrate": true, "VM.destroy": true, "host.evacuate": true,
	"VDI.create": true, "VDI.destroy": true, "VDI.resize": true,
	"VBD.plug": true, "VBD.unplug": true, "VIF.plug": true, "VIF.unplug": true,
}

func callTimeout(method string) time.Duration {
	if longRunning[method] {
		return rpcLongTimeout
	}
	if method == "event.from" {
		return time.Duration(eventPollSeconds*float64(time.Second)) + rpcTimeout
	}
	return rpcTimeout
}

// liveBackend is the real, pure-Go XAPI XML-RPC backend.
type liveBackend struct {
	url  string // XML-RPC endpoint: "<base>/"
	base string // scheme://host[:port]

	rpc    *http.Client // XML-RPC calls (per-call deadline via context)
	stream *http.Client // HTTP handlers (/export_raw_vdi, /rrd_updates): no total timeout

	user, pass string

	loginMu sync.Mutex // serializes re-login

	mu             sync.RWMutex
	session        string
	ver            string
	closed         bool
	sessionInQuery bool // HTTP handlers refused the session cookie: use ?session_id=
}

// NewLive constructs a Provider backed by a REAL XAPI session. endpoint is the pool
// master URL ("https://xcp-master.example.com" or with a trailing "/"); user/pass are
// the XAPI credentials; insecure skips TLS verification (lab/self-signed certs).
func NewLive(id, endpoint, user, pass string, insecure bool, opts ...Option) (*Provider, error) {
	be, err := newLiveBackend(endpoint, user, pass, insecure)
	if err != nil {
		return nil, err
	}
	// Advertise only what the live backend really does (see LiveCaps).
	opts = append([]Option{WithCaps(LiveCaps)}, opts...)
	opts = append(opts, withLive(be))
	return New(id, opts...), nil
}

// newLiveBackend dials XAPI and performs the official session.login_with_password
// handshake, caching the session ref + pool master version.
func newLiveBackend(endpoint, user, pass string, insecure bool) (*liveBackend, error) {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		return nil, fmt.Errorf("xen: empty XAPI endpoint")
	}
	newTransport := func() *http.Transport {
		tr := &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 15 * time.Second,
			IdleConnTimeout:     90 * time.Second,
		}
		if insecure {
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // operator opt-in for lab/self-signed pools
		}
		return tr
	}
	// The streaming client has NO total timeout (a disk export runs for as long as
	// the disk is large); it is bounded by dial/TLS/response-header timeouts and by
	// the caller's context.
	streamTr := newTransport()
	streamTr.ResponseHeaderTimeout = 2 * time.Minute
	be := &liveBackend{
		url:    endpoint + "/",
		base:   endpoint,
		rpc:    &http.Client{Transport: newTransport()},
		stream: &http.Client{Transport: streamTr},
		user:   user,
		pass:   pass,
	}
	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	defer cancel()
	sess, err := be.login(ctx)
	if err != nil {
		return nil, fmt.Errorf("xen: XAPI session.login_with_password: %w", err)
	}
	be.mu.Lock()
	be.session = sess
	be.mu.Unlock()
	// Best-effort: cache the pool master software version (HealthStatus.Version).
	if hosts, herr := be.fetchHosts(ctx); herr == nil {
		for _, h := range hosts {
			if h.Version != "" {
				be.mu.Lock()
				be.ver = h.Version
				be.mu.Unlock()
				break
			}
		}
	}
	return be, nil
}

// login performs session.login_with_password(user, pass, version, originator) and
// returns the session opaque ref.
func (b *liveBackend) login(ctx context.Context) (string, error) {
	val, err := b.call(ctx, "session.login_with_password",
		xmlrpcString(b.user), xmlrpcString(b.pass), xmlrpcString("1.0"), xmlrpcString("unihv"))
	if err != nil {
		return "", err
	}
	sess := val.text()
	if sess == "" || sess == nullRef {
		return "", fmt.Errorf("xen: XAPI returned an empty session reference")
	}
	return sess, nil
}

var errNoSession = errors.New("xen: no active XAPI session (provider closed)")

func (b *liveBackend) currentSession() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.session
}

// relogin replaces a stale session. If another goroutine already replaced it, the
// fresh one is reused.
func (b *liveBackend) relogin(ctx context.Context, stale string) (string, error) {
	b.loginMu.Lock()
	defer b.loginMu.Unlock()
	b.mu.RLock()
	cur, closed := b.session, b.closed
	b.mu.RUnlock()
	if closed {
		return "", errNoSession
	}
	if cur != "" && cur != stale {
		return cur, nil
	}
	sess, err := b.login(ctx)
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	b.session = sess
	b.mu.Unlock()
	return sess, nil
}

func (b *liveBackend) version() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.ver
}

// ping round-trips an authenticated call (pool.get_all) to prove the session works.
func (b *liveBackend) ping(ctx context.Context) error {
	_, err := b.callSession(ctx, "pool.get_all")
	return err
}

func (b *liveBackend) close() error {
	b.mu.Lock()
	sess := b.session
	b.session = ""
	b.closed = true
	b.mu.Unlock()
	if sess == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := b.call(ctx, "session.logout", xmlrpcString(sess))
	return err
}

// callSession invokes an XAPI method whose FIRST argument is the session ref. A
// SESSION_INVALID failure triggers one re-login and one retry. The returned error
// is already mapped to the contract sentinels.
func (b *liveBackend) callSession(ctx context.Context, method string, rest ...xmlrpcValue) (*xmlrpcValue, error) {
	sess := b.currentSession()
	if sess == "" {
		return nil, errNoSession
	}
	withSession := func(s string) []xmlrpcValue {
		return append([]xmlrpcValue{xmlrpcString(s)}, rest...)
	}
	val, err := b.call(ctx, method, withSession(sess)...)
	if faultCode(err) == "SESSION_INVALID" {
		fresh, lerr := b.relogin(ctx, sess)
		if lerr != nil {
			return nil, fmt.Errorf("xen: XAPI session expired and re-login failed: %w", lerr)
		}
		val, err = b.call(ctx, method, withSession(fresh)...)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, mapXapiErr(err))
	}
	return val, nil
}

// void calls a session method and discards its result.
func (b *liveBackend) void(ctx context.Context, method string, rest ...xmlrpcValue) error {
	_, err := b.callSession(ctx, method, rest...)
	return err
}

// refCall calls a session method that returns an object reference and rejects an
// empty / NULL reference (a "created" object we cannot name is not a success).
func (b *liveBackend) refCall(ctx context.Context, method string, rest ...xmlrpcValue) (string, error) {
	val, err := b.callSession(ctx, method, rest...)
	if err != nil {
		return "", err
	}
	ref := val.text()
	if ref == "" || ref == nullRef {
		return "", fmt.Errorf("xen: %s returned no object reference", method)
	}
	return ref, nil
}

// call POSTs an XML-RPC methodCall to the XAPI endpoint and returns the decoded XAPI
// response value (the inner value of the {Status,Value} struct), or an *xapiFault.
func (b *liveBackend) call(ctx context.Context, method string, params ...xmlrpcValue) (*xmlrpcValue, error) {
	body, err := encodeMethodCall(method, params)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout(method))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml")
	resp, err := b.rpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("xen: XAPI HTTP %d: %s", resp.StatusCode, snippet(raw))
	}
	return decodeMethodResponse(raw)
}

func snippet(raw []byte) string {
	const max = 512
	s := strings.TrimSpace(string(raw))
	if len(s) > max {
		s = s[:max]
	}
	return s
}

// --- XAPI HTTP handlers (/export_raw_vdi, /rrd_updates) ---

// httpError is a non-200 answer from a XAPI HTTP handler.
type httpError struct {
	path   string
	status int
	body   string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("xen: %s: HTTP %d: %s", e.path, e.status, e.body)
}

func (e *httpError) refused() bool {
	return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden
}

// httpGet issues an authenticated GET against a XAPI HTTP handler and returns the
// 200 response (the caller owns and must close the body). The session travels in a
// "session_id" COOKIE, not in the URL, so it does not end up in proxy / access
// logs. A 401/403 triggers one re-login + retry; if the handler still refuses the
// cookie, the documented ?session_id= query form is tried once and remembered.
func (b *liveBackend) httpGet(ctx context.Context, path string, q url.Values) (*http.Response, error) {
	return b.httpGetAt(ctx, b.base, path, q)
}

// httpGetAt is httpGet against an explicit pool member base URL.
func (b *liveBackend) httpGetAt(ctx context.Context, base, path string, q url.Values) (*http.Response, error) {
	sess := b.currentSession()
	if sess == "" {
		return nil, errNoSession
	}
	b.mu.RLock()
	inQuery := b.sessionInQuery
	b.mu.RUnlock()

	resp, err := b.httpGetOnce(ctx, base, path, q, sess, inQuery)
	var he *httpError
	if !errors.As(err, &he) || !he.refused() {
		return resp, err
	}
	// The session may simply have expired.
	fresh, lerr := b.relogin(ctx, sess)
	if lerr != nil {
		return nil, fmt.Errorf("xen: XAPI session refused and re-login failed: %w", lerr)
	}
	resp, err = b.httpGetOnce(ctx, base, path, q, fresh, inQuery)
	if !errors.As(err, &he) || !he.refused() || inQuery {
		return resp, err
	}
	// A fresh session is still refused as a cookie: fall back to the query form.
	resp, err = b.httpGetOnce(ctx, base, path, q, fresh, true)
	if err == nil {
		b.mu.Lock()
		b.sessionInQuery = true
		b.mu.Unlock()
	}
	return resp, err
}

func (b *liveBackend) httpGetOnce(ctx context.Context, base, path string, q url.Values, sess string, inQuery bool) (*http.Response, error) {
	qq := url.Values{}
	for k, v := range q {
		qq[k] = v
	}
	if inQuery {
		qq.Set("session_id", sess)
	}
	u := base + path
	if enc := qq.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if !inQuery {
		req.Header.Set("Cookie", "session_id="+sess)
	}
	resp, err := b.stream.Do(req)
	if err != nil {
		return nil, fmt.Errorf("xen: GET %s: %w", path, redactSession(err, sess))
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, &httpError{path: path, status: resp.StatusCode, body: snippet(raw)}
	}
	return resp, nil
}

// redactSession removes the session ref from a transport error (url.Error embeds the
// full URL, which carries the session when the query form is in use).
func redactSession(err error, sess string) error {
	if err == nil || sess == "" {
		return err
	}
	msg := err.Error()
	esc := url.QueryEscape(sess)
	if !strings.Contains(msg, sess) && !strings.Contains(msg, esc) {
		return err
	}
	msg = strings.ReplaceAll(msg, sess, "REDACTED")
	msg = strings.ReplaceAll(msg, esc, "REDACTED")
	return errors.New(msg)
}
