package api

import (
	"bytes"
	"context"
	"crypto/des"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

// ---------------------------------------------------------------------------
// fake RFB (VNC) server: a real TCP listener speaking the RFB handshake.
// ---------------------------------------------------------------------------

const fakeRFBName = "fake-vm-display"

// fakeRFBConn is one accepted connection of the fake server.
type fakeRFBConn struct {
	c          net.Conn
	authOK     bool          // the VNC authentication response was correct
	clientInit chan struct{} // closed once ClientInit was received
	closed     chan struct{} // closed when the connection ended (peer closed / error)
}

// fakeRFB is an in-process VNC server. After the handshake (ProtocolVersion,
// security, ClientInit/ServerInit) it echoes every byte it receives.
type fakeRFB struct {
	t        *testing.T
	ln       net.Listener
	version  string // banner, default "RFB 003.008\n"
	password string // "" = security type None, else VNC authentication
	secTypes []byte // overrides the offered security types (3.7/3.8)
	conns    chan *fakeRFBConn
}

func newFakeRFB(t *testing.T, password string) *fakeRFB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeRFB{t: t, ln: ln, version: "RFB 003.008\n", password: password, conns: make(chan *fakeRFBConn, 16)}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fc := &fakeRFBConn{c: c, clientInit: make(chan struct{}), closed: make(chan struct{})}
			f.conns <- fc
			go f.serve(fc)
		}
	}()
	return f
}

func (f *fakeRFB) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

// next returns the next connection the fake server accepted.
func (f *fakeRFB) next(t *testing.T) *fakeRFBConn {
	t.Helper()
	select {
	case c := <-f.conns:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("the fake VNC server was never dialled")
		return nil
	}
}

// vncKey is the VNC DES key of a password, written independently of the
// production code: 8 bytes, zero padded, each byte bit-mirrored.
func vncKey(password string) []byte {
	key := make([]byte, 8)
	copy(key, password)
	for i, b := range key {
		var m byte
		for bit := 0; bit < 8; bit++ {
			if b&(1<<bit) != 0 {
				m |= 1 << (7 - bit)
			}
		}
		key[i] = m
	}
	return key
}

