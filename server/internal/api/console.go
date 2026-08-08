package api

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"strconv"
	"strings"
	"time"

	"net/http"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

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
	p, found := s.resolveVMProvider(w, r)
	if !found {
		return
	}
	if native, ok := p.(vprovider.NativeConsoleProvider); ok && p.Capabilities().Has(vprovider.CapNativeConsole) {
		s.serveNativeConsole(w, r, native)
		return
	}
	if s.cfg.GuacdAddr == "" {
		authz.WriteError(w, r, authz.Errorf(authz.ErrMethodNotAllowed, "Integrated console is not enabled (no guacd)."))
		return
	}
	cp, impl := p.(vprovider.ConsoleProvider)
	if !impl || !p.Capabilities().Has(vprovider.CapConsole) {
		authz.WriteError(w, r, authz.ErrMethodNotAllowed)
		return
	}
	ep, err := cp.Console(r.Context(), chi.URLParam(r, "vmID"))
	if err != nil {
		authz.WriteError(w, r, vmProviderError(err))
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
	gconn, err := guac.Dial(s.cfg.GuacdAddr, params)
	if err != nil {
		log.Printf("console: guacd dial failed for vm=%s (%s %s:%d): %v", chi.URLParam(r, "vmID"), params.Protocol, params.Hostname, params.Port, err)
		authz.WriteError(w, r, authz.Errorf(authz.ErrInternal, "console backend unavailable: "+err.Error()))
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

type nativeConsoleInput struct {
	Type    string `json:"type"`
	KeyCode uint32 `json:"keyCode,omitempty"`
	Down    bool   `json:"down,omitempty"`
	X       int    `json:"x,omitempty"`
	Y       int    `json:"y,omitempty"`
	Buttons uint8  `json:"buttons,omitempty"`
}

// maxConsecutiveFrameErrors is how many failed framebuffer grabs in a row end the
// session. A VM that is booting, resetting or changing video mode has no framebuffer
// for a few seconds; killing the console on the FIRST error made those states look
// like a broken console.
const maxConsecutiveFrameErrors = 5

// serveNativeConsole streams real Hyper-V framebuffer snapshots and accepts
// only bounded, typed keyboard/mouse operations. It intentionally does not use
// VMConnect TCP 2179 as RDP and does not require guest networking or credentials.
//
// Every input costs a real hypervisor round-trip (a remote PowerShell run on the WinRM
// path), so pointer MOTION is coalesced: only the most recent position matters and
// stale ones are dropped instead of queueing behind a console that cannot keep up.
// Button transitions, keys and ctrl-alt-del are never coalesced — losing a click or a
// keystroke is not acceptable.
func (s *Server) serveNativeConsole(w http.ResponseWriter, r *http.Request, native vprovider.NativeConsoleProvider) {
	width, height := 1024, 768
	if v, err := strconv.Atoi(r.URL.Query().Get("w")); err == nil && v >= 320 && v <= 1280 {
		width = v
	}
	if v, err := strconv.Atoi(r.URL.Query().Get("h")); err == nil && v >= 240 && v <= 1024 {
		height = v
	}
	vmID := chi.URLParam(r, "vmID")
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: originPatterns(s.cfg.AllowedOrigins)})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(4096)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	motion := make(chan nativeConsoleInput, 1)    // coalescing slot: newest wins
	discrete := make(chan nativeConsoleInput, 64) // must-deliver: clicks, keys, C-A-D

	// reader: validate, classify, never block on a slow hypervisor.
	go func() {
		defer cancel()
		var lastButtons uint8
		for {
			_, data, readErr := conn.Read(ctx)
			if readErr != nil {
				return
			}
			var in nativeConsoleInput
			if json.Unmarshal(data, &in) != nil {
				continue
			}
			switch in.Type {
			case "key":
				if in.KeyCode == 0 || in.KeyCode > 255 {
					continue
				}
			case "mouse":
				if in.X < 0 || in.X >= width || in.Y < 0 || in.Y >= height || in.Buttons > 7 {
					continue
				}
				if in.Buttons == lastButtons {
					// Pure motion: replace whatever is still pending.
					select {
					case motion <- in:
					default:
						select {
						case <-motion:
						default:
						}
						select {
						case motion <- in:
						default:
						}
					}
					continue
				}
			case "ctrl_alt_del":
			default:
				continue
			}
			select {
			case discrete <- in:
				// Only now is the transition really in flight; updating lastButtons on a
				// dropped event would make the next moves look like plain motion and
				// swallow the press entirely.
				if in.Type == "mouse" {
					lastButtons = in.Buttons
				}
			default:
				log.Printf("console: native input queue full for vm=%s, dropped %s", vmID, in.Type)
			}
		}
	}()

	// dispatcher: applies one operation at a time (the providers are not concurrent).
	go func() {
		for {
			var in nativeConsoleInput
			select {
			case <-ctx.Done():
				return
			case in = <-discrete:
			case in = <-motion:
			}
			callCtx, callCancel := context.WithTimeout(ctx, 10*time.Second)
			var opErr error
			switch in.Type {
			case "key":
				opErr = native.NativeConsoleKey(callCtx, vmID, in.KeyCode, in.Down)
			case "mouse":
				x, y := normalizePointer(in.X, in.Y, width, height)
				opErr = native.NativeConsoleMouse(callCtx, vmID, x, y, in.Buttons)
			case "ctrl_alt_del":
				opErr = native.NativeConsoleCtrlAltDel(callCtx, vmID)
			}
			callCancel()
			if opErr != nil {
				log.Printf("console: native input failed for vm=%s (%s): %v", vmID, in.Type, opErr)
			}
		}
	}()

	// WMI thumbnail generation is deliberately capped at 2 fps to bound CPU and
	// mTLS traffic while remaining responsive for firmware/install consoles.
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	consecutiveErrors := 0
	for first := true; ; first = false {
		if !first {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
		frameCtx, frameCancel := context.WithTimeout(ctx, 15*time.Second)
		frame, frameErr := native.NativeConsoleFrame(frameCtx, vmID, width, height)
		frameCancel()
		if frameErr != nil {
			consecutiveErrors++
			fatal := consecutiveErrors >= maxConsecutiveFrameErrors
			if err := writeNativeConsoleJSON(ctx, conn, map[string]any{
				"type": "error", "message": frameErr.Error(), "fatal": fatal,
			}); err != nil || fatal {
				return
			}
			continue
		}
		consecutiveErrors = 0
		if err := writeNativeConsoleJSON(ctx, conn, map[string]any{"type": "frame", "frame": frame}); err != nil {
			return
		}
	}
}

// normalizePointer maps a click at frame pixel (x,y) of a width x height frame onto the
// device-independent 0..NativeConsoleAbsMax pointer space the providers expect. The
// frame is a SCALED thumbnail of the guest screen, so its pixels are NOT a guest
// position; only the provider knows the guest's real resolution. Edges map exactly to
// 0 and NativeConsoleAbsMax so the pointer can reach every corner.
func normalizePointer(x, y, width, height int) (int, int) {
	return x * vprovider.NativeConsoleAbsMax / max(1, width-1),
		y * vprovider.NativeConsoleAbsMax / max(1, height-1)
}

func writeNativeConsoleJSON(ctx context.Context, conn *websocket.Conn, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, data)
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
