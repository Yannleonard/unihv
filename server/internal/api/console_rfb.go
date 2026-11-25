package api

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// NATIVE (guacd-free) VM console.
//
//	browser (noVNC) <--binary WebSocket--> [VMConsoleRFB] <--raw RFB--> VM display
//
// The VM display is reached in one of two ways, both ending in a plain RFB byte
// stream:
//   - vprovider.ConsoleStreamProvider (+ CapConsoleStream): the provider opens
//     the stream itself (Xen: XAPI tunnels the console over an HTTP CONNECT);
//   - vprovider.ConsoleProvider (+ CapConsole) returning a VNC endpoint: the
//     host:port is dialled from here (KVM/libvirt).
//
// The RFB opening handshake is terminated on both sides (console_rfbproto.go):
// UniHV authenticates to the display with the console ticket and offers the
// browser "no authentication", so the ticket never leaves the server. From
// ClientInit on, bytes are relayed verbatim, one WebSocket binary message per
// chunk. RDP consoles (Hyper-V) cannot be served this way and stay on the guacd
// path (VMConsoleWS).

// Console transports reported by GET /vm/console/status?providerId=.
const (
	consoleTransportRFB       = "rfb"       // native: VMConsoleRFB + an RFB client (noVNC)
	consoleTransportGuacamole = "guacamole" // guacd: VMConsoleWS + guacamole-common-js
	consoleTransportNone      = "none"      // no console can be opened; see message
)

// Limits of a native console session. Variables (not constants) so tests can
// shorten them; the two session limits are configurable by environment.
var (
	// rfbDialTimeout bounds the TCP connect to a VNC endpoint.
	rfbDialTimeout = 5 * time.Second
	// rfbHandshakeTimeout bounds everything up to the end of both RFB handshakes
	// (provider call, connect, authentication, browser handshake).
	rfbHandshakeTimeout = 20 * time.Second
	// rfbIdleTimeout closes a session that carried no byte in either direction
	// for that long (UNIHV_CONSOLE_IDLE_TIMEOUT, seconds; 0 disables).
	rfbIdleTimeout = envSeconds("UNIHV_CONSOLE_IDLE_TIMEOUT", 30*time.Minute)
	// rfbMaxSession is the absolute lifetime of a session, whatever its activity
	// (UNIHV_CONSOLE_MAX_SESSION, seconds; 0 disables).
	rfbMaxSession = envSeconds("UNIHV_CONSOLE_MAX_SESSION", 8*time.Hour)
)

// rfbMaxClientMessage bounds one WebSocket message from the browser (the largest
// legitimate one is a clipboard paste).
const rfbMaxClientMessage = 4 << 20

// rfbSessions counts the native console sessions currently being served; it
// drops back when a session has released both connections and its goroutines.
var rfbSessions atomic.Int64

func envSeconds(name string, def time.Duration) time.Duration {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
		}
	}
	return def
}

// consoleTransport says how the console of provider p's VMs can be opened on
// this instance, and - for consoleTransportNone - why it cannot.
func (s *Server) consoleTransport(p vprovider.HypervisorProvider) (transport, message string) {
	caps := p.Capabilities()
	if _, ok := p.(vprovider.ConsoleStreamProvider); ok && caps.Has(vprovider.CapConsoleStream) {
		return consoleTransportRFB, ""
	}
	if _, ok := p.(vprovider.ConsoleProvider); ok && caps.Has(vprovider.CapConsole) {
		if p.Kind() != vprovider.KindHyperV {
			return consoleTransportRFB, ""
		}
		// Hyper-V exposes its console over RDP (vmconnect), which no in-browser RFB
		// client can speak: it needs the guacd proxy.
		if gerr := s.guacdAvailable(); gerr != nil {
			return consoleTransportNone, "The Hyper-V console uses RDP and needs the guacd console proxy. " + gerr.Message
		}
		return consoleTransportGuacamole, ""
	}
	return consoleTransportNone, "This hypervisor connection does not offer a graphical console."
}