func (f *fakeRFB) serve(fc *fakeRFBConn) {
	c := fc.c
	defer close(fc.closed)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(c, f.version); err != nil {
		return
	}
	var ver [12]byte
	if _, err := io.ReadFull(c, ver[:]); err != nil {
		return
	}
	minor := 8
	_, _ = fmt.Sscanf(string(ver[:]), "RFB 003.%03d\n", &minor)
	sec := byte(1)
	if f.password != "" {
		sec = 2
	}
	if minor == 3 {
		_, _ = c.Write([]byte{0, 0, 0, sec})
	} else {
		types := []byte{sec}
		if f.secTypes != nil {
			types = f.secTypes
		}
		_, _ = c.Write(append([]byte{byte(len(types))}, types...))
		var sel [1]byte
		if _, err := io.ReadFull(c, sel[:]); err != nil {
			return
		}
		sec = sel[0]
	}
	if sec == 2 {
		challenge := make([]byte, 16)
		_, _ = rand.Read(challenge)
		_, _ = c.Write(challenge)
		resp := make([]byte, 16)
		if _, err := io.ReadFull(c, resp); err != nil {
			return
		}
		block, _ := des.NewCipher(vncKey(f.password))
		want := make([]byte, 16)
		block.Encrypt(want[:8], challenge[:8])
		block.Encrypt(want[8:], challenge[8:])
		if !bytes.Equal(resp, want) {
			reason := "Authentication failed"
			msg := binary.BigEndian.AppendUint32([]byte{0, 0, 0, 1}, uint32(len(reason)))
			_, _ = c.Write(append(msg, reason...))
			return
		}
		fc.authOK = true
	}
	if sec == 2 || minor == 8 {
		_, _ = c.Write([]byte{0, 0, 0, 0}) // SecurityResult OK
	}
	var shared [1]byte
	if _, err := io.ReadFull(c, shared[:]); err != nil { // ClientInit
		return
	}
	close(fc.clientInit)
	if _, err := c.Write(fakeServerInit()); err != nil {
		return
	}
	buf := make([]byte, 4096)
	for {
		n, err := c.Read(buf)
		if n > 0 {
			if _, werr := c.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// fakeServerInit is a valid ServerInit: 800x600, 32bpp true colour, a name.
func fakeServerInit() []byte {
	b := []byte{0x03, 0x20, 0x02, 0x58} // width 800, height 600
	b = append(b, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0)
	b = binary.BigEndian.AppendUint32(b, uint32(len(fakeRFBName)))
	return append(b, fakeRFBName...)
}

// ---------------------------------------------------------------------------
// fake hypervisor providers
// ---------------------------------------------------------------------------

// consoleHV is a hypervisor whose Console() returns a configurable endpoint
// (the KVM shape: a VNC host:port + a ticket).
type consoleHV struct {
	*sim.Provider
	id   string
	kind vprovider.HypervisorKind
	caps vprovider.CapabilityMatrix

	mu     sync.Mutex
	ep     *vprovider.ConsoleEndpoint
	epErr  error
	gotVMs []string
}

func (h *consoleHV) ID() string                               { return h.id }
func (h *consoleHV) Kind() vprovider.HypervisorKind           { return h.kind }
func (h *consoleHV) Capabilities() vprovider.CapabilityMatrix { return h.caps }
func (h *consoleHV) Console(_ context.Context, vmID string) (*vprovider.ConsoleEndpoint, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gotVMs = append(h.gotVMs, vmID)
	if h.epErr != nil {
		return nil, h.epErr
	}
	ep := *h.ep
	return &ep, nil
}

// streamHV is a hypervisor that opens the console itself and returns a stream
// (the Xen shape). It does NOT advertise CapConsole.
type streamHV struct {
	consoleHV
	open func(ctx context.Context, vmID string) (io.ReadWriteCloser, error)
}

func (h *streamHV) ConsoleStream(ctx context.Context, vmID string) (io.ReadWriteCloser, error) {
	h.mu.Lock()
	h.gotVMs = append(h.gotVMs, vmID)
	h.mu.Unlock()
	return h.open(ctx, vmID)
}

func newKVMConsoleHV(id string, f *fakeRFB, password string) *consoleHV {
	return &consoleHV{
		Provider: sim.New(id), id: id, kind: vprovider.KindKVM, caps: sim.FullCaps | vprovider.CapConsole,
		ep: &vprovider.ConsoleEndpoint{Kind: vprovider.ConsoleVNC, Host: "127.0.0.1", Port: f.port(), Password: password},
	}
}

func newStreamHV(id string, f *fakeRFB) *streamHV {
	h := &streamHV{consoleHV: consoleHV{
		Provider: sim.New(id), id: id, kind: vprovider.KindXen,
		caps: (sim.FullCaps &^ vprovider.CapConsole) | vprovider.CapConsoleStream,
	}}
	h.open = func(ctx context.Context, _ string) (io.ReadWriteCloser, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", f.ln.Addr().String())
	}
	return h
}

// ---------------------------------------------------------------------------
// test client
// ---------------------------------------------------------------------------

type rfbTestEnv struct {
	*testEnv
	ts     *httptest.Server
	origin string
	host   string
}

func newRFBTestEnv(t *testing.T) *rfbTestEnv {
	t.Helper()
	e := newTestEnv(t)
	ts := httptest.NewServer(e.mux)
	t.Cleanup(ts.Close)
	_, port, _ := net.SplitHostPort(ts.Listener.Addr().String())
	return &rfbTestEnv{testEnv: e, ts: ts, origin: "http://localhost:" + port, host: "localhost:" + port}
}

func rfbPath(pid, vmID string) string {
	return "/api/v1/vm/providers/" + url.PathEscape(pid) + "/vms/" + url.PathEscape(vmID) + "/console/rfb"
}

// dial opens the console WebSocket like a browser (cookie + same Origin).
func (e *rfbTestEnv) dial(ctx context.Context, path string, cookies []*http.Cookie, origin string) (*websocket.Conn, *http.Response, error) {
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	if cookies != nil {
		hdr.Set("Cookie", cookieHeader(cookies))
	}
	return websocket.Dial(ctx, "ws://"+e.ts.Listener.Addr().String()+path, &websocket.DialOptions{
		HTTPHeader: hdr, Host: e.host, Subprotocols: []string{"binary"},
	})
}

// mustDial dials and fails the test unless the upgrade succeeded.
func (e *rfbTestEnv) mustDial(t *testing.T, ctx context.Context, path string, cookies []*http.Cookie) (*websocket.Conn, net.Conn) {
	t.Helper()
	conn, resp, err := e.dial(ctx, path, cookies, e.origin)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("console websocket not opened: status=%d err=%v", status, err)
	}
	if conn.Subprotocol() != "binary" {
		t.Errorf("subprotocol = %q, want binary", conn.Subprotocol())
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn, websocket.NetConn(ctx, conn, websocket.MessageBinary)
}

// rfbBrowserHandshake plays the browser side up to (excluding) ClientInit and
// returns nil, or the refusal reason the server sent in protocol.
func rfbBrowserHandshake(t *testing.T, nc net.Conn) (refusal string, refused bool) {
	t.Helper()
	banner := make([]byte, 12)
	if _, err := io.ReadFull(nc, banner); err != nil || string(banner) != "RFB 003.008\n" {
		t.Fatalf("server banner = %q, %v; want RFB 003.008", banner, err)
	}
	if _, err := nc.Write([]byte("RFB 003.008\n")); err != nil {
		t.Fatalf("send version: %v", err)
	}
	var n [1]byte
	if _, err := io.ReadFull(nc, n[:]); err != nil {
		t.Fatalf("read security types: %v", err)
	}
	if n[0] == 0 {
		var l [4]byte
		if _, err := io.ReadFull(nc, l[:]); err != nil {
			t.Fatalf("read refusal length: %v", err)
		}
		reason := make([]byte, binary.BigEndian.Uint32(l[:]))
		if _, err := io.ReadFull(nc, reason); err != nil {
			t.Fatalf("read refusal: %v", err)
		}
		return string(reason), true
	}
	types := make([]byte, n[0])
	if _, err := io.ReadFull(nc, types); err != nil {
		t.Fatalf("read security types: %v", err)
	}
	// The browser is only ever offered "None": the display's password stays on
	// the server.
	if !bytes.Equal(types, []byte{1}) {
		t.Fatalf("security types offered to the browser = %v, want [1] (None)", types)
	}
	if _, err := nc.Write([]byte{1}); err != nil {
		t.Fatalf("select security: %v", err)
	}
	var res [4]byte
	if _, err := io.ReadFull(nc, res[:]); err != nil || res != [4]byte{} {
		t.Fatalf("security result = %v, %v; want OK", res, err)
	}
	return "", false
}

// rfbInit sends ClientInit and checks the ServerInit of the fake display came
// through unchanged.
func rfbInit(t *testing.T, nc net.Conn) {
	t.Helper()
	if _, err := nc.Write([]byte{1}); err != nil {
		t.Fatalf("ClientInit: %v", err)
	}
	want := fakeServerInit()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(nc, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ServerInit = %x, %v; want the fake display's %x", got, err, want)
	}
}

// echo sends msg to the display and expects it back.
func rfbEcho(t *testing.T, nc net.Conn, msg string) {
	t.Helper()
	if _, err := nc.Write([]byte(msg)); err != nil {
		t.Fatalf("write %q: %v", msg, err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(nc, got); err != nil || string(got) != msg {
		t.Fatalf("echo = %q, %v; want %q", got, err, msg)
	}
}

func waitClosed(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s was not closed", what)
	}
}

func waitNoSessions(t *testing.T) {
	t.Helper()
	waitFor(t, "console sessions to be released", func() bool { return rfbSessions.Load() == 0 })
}

func auditRows(t *testing.T, e *testEnv, action string) []*store.AuditEntry {
	t.Helper()
	rows, _, err := e.st.ListAudit(context.Background(), store.AuditFilter{Action: action})
	if err != nil {
		t.Fatalf("ListAudit(%s): %v", action, err)
	}
	return rows
}

// ---------------------------------------------------------------------------
// tests
// ---------------------------------------------------------------------------

// TestConsoleRFB_VNCEndpoint is the KVM path: the provider returns a VNC
// host:port + ticket, the bridge dials it, authenticates SERVER-SIDE and relays
// bytes both ways; closing the browser side closes the display connection.
func TestConsoleRFB_VNCEndpoint(t *testing.T) {
	const ticket = "T1cket#9"
	e := newRFBTestEnv(t)
	cookies, _ := adminLogin(t, e.testEnv)
	display := newFakeRFB(t, ticket)
	hv := newKVMConsoleHV("kvm-live", display, ticket)
	e.srv.vreg.Register(hv)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// An id with ':' '/' and a space, percent-encoded by the client.
	const vmID = "OpaqueRef:vm/one two"
	conn, nc := e.mustDial(t, ctx, rfbPath("kvm-live", vmID), cookies)

	if reason, refused := rfbBrowserHandshake(t, nc); refused {
		t.Fatalf("console refused: %s", reason)
	}
	up := display.next(t)
	rfbInit(t, nc)
	select {
	case <-up.clientInit:
	default:
		t.Fatal("the display never received ClientInit")
	}
	if !up.authOK {
		t.Fatal("the bridge did not authenticate to the display with the console ticket")
	}
	// browser -> VM -> browser
	rfbEcho(t, nc, "key-and-pointer-events")
	rfbEcho(t, nc, strings.Repeat("x", 70000)) // larger than one relay buffer
	// VM -> browser, unprompted (a framebuffer update)
	if _, err := up.c.Write([]byte("framebuffer-update")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("framebuffer-update"))
	if _, err := io.ReadFull(nc, got); err != nil || string(got) != "framebuffer-update" {
		t.Fatalf("display -> browser = %q, %v", got, err)
	}

	hv.mu.Lock()
	gotVMs := append([]string{}, hv.gotVMs...)
	hv.mu.Unlock()
	if len(gotVMs) != 1 || gotVMs[0] != vmID {
		t.Errorf("provider was asked for VM %q, want the decoded id %q", gotVMs, vmID)
	}
	if rows := auditRows(t, e.testEnv, "vm.console.open"); len(rows) != 1 || rows[0].Result != "success" ||
		rows[0].TargetID != vmID || rows[0].ScopeID != "kvm-live" || rows[0].ActorName != "admin" {
		t.Errorf("open audit rows = %+v", rows)
	}
	if rfbSessions.Load() != 1 {
		t.Errorf("active sessions = %d, want 1", rfbSessions.Load())
	}

	// Teardown: the browser leaves -> the display connection is closed, the
	// session's goroutines are gone, the close is audited.
	_ = conn.Close(websocket.StatusNormalClosure, "")
	waitClosed(t, "the display connection", up.closed)
	waitNoSessions(t)
	rows := auditRows(t, e.testEnv, "vm.console.close")
	if len(rows) != 1 || !strings.Contains(rows[0].Detail, "browser disconnected") {
		t.Errorf("close audit rows = %+v", rows)
	}
	for _, r := range append(rows, auditRows(t, e.testEnv, "vm.console.open")...) {
		if strings.Contains(r.Detail, ticket) {
			t.Errorf("the console ticket leaked into the audit log: %s", r.Detail)
		}
	}
}

// TestConsoleRFB_DisplayCloses: when the VM display ends the session (VM powered
// off), the browser socket is closed and everything is released.
func TestConsoleRFB_DisplayCloses(t *testing.T) {
	e := newRFBTestEnv(t)
	cookies, _ := adminLogin(t, e.testEnv)
	display := newFakeRFB(t, "")
	e.srv.vreg.Register(newKVMConsoleHV("kvm-live", display, ""))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, nc := e.mustDial(t, ctx, rfbPath("kvm-live", "vm-1"), cookies)
	if reason, refused := rfbBrowserHandshake(t, nc); refused {
		t.Fatalf("console refused: %s", reason)
	}
	up := display.next(t)
	rfbInit(t, nc)
	rfbEcho(t, nc, "ping")

	_ = up.c.Close()
	_, err := nc.Read(make([]byte, 16))
	if err == nil {
		t.Fatal("the browser socket stayed open after the display closed")
	}
	// (the WebSocket adapter of this test reports a "going away" close as io.EOF)
	if err != io.EOF {
		t.Errorf("browser read ended with %v, want the going-away close of the bridge", err)
	}
	waitNoSessions(t)
	if rows := auditRows(t, e.testEnv, "vm.console.close"); len(rows) != 1 || !strings.Contains(rows[0].Detail, "the VM display closed the console") {
		t.Errorf("close audit rows = %+v", rows)
	}
}

// TestConsoleRFB_StreamProvider is the Xen path: the provider hands over a raw
// RFB stream (no dialable port, no CapConsole).
func TestConsoleRFB_StreamProvider(t *testing.T) {
	e := newRFBTestEnv(t)
	cookies, _ := adminLogin(t, e.testEnv)
	display := newFakeRFB(t, "")
	hv := newStreamHV("xen-live", display)
	e.srv.vreg.Register(hv)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const vmID = "OpaqueRef:8f2c1a54-0000-4000-8000-00000000abcd"
	conn, nc := e.mustDial(t, ctx, rfbPath("xen-live", vmID), cookies)
	if reason, refused := rfbBrowserHandshake(t, nc); refused {
		t.Fatalf("console refused: %s", reason)
	}
	up := display.next(t)
	rfbInit(t, nc)
	rfbEcho(t, nc, "hello xen")
	hv.mu.Lock()
	if len(hv.gotVMs) != 1 || hv.gotVMs[0] != vmID {
		t.Errorf("ConsoleStream was asked for %q, want %q", hv.gotVMs, vmID)
	}
	hv.mu.Unlock()
	_ = conn.Close(websocket.StatusNormalClosure, "")
	waitClosed(t, "the console stream", up.closed)
	waitNoSessions(t)

	// A VM that is not running: the socket opens and the reason arrives in the
	// RFB handshake (a browser cannot read the body of a refused upgrade).
	hv.open = func(context.Context, string) (io.ReadWriteCloser, error) {
		return nil, fmt.Errorf("%w: the VM is halted: it has no console until it is started", vprovider.ErrConflict)
	}
	_, nc = e.mustDial(t, ctx, rfbPath("xen-live", vmID), cookies)
	reason, refused := rfbBrowserHandshake(t, nc)
	_ = nc.Close()
	if !refused || !strings.Contains(reason, "the VM is halted") {
		t.Fatalf("halted VM: refused=%v reason=%q", refused, reason)
	}
	waitNoSessions(t)
	if rows := auditRows(t, e.testEnv, "vm.console.open"); len(rows) != 2 || rows[0].Result != "error" {
		t.Errorf("open audit rows = %+v; want the failed attempt recorded as error", rows)
	}
}

// TestConsoleRFB_Failures: every way the display can be unavailable is told to
// the user in protocol, without leaking the console ticket.
func TestConsoleRFB_Failures(t *testing.T) {
	const ticket = "S3cretTk"
	e := newRFBTestEnv(t)
	cookies, _ := adminLogin(t, e.testEnv)
	display := newFakeRFB(t, "the-real-password")
	hv := newKVMConsoleHV("kvm-live", display, ticket)
	e.srv.vreg.Register(hv)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	refusal := func(t *testing.T) string {
		t.Helper()
		_, nc := e.mustDial(t, ctx, rfbPath("kvm-live", "vm-1"), cookies)
		reason, refused := rfbBrowserHandshake(t, nc)
		_ = nc.Close() // like an RFB client that was refused
		if !refused {
			t.Fatal("the console opened; a refusal was expected")
		}
		if strings.Contains(reason, ticket) {
			t.Errorf("the console ticket leaked to the browser: %q", reason)
		}
		waitNoSessions(t)
		return reason
	}

	t.Run("wrong ticket", func(t *testing.T) {
		if r := refusal(t); !strings.Contains(r, "rejected the console credentials") {
			t.Errorf("reason = %q", r)
		}
		waitClosed(t, "the display connection", display.next(t).closed)
	})
	t.Run("display only offers VeNCrypt", func(t *testing.T) {
		display.secTypes = []byte{19}
		defer func() { display.secTypes = nil }()
		if r := refusal(t); !strings.Contains(r, "VeNCrypt") {
			t.Errorf("reason = %q", r)
		}
		waitClosed(t, "the display connection", display.next(t).closed)
	})
	t.Run("nothing listening", func(t *testing.T) {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		port := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		hv.mu.Lock()
		hv.ep.Port = port
		hv.mu.Unlock()
		if r := refusal(t); !strings.Contains(r, "not reachable from the UniHV server") {
			t.Errorf("reason = %q", r)
		}
	})
	t.Run("VM not running (no port)", func(t *testing.T) {
		hv.mu.Lock()
		hv.ep.Port = -1
		hv.mu.Unlock()
		if r := refusal(t); !strings.Contains(r, "the VM must be running") {
			t.Errorf("reason = %q", r)
		}
	})
	t.Run("SPICE display", func(t *testing.T) {
		hv.mu.Lock()
		hv.ep.Kind, hv.ep.Port = vprovider.ConsoleSPICE, display.port()
		hv.mu.Unlock()
		if r := refusal(t); !strings.Contains(r, "SPICE") {
			t.Errorf("reason = %q", r)
		}
	})
	t.Run("unknown VM", func(t *testing.T) {
		hv.mu.Lock()
		hv.epErr = vprovider.ErrNotFound
		hv.mu.Unlock()
		if r := refusal(t); r == "" {
			t.Error("empty reason")
		}
	})
	t.Run("not an RFB endpoint", func(t *testing.T) {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		defer l.Close()
		go func() {
			if c, err := l.Accept(); err == nil {
				_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
				_ = c.Close()
			}
		}()
		hv.mu.Lock()
		hv.epErr = nil
		hv.ep.Kind, hv.ep.Port = vprovider.ConsoleVNC, l.Addr().(*net.TCPAddr).Port
		hv.mu.Unlock()
		if r := refusal(t); !strings.Contains(r, "not an RFB endpoint") {
			t.Errorf("reason = %q", r)
		}
	})
}

// TestConsoleRFB_AuthEnforced: the socket is refused BEFORE any upgrade (and
// before the hypervisor is asked anything) without a session, without the
// vm.console permission, or from a foreign origin.
func TestConsoleRFB_AuthEnforced(t *testing.T) {
	e := newRFBTestEnv(t)
	display := newFakeRFB(t, "")
	hv := newKVMConsoleHV("kvm-live", display, "")
	e.srv.vreg.Register(hv)
	// A user who can read VMs but may not open consoles, one who may, and admin.
	noConsole, _, limitedID := loginLimited(t, e.testEnv, []string{"vm.read"})
	admin, _ := adminLogin(t, e.testEnv)
	path := rfbPath("kvm-live", "vm-1")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name    string
		path    string
		cookies []*http.Cookie
		origin  string
		want    int
	}{
		{"no session", path, nil, e.origin, http.StatusUnauthorized},
		{"no vm.console permission", path, noConsole, e.origin, http.StatusForbidden},
		{"foreign origin", path, admin, "https://evil.example", http.StatusForbidden},
		{"no origin", path, admin, "", http.StatusForbidden},
		{"unknown provider", rfbPath("nope", "vm-1"), admin, e.origin, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, resp, err := e.dial(ctx, tc.path, tc.cookies, tc.origin)
			if conn != nil {
				conn.CloseNow()
			}
			if err == nil || resp == nil || resp.StatusCode != tc.want {
				t.Fatalf("status = %v err = %v, want %d", resp, err, tc.want)
			}
		})
	}
	hv.mu.Lock()
	asked := len(hv.gotVMs)
	hv.mu.Unlock()
	if asked != 0 {
		t.Errorf("the hypervisor was asked for a console %d time(s) by refused requests", asked)
	}
	select {
	case <-display.conns:
		t.Error("a refused request reached the VM display")
	default:
	}
	// The permission denial is audited like on the HTTP console route.
	rows, _, err := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "vm.console", ActorID: limitedID})
	if err != nil || len(rows) != 1 || rows[0].Result != "denied" ||
		rows[0].ActorName != "limited" || rows[0].TargetID != "vm-1" || rows[0].HTTPStatus != http.StatusForbidden {
		t.Errorf("denied audit rows = %+v", rows)
	}

	// A plain HTTP GET (no upgrade) by an authorized user is not a console.
	rec := e.do(t, http.MethodGet, path, nil, admin, "")
	if rec.Code < 400 {
		t.Errorf("plain GET = %d, want a client error", rec.Code)
	}
	waitNoSessions(t)

	// With the permission the same user gets a console.
	withConsole := newRFBTestEnv(t)
	display2 := newFakeRFB(t, "")
	withConsole.srv.vreg.Register(newKVMConsoleHV("kvm-live", display2, ""))
	ok, _, _ := loginLimited(t, withConsole.testEnv, []string{"vm.read", "vm.console"})
	_, nc := withConsole.mustDial(t, ctx, path, ok)
	if reason, refused := rfbBrowserHandshake(t, nc); refused {
		t.Fatalf("console refused to a user holding vm.console: %s", reason)
	}
	rfbInit(t, nc)
	rfbEcho(t, nc, "ok")
}

