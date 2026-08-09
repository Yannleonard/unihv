package api

import (
	"context"
	"encoding/json"
	"hash/fnv"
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

// Frame pacing. The loop used to be a fixed 500 ms ticker (2 fps), a rate chosen when
// one frame really did cost the better part of a second because the Windows agent ran
// every console operation by spawning powershell.exe (~657 ms of process start alone,
// measured on the reference Windows Server 2022 host). The agent now calls the Hyper-V
// provider in process over COM/WMI, where one
// Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage costs ~135 ms on
// that same host, so a fixed 500 ms interval throws most of the budget away — while a
// slow or remote (WinRM) host is still slower than any fixed interval we could pick.
// Hence: no fixed rate at all. Each wait is derived from the measured cost of the
// previous cycle.
const (
	// targetFrameInterval is the pacing goal and the steady-state ceiling: 10 fps. This
	// is a management console — firmware screens, installers, login prompts — not a
	// video stream, so we do not spend host CPU and mTLS bandwidth chasing more than
	// that even on a host that could deliver it. The one exception is a capture pulled
	// forward by an input (see inputFrameDelay); that cannot run away either, because
	// each input is itself a serialized round-trip to the hypervisor.
	targetFrameInterval = 100 * time.Millisecond
	// maxFrameInterval bounds the other end at ~0.5 fps. A host whose captures have
	// become very slow degrades to a slideshow instead of falling further behind on
	// every frame, and still gets polled often enough to recover on its own.
	maxFrameInterval = 2 * time.Second
	// frameDutyDivisor sets the breathing room left after each capture: at least
	// elapsed/frameDutyDivisor of idle time. The live Hyper-V backend serializes every
	// COM/WMI call on one mutex (liveBackend.mu), so a capture in flight blocks the
	// keystroke behind it; this guarantees a free window between captures for input
	// instead of a frame loop that owns the provider continuously.
	frameDutyDivisor = 4
	// inputFrameDelay is the shortest wait after an input operation landed. It doubles
	// as the delay that lets the guest actually repaint before we photograph it.
	inputFrameDelay = 50 * time.Millisecond
	// frameErrorInterval paces RETRIES after a failed capture on their own, slower
	// clock: a capture can fail in microseconds (a VM that is booting has no video head
	// at all), and spinning on it would flood the browser with error messages. Keeping
	// it at the old ticker's 500 ms means maxConsecutiveFrameErrors failures still span
	// the same ~2 s of grace before the console gives up.
	frameErrorInterval = 500 * time.Millisecond
	// frameKeepaliveInterval bounds how long identical-frame suppression may stay
	// silent: past it the next capture is transmitted even if it is byte-identical.
	// The value is NOT free to raise. The console UI declares the stream "stalled"
	// after STALL_AFTER_MS = 2500 ms without a painted frame (ui/src/components/
	// ConsolePanel.tsx), and a VM parked on a login prompt produces identical frames
	// forever — suppressing them for longer than that window would make a perfectly
	// healthy static console report itself as broken. Staying well under it also keeps
	// idle proxies from timing the websocket out and lets a client whose canvas missed
	// a draw converge without the user touching anything. Suppression still removes the
	// large majority of a static console's traffic: one frame every 1.5 s instead of
	// one every ~200 ms.
	frameKeepaliveInterval = 1500 * time.Millisecond
)

// serveNativeConsole streams real Hyper-V framebuffer snapshots and accepts
// only bounded, typed keyboard/mouse operations. It intentionally does not use
// VMConnect TCP 2179 as RDP and does not require guest networking or credentials.
//
// Every input costs a real hypervisor round-trip (an in-process COM/WMI call on the
// local-agent path, a remote PowerShell run on the WinRM path), so pointer MOTION is
// coalesced: only the most recent position matters and stale ones are dropped instead
// of queueing behind a console that cannot keep up. Button transitions, keys and
// ctrl-alt-del are never coalesced — losing a click or a keystroke is not acceptable.
//
// The frame loop is self-pacing (see targetFrameInterval) and suppresses frames
// identical to the one already on the client's canvas. All of its state is local to
// this function, so a reconnect starts from a clean slate and always gets a first
// frame — a stale hash surviving a reconnect would leave the new canvas black.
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
	// applied signals the frame loop that an input operation just reached the guest, so
	// the next capture can be pulled forward: the frame right after a keystroke or a
	// click is precisely the one the user is waiting to see. Buffered 1 and never
	// blocking — a burst of typing must not stall the dispatcher, and one wake-up is
	// enough to cover any number of inputs applied since the last frame.
	applied := make(chan struct{}, 1)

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
				// The operation never reached the guest, so nothing on screen changed
				// because of it: no reason to pull a capture forward.
				continue
			}
			select {
			case applied <- struct{}{}:
			default:
			}
		}
	}()

	var (
		consecutiveErrors int
		lastFingerprint   uint64
		haveFingerprint   bool // false until a frame has actually been written to this conn
		lastSent          time.Time
		cycleStart        time.Time
	)
	for first := true; ; first = false {
		if !first {
			// Pace off the cost of the PREVIOUS cycle — capture plus PNG/base64 plus the
			// websocket write, i.e. everything that actually consumes the host and the
			// transport — measured from cycleStart, which is set after the wait.
			delay, floor := framePacing(time.Since(cycleStart), consecutiveErrors > 0)
			if !waitBeforeNextFrame(ctx, delay, floor, applied) {
				return
			}
		}
		cycleStart = time.Now()
		// An input applied before this capture starts is already in this capture, so its
		// wake-up is spent here: only inputs that land DURING or AFTER the capture may
		// pull the NEXT one forward. Without this drain every input would cost one extra
		// capture of a screen it had already been photographed on.
		select {
		case <-applied:
		default:
		}
		frameCtx, frameCancel := context.WithTimeout(ctx, 15*time.Second)
		frame, frameErr := native.NativeConsoleFrame(frameCtx, vmID, width, height)
		frameCancel()
		if frameErr == nil && frame == nil {
			// A provider returns a frame or an error. Announcing a nil frame as a frame
			// would be reporting a screenshot that does not exist.
			frameErr = consoleErr("console provider returned no frame")
		}
		if frameErr != nil {
			consecutiveErrors++
			fatal := consecutiveErrors >= maxConsecutiveFrameErrors
			// The browser clears its error banner when a frame arrives, so the next good
			// frame must never be suppressed as a duplicate of the one sent before the
			// error — that would leave a stale error over a live console.
			haveFingerprint = false
			if err := writeNativeConsoleJSON(ctx, conn, map[string]any{
				"type": "error", "message": frameErr.Error(), "fatal": fatal,
			}); err != nil || fatal {
				return
			}
			continue
		}
		consecutiveErrors = 0
		fingerprint := frameFingerprint(frame)
		if haveFingerprint && fingerprint == lastFingerprint && time.Since(lastSent) < frameKeepaliveInterval {
			// Byte-identical to what the client already shows: nothing to redraw. The
			// frame was still really captured — we drop the transmission, not the poll.
			continue
		}
		if err := writeNativeConsoleJSON(ctx, conn, map[string]any{"type": "frame", "frame": frame}); err != nil {
			return
		}
		// Only a written frame is on the client's canvas, so only a written frame may
		// suppress a later one.
		lastFingerprint, haveFingerprint, lastSent = fingerprint, true, time.Now()
	}
}