// openRFBUpstream opens the raw RFB stream of a VM's display and returns it with
// the credential to present to it ("" when the display needs none).
func (s *Server) openRFBUpstream(ctx context.Context, p vprovider.HypervisorProvider, vmID string) (io.ReadWriteCloser, string, error) {
	caps := p.Capabilities()
	if sp, ok := p.(vprovider.ConsoleStreamProvider); ok && caps.Has(vprovider.CapConsoleStream) {
		st, err := sp.ConsoleStream(ctx, vmID)
		if err != nil {
			return nil, "", err
		}
		if st == nil {
			return nil, "", errors.New("the hypervisor returned no console stream")
		}
		return st, "", nil
	}
	cp, ok := p.(vprovider.ConsoleProvider)
	if !ok || !caps.Has(vprovider.CapConsole) {
		return nil, "", vprovider.ErrUnsupported
	}
	ep, err := cp.Console(ctx, vmID)
	if err != nil {
		return nil, "", err
	}
	switch ep.Kind {
	case vprovider.ConsoleVNC:
	case vprovider.ConsoleRDP:
		return nil, "", authz.Errorf(authz.ErrConflict, "This VM's console uses RDP, which needs the guacd console proxy (UNIHV_GUACD_ADDR); the built-in console only speaks VNC.")
	case vprovider.ConsoleSPICE:
		return nil, "", authz.Errorf(authz.ErrConflict, "This VM's display is SPICE; the built-in console needs a VNC display (change the VM's graphics device to VNC).")
	default:
		return nil, "", authz.Errorf(authz.ErrConflict, errUnknownConsole(string(ep.Kind)).Error())
	}
	if ep.Port <= 0 || ep.Port > 65535 {
		return nil, ep.Password, authz.Errorf(authz.ErrConflict, "The VM's VNC display is not listening: the VM must be running.")
	}
	host := ep.Host
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	addr := net.JoinHostPort(host, strconv.Itoa(ep.Port))
	conn, err := (&net.Dialer{Timeout: rfbDialTimeout, KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		hint := ""
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			// A display bound to the hypervisor's loopback is only reachable when
			// UniHV runs on that same machine.
			hint = " The display listens on a loopback address: if the hypervisor is another machine, set the VM's VNC listen address to 0.0.0.0."
		}
		return nil, ep.Password, &authz.APIError{Code: codeHypervisorUnreachable, Status: http.StatusServiceUnavailable,
			Message: "The VM's VNC display at " + addr + " is not reachable from the UniHV server: " + sanitizeHVMessage(err.Error(), ep.Password) + "." + hint}
	}
	return conn, ep.Password, nil
}

// consoleFailureText turns an error of the console path into the one-line text
// shown to the user (provider sentinels mapped like every other VM endpoint,
// secrets removed).
func consoleFailureText(err error, secrets ...string) string {
	var ae *authz.APIError
	if mapped := vmProviderError(err); errors.As(mapped, &ae) && ae.Message != "" {
		return sanitizeHVMessage(ae.Message, secrets...)
	}
	return sanitizeHVMessage(err.Error(), secrets...)
}

// wsStream adapts the browser WebSocket to a byte stream for the RFB handshake:
// binary messages are concatenated on Read, each Write is one binary message.
type wsStream struct {
	ctx  context.Context
	conn *websocket.Conn
	buf  []byte
}

func (w *wsStream) Read(p []byte) (int, error) {
	for len(w.buf) == 0 {
		typ, data, err := w.conn.Read(w.ctx)
		if err != nil {
			return 0, err
		}
		if typ != websocket.MessageBinary {
			return 0, errors.New("rfb: text WebSocket message on a binary console socket")
		}
		w.buf = data
	}
	n := copy(p, w.buf)
	w.buf = w.buf[n:]
	return n, nil
}