// TestConsoleRFB_Limits: an idle session and an over-long session are closed by
// the server, and nothing is left behind.
func TestConsoleRFB_Limits(t *testing.T) {
	oldIdle, oldMax := rfbIdleTimeout, rfbMaxSession
	defer func() { rfbIdleTimeout, rfbMaxSession = oldIdle, oldMax }()

	run := func(t *testing.T, wantReason string, keepBusy bool) {
		e := newRFBTestEnv(t)
		cookies, _ := adminLogin(t, e.testEnv)
		display := newFakeRFB(t, "")
		e.srv.vreg.Register(newKVMConsoleHV("kvm-live", display, ""))
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, nc := e.mustDial(t, ctx, rfbPath("kvm-live", "vm-1"), cookies)
		if reason, refused := rfbBrowserHandshake(t, nc); refused {
			t.Fatalf("console refused: %s", reason)
		}
		up := display.next(t)
		rfbInit(t, nc)
		if keepBusy {
			// Constant traffic: only the absolute limit can end this session.
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(20 * time.Millisecond):
						_, _ = nc.Write([]byte("busy"))
					}
				}
			}()
		}
		var err error
		for err == nil {
			_, err = nc.Read(make([]byte, 64))
		}
		var ce websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != websocket.StatusPolicyViolation || !strings.Contains(ce.Reason, wantReason) {
			t.Errorf("session ended with %v, want a policy close mentioning %q", err, wantReason)
		}
		waitClosed(t, "the display connection", up.closed)
		waitNoSessions(t)
	}

	t.Run("idle", func(t *testing.T) {
		rfbIdleTimeout, rfbMaxSession = 200*time.Millisecond, time.Hour
		run(t, "inactivity", false)
	})
	t.Run("absolute", func(t *testing.T) {
		rfbIdleTimeout, rfbMaxSession = time.Hour, 300*time.Millisecond
		run(t, "time limit", true)
	})
}