// framePacing derives the wait before the next capture from the measured cost of the
// previous cycle. delay is the normal wait; floor is the shortest it may be cut to when
// an input operation has just landed. Both are bounded by maxFrameInterval, so a host
// that has become slow is polled less often rather than being queued up on: the next
// capture is only ever scheduled AFTER the previous one finished, so the loop can never
// accumulate a backlog of pending frames the way a fixed ticker does.
func framePacing(elapsed time.Duration, afterError bool) (delay, floor time.Duration) {
	floor = elapsed / frameDutyDivisor
	if floor < inputFrameDelay {
		floor = inputFrameDelay
	}
	delay = targetFrameInterval - elapsed
	if delay < floor {
		delay = floor
	}
	if afterError {
		if delay < frameErrorInterval {
			delay = frameErrorInterval
		}
		// Typing at a console that cannot produce frames must not accelerate retries.
		floor = delay
	}
	if delay > maxFrameInterval {
		delay = maxFrameInterval
	}
	if floor > delay {
		floor = delay
	}
	return delay, floor
}

// waitBeforeNextFrame paces the frame loop. It normally waits delay, but returns as soon
// as floor has passed when an input operation landed in the meantime (applied), because
// after a keystroke or a click the changed screen is exactly what the user is waiting
// for. floor is what keeps that shortcut safe: it preserves the slow-host breathing room
// computed by framePacing, so held keys and dragged pointers cannot turn into a capture
// storm on a provider that is already struggling. Returns false when the session is over.
func waitBeforeNextFrame(ctx context.Context, delay, floor time.Duration, applied <-chan struct{}) bool {
	timer := time.NewTimer(floor)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	}
	rest := delay - floor
	if rest <= 0 {
		return true
	}
	timer.Reset(rest)
	select {
	case <-ctx.Done():
		return false
	// applied is buffered, so an input that landed during the floor wait above is still
	// waiting here and wakes the loop immediately.
	case <-applied:
	case <-timer.C:
	}
	return true
}

// frameFingerprint is a content hash of an encoded frame, used to skip re-sending a
// frame identical to the one already on the client's canvas. A console parked on a login
// prompt, a BIOS menu or an installer progress screen is completely static, and every
// skipped frame is a PNG not pushed over mTLS and a decode the browser does not do.
// FNV-1a is not a security primitive and does not need to be: it compares our own
// Msvm_VirtualSystemManagementService thumbnails against each other, and the worst case
// of a collision is one update deferred until frameKeepaliveInterval re-sends it.
func frameFingerprint(f *vprovider.NativeConsoleFrame) uint64 {
	h := fnv.New64a()
	// Geometry and encoding are part of the identity: a frame with the same bytes but a
	// different declared size is a different picture on the canvas.
	_, _ = io.WriteString(h, f.MIMEType+"|"+strconv.Itoa(f.Width)+"x"+strconv.Itoa(f.Height)+"|")
	_, _ = h.Write(f.Data)
	return h.Sum64()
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