func (w *wsStream) Write(p []byte) (int, error) {
	if err := w.conn.Write(w.ctx, websocket.MessageBinary, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// onceCloser makes Close idempotent and safe to call from several goroutines.
type onceCloser struct {
	io.ReadWriteCloser
	once sync.Once
	err  error
}

func (o *onceCloser) Close() error {
	o.once.Do(func() { o.err = o.ReadWriteCloser.Close() })
	return o.err
}

// VMConsoleRFB is the native console WebSocket:
//
//	GET /api/v1/vm/providers/{providerID}/vms/{vmID}/console/rfb   (Upgrade: websocket)
//
// Authentication (session cookie or bearer token) and the vm.console permission
// are enforced by the route's middleware chain, the Origin is re-checked here
// like every WebSocket of the API. Refusals BEFORE the upgrade are ordinary HTTP
// errors (401 / 403 / 404 / 405 / 409). Once the socket is open, a failure to
// reach the VM display is reported inside the RFB handshake as a refusal with a
// reason string, which an RFB client shows to the user (a browser cannot read
// the HTTP body of a refused WebSocket upgrade).
//
// Framing: binary messages only, carrying the RFB byte stream with no extra
// envelope (message boundaries are meaningless). Subprotocol "binary" is
// selected when the client offers it.
func (s *Server) VMConsoleRFB(w http.ResponseWriter, r *http.Request) {
	user := authz.UserFrom(r)
	if user == nil {
		authz.WriteError(w, r, authz.ErrUnauthenticated)
		return
	}
	if !s.authz.CheckOrigin(r) {
		authz.WriteError(w, r, authz.Errorf(authz.ErrCSRFFailed, "Origin not allowed for WebSocket."))
		return
	}
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	vmID := pathParam(r, "vmID")
	switch transport, msg := s.consoleTransport(p); transport {
	case consoleTransportRFB:
	case consoleTransportGuacamole:
		authz.WriteError(w, r, authz.Errorf(authz.ErrConflict, "This hypervisor's console uses RDP: open it through the guacd console endpoint (console/ws)."))
		return
	default:
		authz.WriteError(w, r, authz.Errorf(authz.ErrMethodNotAllowed, msg))
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: originPatterns(s.cfg.AllowedOrigins),
		Subprotocols:   []string{"binary"},
	})
	if err != nil {
		return // Accept already answered (not a WebSocket upgrade, ...)
	}
	conn.SetReadLimit(rfbMaxClientMessage)

	rfbSessions.Add(1)
	defer rfbSessions.Add(-1)

	sess := &rfbSession{srv: s, r: r, user: user, providerID: p.ID(), vmID: vmID, started: time.Now()}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// A handshake that does not complete in time cancels the whole session.
	hsTimer := time.AfterFunc(rfbHandshakeTimeout, cancel)
	defer hsTimer.Stop()
	down := &wsStream{ctx: ctx, conn: conn}

	// --- reach the VM display and authenticate to it ---
	var up io.ReadWriteCloser
	failure := ""
	rawUp, secret, oerr := s.openRFBUpstream(ctx, p, vmID)
	if oerr != nil {
		failure = consoleFailureText(oerr, secret)
	} else {
		up = &onceCloser{ReadWriteCloser: rawUp}
		defer up.Close()
		// Cancelling the session (limit, either side gone, handshake timeout)
		// closes the display connection, which unblocks any Read/Write on it.
		stop := context.AfterFunc(ctx, func() { _ = up.Close() })
		defer stop()
		if herr := rfbClientHandshake(up, secret); herr != nil {
			failure = "The VM display refused the console connection: " + sanitizeHVMessage(herr.Error(), secret)
		}
	}

	// --- handshake with the browser (or tell it why there is no console) ---
	if derr := rfbServerHandshake(down, failure); derr != nil {
		if failure == "" {
			failure = "console handshake with the browser failed: " + derr.Error()
		}
		log.Printf("console: rfb session not opened for vm=%s provider=%s user=%s: %s", vmID, p.ID(), user.Username, failure)
		sess.audit("vm.console.open", "error", map[string]any{"transport": consoleTransportRFB, "error": failure})
		closeWS(conn, websocket.StatusInternalError, failure)
		return
	}
	hsTimer.Stop()
	if ctx.Err() != nil {
		conn.CloseNow()
		return
	}
	sess.audit("vm.console.open", "success", map[string]any{"transport": consoleTransportRFB})

	// --- relay ---
	end := sess.relay(ctx, cancel, conn, down, up)
	sess.audit("vm.console.close", "success", map[string]any{
		"transport": consoleTransportRFB, "reason": end, "durationSeconds": int(time.Since(sess.started).Seconds()),
		"bytesToVM": sess.toVM.Load(), "bytesFromVM": sess.fromVM.Load(),
	})
}

// rfbSession is the state of one native console session.
type rfbSession struct {
	srv        *Server
	r          *http.Request
	user       *authz.User
	providerID string
	vmID       string
	started    time.Time

	toVM, fromVM atomic.Int64 // relayed bytes
	last         atomic.Int64 // UnixNano of the last relayed byte

	endOnce sync.Once
	end     string
}

// finish records why the session ends (first cause wins).
func (ss *rfbSession) finish(reason string) {
	ss.endOnce.Do(func() { ss.end = reason })
}

// relay pumps bytes both ways until either side ends, the context is cancelled
// or a session limit is hit. It returns only after both pump goroutines and the
// watchdog have stopped and both connections are closed; the returned string is
// the cause.
func (ss *rfbSession) relay(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn, down *wsStream, up io.ReadWriteCloser) string {
	ss.last.Store(time.Now().UnixNano())
	var wg sync.WaitGroup

	// closeBrowser ends the WebSocket with a close frame carrying the cause. It is
	// what stops the browser->VM loop below (its Read then fails).
	closeBrowser := func(code websocket.StatusCode, reason string) {
		ss.finish(reason)
		closeWS(conn, code, reason)
		cancel()
	}

	// VM display -> browser.
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 32<<10)
		for {
			n, rerr := up.Read(buf)
			if n > 0 {
				ss.fromVM.Add(int64(n))
				ss.last.Store(time.Now().UnixNano())
				if werr := conn.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
					ss.finish("browser disconnected")
					cancel()
					return
				}
			}
			if rerr != nil {
				if ctx.Err() == nil {
					closeBrowser(websocket.StatusGoingAway, "the VM display closed the console")
				}
				return
			}
		}
	}()

	// Session limits.
	wg.Add(1)
	go func() {
		defer wg.Done()
		idle, max := rfbIdleTimeout, rfbMaxSession
		if idle <= 0 && max <= 0 {
			<-ctx.Done()
			return
		}
		step := 15 * time.Second
		for _, d := range []time.Duration{idle, max} {
			if d > 0 && d/4 < step {
				step = d / 4
			}
		}
		if step < 5*time.Millisecond {
			step = 5 * time.Millisecond
		}
		t := time.NewTicker(step)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				if max > 0 && now.Sub(ss.started) >= max {
					closeBrowser(websocket.StatusPolicyViolation, "console session time limit reached")
					return
				}
				if idle > 0 && now.Sub(time.Unix(0, ss.last.Load())) >= idle {
					closeBrowser(websocket.StatusPolicyViolation, "console closed after inactivity")
					return
				}
			}
		}
	}()

	// Browser -> VM display (this goroutine). Bytes the browser sent right behind
	// its handshake are forwarded first.
	werr := error(nil)
	if len(down.buf) > 0 {
		ss.toVM.Add(int64(len(down.buf)))
		_, werr = up.Write(down.buf)
		down.buf = nil
	}
	for werr == nil {
		typ, data, rerr := conn.Read(ctx)
		if rerr != nil {
			ss.finish("browser disconnected")
			break
		}
		if typ != websocket.MessageBinary {
			continue
		}
		ss.toVM.Add(int64(len(data)))
		ss.last.Store(time.Now().UnixNano())
		_, werr = up.Write(data)
	}
	if werr != nil && ctx.Err() == nil {
		closeBrowser(websocket.StatusGoingAway, "the VM display closed the console")
	}

	cancel()
	_ = up.Close()
	wg.Wait()
	closeWS(conn, websocket.StatusNormalClosure, "")
	ss.finish("closed")
	return ss.end
}