// TestConsoleRFB_TransportAndStatus: which console each kind of hypervisor gets,
// with and without guacd.
func TestConsoleRFB_TransportAndStatus(t *testing.T) {
	e := newRFBTestEnv(t)
	cookies, _ := adminLogin(t, e.testEnv)
	display := newFakeRFB(t, "")
	e.srv.vreg.Register(newKVMConsoleHV("kvm-live", display, ""))
	e.srv.vreg.Register(newStreamHV("xen-live", display))
	hyperv := newKVMConsoleHV("hv-live", display, "")
	hyperv.kind = vprovider.KindHyperV
	hyperv.ep = &vprovider.ConsoleEndpoint{Kind: vprovider.ConsoleRDP, Host: "127.0.0.1", Port: 2179}
	e.srv.vreg.Register(hyperv)
	noConsole := newKVMConsoleHV("ro-live", display, "")
	noConsole.caps = sim.FullCaps &^ vprovider.CapConsole
	e.srv.vreg.Register(noConsole)

	status := func(pid string) map[string]any {
		rec := e.do(t, http.MethodGet, "/api/v1/vm/console/status?providerId="+url.QueryEscape(pid), nil, cookies, "")
		if rec.Code != 200 {
			t.Fatalf("status(%s) = %d %s", pid, rec.Code, rec.Body.String())
		}
		return decodeBody(t, rec)
	}
	msg := func(m map[string]any) string { s, _ := m["message"].(string); return s }

	// --- no guacd on this instance ---
	e.srv.cfg.GuacdAddr = ""
	for _, pid := range []string{"kvm-live", "xen-live"} {
		if st := status(pid); st["transport"] != consoleTransportRFB || st["available"] != false {
			t.Errorf("%s without guacd: %+v; want the native rfb transport", pid, st)
		}
	}
	if st := status("hv-live"); st["transport"] != consoleTransportNone ||
		!strings.Contains(msg(st), "Hyper-V console uses RDP") || !strings.Contains(msg(st), "guacd") {
		t.Errorf("hyper-v without guacd: %+v", st)
	}
	if st := status("ro-live"); st["transport"] != consoleTransportNone || msg(st) == "" {
		t.Errorf("provider without console: %+v", st)
	}
	if st := status("nope"); st["transport"] != consoleTransportNone || !strings.Contains(msg(st), "Unknown") {
		t.Errorf("unknown provider: %+v", st)
	}
	// Without providerId the answer is the historical guacd-only one.
	rec := e.do(t, http.MethodGet, "/api/v1/vm/console/status", nil, cookies, "")
	if st := decodeBody(t, rec); st["transport"] != nil || st["available"] != false {
		t.Errorf("status without providerId: %+v", st)
	}
	// The native endpoint refuses Hyper-V / console-less providers over HTTP.
	for pid, wantMsg := range map[string]string{"hv-live": "guacd", "ro-live": "does not offer a graphical console"} {
		rec := e.do(t, http.MethodGet, rfbPath(pid, "vm-1"), nil, cookies, "")
		if _, m := errBody(t, decodeBody(t, rec)); rec.Code != http.StatusMethodNotAllowed || !strings.Contains(m, wantMsg) {
			t.Errorf("rfb on %s = %d %q, want 405 mentioning %q", pid, rec.Code, m, wantMsg)
		}
	}

	// --- guacd reachable: Hyper-V goes through it, VNC hypervisors stay native ---
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	e.srv.cfg.GuacdAddr = l.Addr().String()
	e.srv.guacd = guacdProbe{}
	if st := status("hv-live"); st["transport"] != consoleTransportGuacamole || st["available"] != true {
		t.Errorf("hyper-v with guacd: %+v", st)
	}
	if st := status("kvm-live"); st["transport"] != consoleTransportRFB {
		t.Errorf("kvm with guacd: %+v", st)
	}
	rec = e.do(t, http.MethodGet, rfbPath("hv-live", "vm-1"), nil, cookies, "")
	if rec.Code != http.StatusConflict {
		t.Errorf("rfb on hyper-v with guacd = %d, want 409", rec.Code)
	}
}

