package api

import (
	"context"
	"errors"
	"io"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"net/http"

	"github.com/coder/websocket"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/guac"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// VMConsoleWS is the integrated interactive console: it bridges the browser
// (guacamole-common-js over this websocket) to guacd, which in turn speaks VNC
// (KVM/ESXi/Xen) or RDP (Hyper-V) to the VM. Flow:
//
//	browser <--ws--> [this handler] <--TCP--> guacd <--vnc/rdp--> VM
//
// The handler resolves the VM's ConsoleEndpoint from its provider, dials guacd
// with the right protocol+params, then relays the Guacamole instruction stream in
// both directions until either side closes. Gated by vm.console on the route.
func (s *Server) VMConsoleWS(w http.ResponseWriter, r *http.Request) {
	user := authz.UserFrom(r)
	if user == nil {
		authz.WriteError(w, r, authz.ErrUnauthenticated)
		return
	}
	if !s.authz.CheckOrigin(r) {
		authz.WriteError(w, r, authz.Errorf(authz.ErrCSRFFailed, "Origin not allowed for WebSocket."))
		return
	}
	// Fail fast (and before asking the hypervisor for a console ticket) when the
	// console proxy is absent: a clear 503, not a 10 s dial followed by a 500.
	if err := s.guacdAvailable(); err != nil {
		authz.WriteError(w, r, err)
		return
	}

	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	cp, impl := p.(vprovider.ConsoleProvider)
	if !impl || !p.Capabilities().Has(vprovider.CapConsole) {
		authz.WriteError(w, r, authz.ErrMethodNotAllowed)
		return
	}
	ep, err := cp.Console(r.Context(), pathParam(r, "vmID"))
	if err != nil {
		writeVMError(w, r, err)
		return
	}

	params, perr := guacParamsFor(ep)
	if perr != nil {
		authz.WriteError(w, r, authz.Errorf(authz.ErrValidation, perr.Error()))
		return
	}
	// Allow the browser to request an initial size via query (?w=&h=&dpi=).
	if v, e := strconv.Atoi(r.URL.Query().Get("w")); e == nil && v > 0 {
		params.Width = v
	}
	if v, e := strconv.Atoi(r.URL.Query().Get("h")); e == nil && v > 0 {
		params.Height = v
	}
	if v, e := strconv.Atoi(r.URL.Query().Get("dpi")); e == nil && v > 0 {
		params.DPI = v
	}

	// Dial guacd + handshake BEFORE upgrading, so a failure is a clean HTTP error.
	gconn, err := guac.DialTimeout(s.cfg.GuacdAddr, params, guacdConnectTimeout)
	if err != nil {
		if errors.Is(err, guac.ErrUnreachable) {
			if s.guacd.set(false) {
				log.Printf("console: guacd dial failed for vm=%s (%s %s:%d): %v", pathParam(r, "vmID"), params.Protocol, params.Hostname, params.Port, err)
			}
			authz.WriteError(w, r, errGuacdUnreachable(s.cfg.GuacdAddr))
			return
		}
		log.Printf("console: guacd dial failed for vm=%s (%s %s:%d): %v", pathParam(r, "vmID"), params.Protocol, params.Hostname, params.Port, err)
		// guacd answered but could not open the session (bad handshake, VM display
		// not reachable from guacd...): an upstream failure, with its own text.
		authz.WriteError(w, r, &authz.APIError{Code: "console_error", Status: http.StatusBadGateway,
			Message: "VM console proxy (guacd) could not open the session: " + sanitizeHVMessage(err.Error(), params.Password)})
		return
	}
	defer gconn.Close()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: originPatterns(s.cfg.AllowedOrigins),
		// guacamole-common-js uses the "guacamole" subprotocol over the tunnel.
		Subprotocols: []string{"guacamole"},
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// guacd -> browser: read guac instruction bytes, write as ws text messages.
	go func() {
		defer cancel()
		buf := make([]byte, 8192)
		for {
			n, rerr := gconn.Read(buf)
			if n > 0 {
				if werr := conn.Write(ctx, websocket.MessageText, buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	// browser -> guacd: read ws messages, write to guacd.
	for {
		typ, data, rerr := conn.Read(ctx)
		if rerr != nil {
			break
		}
		if typ != websocket.MessageText && typ != websocket.MessageBinary {
			continue
		}
		if _, werr := gconn.Write(data); werr != nil {
			break
		}
	}
	cancel()
	_ = io.Discard
}

// guacParamsFor maps a normalized ConsoleEndpoint to guac.Params (protocol + host/
// port/credentials). VNC/SPICE -> "vnc" (guacd's vnc client also drives SPICE-less
// VNC; SPICE proper would need a spice client — we surface VNC which libvirt also
// exposes); RDP -> "rdp".
func guacParamsFor(ep *vprovider.ConsoleEndpoint) (guac.Params, error) {
	host := ep.Host
	// A wildcard/zero listen address is not dialable; fall back to loopback only if
	// nothing better is provided (the provider should give a reachable host).
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	switch ep.Kind {
	case vprovider.ConsoleVNC, vprovider.ConsoleSPICE:
		return guac.Params{
			Protocol: "vnc", Hostname: host, Port: ep.Port, Password: ep.Password,
		}, nil
	case vprovider.ConsoleRDP:
		port := ep.Port
		if port == 0 {
			port = 3389
		}
		return guac.Params{
			Protocol: "rdp", Hostname: host, Port: port, Password: ep.Password,
			Extra: map[string]string{"ignore-cert": "true", "security": "any", "resize-method": "display-update"},
		}, nil
	default:
		return guac.Params{}, errUnknownConsole(string(ep.Kind))
	}
}

type consoleErr string

func (e consoleErr) Error() string { return string(e) }
func errUnknownConsole(k string) error {
	return consoleErr("unsupported console kind: " + strings.TrimSpace(k))
}

// --- console proxy (guacd) availability ---

const (
	// guacdConnectTimeout bounds the TCP connect to guacd (it is on the local
	// network or the same host; anything slower is "not there").
	guacdConnectTimeout = 3 * time.Second
	// guacdProbeTTL is how long a probe result is reused, so a missing guacd costs
	// one short dial per TTL instead of one per console click.
	guacdProbeTTL = 15 * time.Second
	// codeConsoleUnavailable is the machine code of the 503 below.
	codeConsoleUnavailable = "console_unavailable"
)

// guacdProbe caches the last reachability probe of guacd.
type guacdProbe struct {
	mu        sync.Mutex
	checkedAt time.Time
	reachable bool
}

func (g *guacdProbe) get() (reachable, fresh bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reachable, !g.checkedAt.IsZero() && time.Since(g.checkedAt) < guacdProbeTTL
}

// set records a probe result and reports whether it differs from the previous
// one (or is the first), so callers can log transitions only.
func (g *guacdProbe) set(reachable bool) (changed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	changed = g.checkedAt.IsZero() || g.reachable != reachable
	g.reachable, g.checkedAt = reachable, time.Now()
	return changed
}

func errGuacdNotConfigured() *authz.APIError {
	return &authz.APIError{Code: codeConsoleUnavailable, Status: http.StatusServiceUnavailable,
		Message: "VM console proxy (guacd) is not configured: set UNIHV_GUACD_ADDR to the host:port of a running guacd."}
}

func errGuacdUnreachable(addr string) *authz.APIError {
	return &authz.APIError{Code: codeConsoleUnavailable, Status: http.StatusServiceUnavailable,
		Message: "VM console proxy (guacd) is not reachable at " + addr + ": start guacd or fix UNIHV_GUACD_ADDR."}
}

// guacdAvailable returns nil when guacd is configured and accepting TCP
// connections, else the 503 console_unavailable to send. The result is cached
// for guacdProbeTTL.
func (s *Server) guacdAvailable() *authz.APIError {
	addr := s.cfg.GuacdAddr
	if addr == "" {
		return errGuacdNotConfigured()
	}
	reachable, fresh := s.guacd.get()
	if !fresh {
		perr := guac.Probe(addr, guacdConnectTimeout)
		reachable = perr == nil
		if changed := s.guacd.set(reachable); changed && !reachable {
			log.Printf("console: VM console proxy (guacd) is not reachable (%v); console requests answer 503 until it is", perr)
		} else if changed {
			log.Printf("console: VM console proxy (guacd) reachable at %s", addr)
		}
	}
	if !reachable {
		return errGuacdUnreachable(addr)
	}
	return nil
}

// VMConsoleStatus reports whether the integrated VM console can work at all on
// this instance (is guacd configured and reachable). A browser cannot read the
// HTTP body of a refused WebSocket upgrade, so the UI asks here BEFORE opening
// the console socket and shows `reason` instead of a generic socket failure.
// Always 200.
//
// `available` / `configured` / `reason` describe the guacd proxy only. With
// ?providerId=<id> the answer also says how the console of THAT hypervisor
// connection is opened on this instance:
//
//	transport: "rfb"        native console, no guacd needed (console/rfb + an RFB client)
//	           "guacamole"  through guacd (console/ws + guacamole-common-js)
//	           "none"       no console can be opened; `message` says why
func (s *Server) VMConsoleStatus(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"available": true, "configured": s.cfg.GuacdAddr != ""}
	if err := s.guacdAvailable(); err != nil {
		out["available"] = false
		out["reason"] = err.Message
	}
	if pid := r.URL.Query().Get("providerId"); pid != "" {
		transport, message := consoleTransportNone, "Unknown hypervisor provider: "+pid
		if p, found := s.vreg.Get(pid); found {
			transport, message = s.consoleTransport(p)
		}
		out["transport"] = transport
		if message != "" {
			out["message"] = message
		}
	}
	ok(w, out)
}