// audit appends one audit row for the session.
func (ss *rfbSession) audit(action, result string, detail map[string]any) {
	d, _ := jsonString(detail)
	// The request context dies with the session; the row must still be written.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ss.r.Context()), 5*time.Second)
	defer cancel()
	_ = ss.srv.store.InsertAudit(ctx, store.AuditInput{
		TS:         time.Now().Unix(),
		ActorID:    ss.user.ID,
		ActorName:  ss.user.Username,
		ActorIP:    ss.r.RemoteAddr,
		Action:     action,
		TargetType: "vm",
		TargetID:   ss.vmID,
		ScopeType:  "host",
		ScopeID:    ss.providerID,
		Result:     result,
		HTTPStatus: http.StatusSwitchingProtocols,
		Detail:     d,
		RequestID:  authz.RequestIDFromContext(ss.r.Context()),
	})
}

// rfbCloseWait bounds the WebSocket closing handshake: a peer that does not
// answer the close frame is dropped after that long.
const rfbCloseWait = 2 * time.Second

// closeWS closes the browser socket with a close frame carrying code + reason,
// without waiting on an unresponsive peer for more than rfbCloseWait.
func closeWS(conn *websocket.Conn, code websocket.StatusCode, reason string) {
	t := time.AfterFunc(rfbCloseWait, func() { _ = conn.CloseNow() })
	defer t.Stop()
	_ = conn.Close(code, closeReason(reason))
}