// --- protocol unit tests ---

// rfbPipe runs fn (a scripted peer) on one end of a pipe and returns the other.
func rfbPipe(t *testing.T, fn func(c net.Conn)) net.Conn {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	_ = a.SetDeadline(time.Now().Add(5 * time.Second))
	_ = b.SetDeadline(time.Now().Add(5 * time.Second))
	go func() { fn(b); _ = b.Close() }()
	return a
}

func TestRFBClientHandshakeVersions(t *testing.T) {
	read := func(c net.Conn, n int) []byte {
		b := make([]byte, n)
		_, _ = io.ReadFull(c, b)
		return b
	}
	t.Run("3.3 none", func(t *testing.T) {
		c := rfbPipe(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "RFB 003.003\n")
			if string(read(c, 12)) != "RFB 003.003\n" {
				return
			}
			_, _ = c.Write([]byte{0, 0, 0, 1})
			_, _ = c.Write([]byte("X")) // first byte after the handshake
		})
		if err := rfbClientHandshake(c, ""); err != nil {
			t.Fatal(err)
		}
		if b := read(c, 1); string(b) != "X" {
			t.Errorf("the handshake consumed bytes past its end: next byte %q", b)
		}
	})
	t.Run("3.7 none has no security result", func(t *testing.T) {
		c := rfbPipe(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "RFB 003.007\n")
			if string(read(c, 12)) != "RFB 003.007\n" {
				return
			}
			_, _ = c.Write([]byte{2, 2, 1})
			if read(c, 1)[0] != 1 { // None preferred when offered
				return
			}
			_, _ = c.Write([]byte("X"))
		})
		if err := rfbClientHandshake(c, "pw"); err != nil {
			t.Fatal(err)
		}
		if b := read(c, 1); string(b) != "X" {
			t.Errorf("next byte %q", b)
		}
	})
	t.Run("3.8 refusal with reason", func(t *testing.T) {
		c := rfbPipe(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "RFB 003.008\n")
			read(c, 12)
			reason := "Too many connections"
			_, _ = c.Write(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(reason))), reason...))
		})
		if err := rfbClientHandshake(c, ""); err == nil || !strings.Contains(err.Error(), "Too many connections") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("3.3 vnc auth", func(t *testing.T) {
		okCh := make(chan bool, 1)
		c := rfbPipe(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "RFB 003.003\n")
			read(c, 12)
			_, _ = c.Write([]byte{0, 0, 0, 2})
			challenge := []byte("0123456789abcdef")
			_, _ = c.Write(challenge)
			resp := read(c, 16)
			block, _ := des.NewCipher(vncKey("longer-than-8-chars"))
			want := make([]byte, 16)
			block.Encrypt(want[:8], challenge[:8])
			block.Encrypt(want[8:], challenge[8:])
			okCh <- bytes.Equal(resp, want)
			_, _ = c.Write([]byte{0, 0, 0, 0})
		})
		if err := rfbClientHandshake(c, "longer-than-8-chars"); err != nil {
			t.Fatal(err)
		}
		if !<-okCh {
			t.Error("wrong VNC authentication response")
		}
	})
}

func TestRFBServerHandshakeOldClients(t *testing.T) {
	// A 3.3 client is told the security type (None) and nothing else.
	c := rfbPipe(t, func(c net.Conn) { _ = rfbServerHandshake(c, "") })
	b := make([]byte, 12)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != rfbProxyVersion {
		t.Fatalf("banner %q %v", b, err)
	}
	_, _ = io.WriteString(c, "RFB 003.003\n")
	sec := make([]byte, 4)
	if _, err := io.ReadFull(c, sec); err != nil || !bytes.Equal(sec, []byte{0, 0, 0, 1}) {
		t.Fatalf("3.3 security type = %v, %v", sec, err)
	}
	// Garbage instead of a version is rejected.
	c = rfbPipe(t, func(c net.Conn) {
		if err := rfbServerHandshake(c, ""); err == nil {
			panic("garbage accepted")
		}
	})
	_, _ = io.ReadFull(c, b)
	_, _ = io.WriteString(c, "GET / HTTP/1\n")
}