// closeReason fits a text into a WebSocket close frame (at most 123 bytes).
func closeReason(s string) string {
	const max = 120
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "")
}

// consoleAuditDenied records an audit row when the wrapped console WebSocket
// route answers 403 (missing vm.console, AAL...). authz.AuditWrap cannot wrap a
// WebSocket route - its response recorder does not support the connection
// hijack an upgrade needs - so the denial, which the HTTP console route audits,
// is recorded here; opened sessions are audited by the handler itself.
func (s *Server) consoleAuditDenied(action string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := &statusWatcher{ResponseWriter: w}
			next.ServeHTTP(sw, r)
			if sw.status != http.StatusForbidden {
				return
			}
			actorID, actorName := "", "anonymous"
			if u := authz.UserFrom(r); u != nil {
				actorID, actorName = u.ID, u.Username
			}
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			_ = s.store.InsertAudit(ctx, store.AuditInput{
				TS: time.Now().Unix(), ActorID: actorID, ActorName: actorName, ActorIP: r.RemoteAddr,
				Action: action, TargetType: "vm", TargetID: pathParam(r, "vmID"),
				ScopeType: "host", ScopeID: pathParam(r, "providerID"),
				Result: "denied", HTTPStatus: sw.status,
				RequestID: authz.RequestIDFromContext(r.Context()),
			})
		})
	}
}

// statusWatcher remembers the HTTP status written, and stays transparent to a
// WebSocket upgrade (Unwrap lets the hijack reach the real connection).
type statusWatcher struct {
	http.ResponseWriter
	status int
}

func (s *statusWatcher) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

// Hijack hands the connection over for the WebSocket upgrade.
func (s *statusWatcher) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(s.ResponseWriter).Hijack()
}

func (s *statusWatcher) Unwrap() http.ResponseWriter { return s.ResponseWriter }
