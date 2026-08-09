// ui/src/components/ConsolePanel.tsx
//
// INTEGRATED interactive graphical console — renders a real, live screen (not a
// connection-info panel) for both Linux (VNC) and Windows (RDP) guests via
// guacamole-common-js over a same-origin websocket.
//
// The backend bridges GET /vm/providers/{pid}/vms/{vmId}/console/ws to guacd,
// which speaks VNC/RDP to the VM. The browser side speaks the Guacamole protocol:
// a Guacamole.WebSocketTunnel feeds a Guacamole.Client, whose Display element we
// mount into a container div; Guacamole.Mouse + Guacamole.Keyboard make it
// interactive (keyboard + mouse → guacd → VM).
//
// This component is mounted ONLY when the Console tab is active (see
// VirtualMachineDetail), so no socket opens in the background. It tears the
// client + listeners down on unmount.
//
// `native` selects the second implementation in this file, NativeConsolePanel: the
// agent-less Hyper-V path, where the server pushes framebuffer thumbnails as JSON over the
// same websocket URL and we blit them into a <canvas> ourselves. That path has no guacd
// and no RDP; everything it shows is a PNG the hypervisor really produced.

import { useCallback, useEffect, useRef, useState } from "react";
import Guacamole, { type Client as GuacClient, type Keyboard as GuacKeyboard, type MouseState as GuacMouseState } from "guacamole-common-js";
import { ActionButton } from "./ActionButton";
import { IconRefresh, IconAlert } from "./icons";

interface Props {
  pid: string;
  vmId: string;
  native?: boolean;
}

// Guacamole.Client.onstatechange numeric states.
const STATE_IDLE = 0;
const STATE_CONNECTING = 1;
const STATE_WAITING = 2;
const STATE_CONNECTED = 3;
const STATE_DISCONNECTING = 4;
const STATE_DISCONNECTED = 5;

type Phase = "connecting" | "connected" | "disconnected" | "error";

// Build the same-origin websocket URL (mirrors Terminal.tsx's ws:// vs wss://
// selection from location). The session cookie is sent automatically.
// buildWsUrl returns the tunnel base URL WITHOUT a query string. guacamole-common-js
// appends "?<connectString>" itself, so the w/h/dpi params are passed via
// client.connect(buildConnectString(...)) — putting them here too would produce a
// double "?" and a broken socket.
function buildWsUrl(pid: string, vmId: string): string {
  const proto = window.location.protocol === "https:" ? "wss" : "ws";
  return (
    `${proto}://${window.location.host}/api/v1/vm/providers/${encodeURIComponent(pid)}` +
    `/vms/${encodeURIComponent(vmId)}/console/ws`
  );
}

// buildConnectString is the query guacamole appends after "?": "w=..&h=..&dpi=96".
function buildConnectString(w: number, h: number): string {
  return `w=${w}&h=${h}&dpi=96`;
}

export function ConsolePanel({ pid, vmId, native = false }: Props) {
  if (native) return <NativeConsolePanel pid={pid} vmId={vmId} />;
  return <GuacamoleConsolePanel pid={pid} vmId={vmId} />;
}

function GuacamoleConsolePanel({ pid, vmId }: Props) {
  const containerRef = useRef<HTMLDivElement>(null);
  const displayHostRef = useRef<HTMLDivElement>(null);
  const clientRef = useRef<GuacClient | null>(null);
  const keyboardRef = useRef<GuacKeyboard | null>(null);

  const [phase, setPhase] = useState<Phase>("connecting");
  const [errorMsg, setErrorMsg] = useState<string>("");
  const [fullscreen, setFullscreen] = useState(false);
  // Bumping this re-runs the connect effect (Reconnect button).
  const [attempt, setAttempt] = useState(0);

  const reconnect = useCallback(() => {
    setErrorMsg("");
    setPhase("connecting");
    setAttempt((n) => n + 1);
  }, []);

  useEffect(() => {
    const host = displayHostRef.current;
    const container = containerRef.current;
    if (!host || !container) return;

    setPhase("connecting");
    setErrorMsg("");

    const rect = container.getBoundingClientRect();
    const w = Math.max(640, Math.round(rect.width) || 1024);
    const h = Math.max(480, Math.round(rect.height) || 768);

    const tunnel = new Guacamole.WebSocketTunnel(buildWsUrl(pid, vmId));
    const client = new Guacamole.Client(tunnel);
    clientRef.current = client;

    const display = client.getDisplay();
    const displayEl = display.getElement();
    host.appendChild(displayEl);

    // ---- scale the remote display to fit the container without overflow ----
    const fit = () => {
      const dw = display.getWidth();
      const dh = display.getHeight();
      if (!dw || !dh) return;
      const cw = host.clientWidth || w;
      const ch = host.clientHeight || h;
      const scale = Math.min(cw / dw, ch / dh, 1);
      display.scale(scale > 0 ? scale : 1);
    };
    display.onresize = () => fit();

    // ---- client lifecycle ----
    client.onstatechange = (state: number) => {
      switch (state) {
        case STATE_IDLE:
        case STATE_CONNECTING:
        case STATE_WAITING:
          setPhase("connecting");
          break;
        case STATE_CONNECTED:
          setPhase("connected");
          fit();
          break;
        case STATE_DISCONNECTING:
        case STATE_DISCONNECTED:
          setPhase((p) => (p === "error" ? p : "disconnected"));
          break;
        default:
          break;
      }
    };

    client.onerror = (status) => {
      setErrorMsg(status?.message || `Console error (code ${status?.code ?? "?"})`);
      setPhase("error");
      try {
        client.disconnect();
      } catch {
        /* already gone */
      }
    };

    // ---- interactivity: mouse over the display, keyboard on the document ----
    const mouse = new Guacamole.Mouse(displayEl);
    const sendMouse = (state: GuacMouseState) => {
      // Translate from CSS pixels to the unscaled remote coordinate space.
      const scale = display.getScale() || 1;
      client.sendMouseState({
        ...state,
        x: state.x / scale,
        y: state.y / scale,
      });
    };
    mouse.onmousedown = sendMouse;
    mouse.onmouseup = sendMouse;
    mouse.onmousemove = sendMouse;

    const keyboard = new Guacamole.Keyboard(document);
    keyboardRef.current = keyboard;
    keyboard.onkeydown = (keysym: number) => {
      client.sendKeyEvent(1, keysym);
    };
    keyboard.onkeyup = (keysym: number) => {
      client.sendKeyEvent(0, keysym);
    };

    const onWindowResize = () => fit();
    const ro = new ResizeObserver(() => fit());
    ro.observe(host);
    window.addEventListener("resize", onWindowResize);

    try {
      // guacamole-common-js builds the tunnel URL as `<tunnelURL>?<connectString>`.
      // Calling connect() with no arg appended the literal "?undefined" to the URL,
      // producing ".../console/ws?w=..&dpi=96?undefined" — the socket closed at once
      // and the UI hung on "Opening interactive console". We now pass the params via
      // the connect string so the URL is exactly ".../console/ws?w=..&h=..&dpi=96".
      client.connect(buildConnectString(w, h));
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : "Failed to open console socket");
      setPhase("error");
    }

    return () => {
      ro.disconnect();
      window.removeEventListener("resize", onWindowResize);
      mouse.onmousedown = null;
      mouse.onmouseup = null;
      mouse.onmousemove = null;
      keyboard.onkeydown = null;
      keyboard.onkeyup = null;
      try {
        keyboard.reset();
      } catch {
        /* ignore */
      }
      keyboardRef.current = null;
      try {
        client.disconnect();
      } catch {
        /* ignore */
      }
      clientRef.current = null;
      if (displayEl.parentNode === host) host.removeChild(displayEl);
    };
    // pid/vmId define the target; attempt forces a manual reconnect.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pid, vmId, attempt]);

  const statusLabel =
    phase === "connecting"
      ? "Connecting…"
      : phase === "connected"
        ? "Connected"
        : phase === "error"
          ? "Error"
          : "Disconnected";

  const statusColor =
    phase === "connected"
      ? "var(--ok, #13A688)"
      : phase === "error"
        ? "var(--danger, #E5484D)"
        : "var(--text-muted, #6E8AA6)";

  return (
    <div className="card" style={{ overflow: "hidden" }}>
      <div className="card-header">
        <span className="card-title row" style={{ gap: "var(--sp-2)", alignItems: "center" }}>
          Console
          <span
            className="text-xs"
            style={{
              display: "inline-flex",
              alignItems: "center",
              gap: 6,
              color: statusColor,
            }}
          >
            <span
              aria-hidden
              style={{
                width: 8,
                height: 8,
                borderRadius: "50%",
                background: statusColor,
                display: "inline-block",
              }}
            />
            {statusLabel}
          </span>
        </span>
        <div className="row" style={{ gap: "var(--sp-2)" }}>
          <ActionButton
            size="sm"
            variant="ghost"
            onClick={() => setFullscreen((f) => !f)}
            tooltip={fullscreen ? "Exit fullscreen" : "Fullscreen"}
          >
            {fullscreen ? "Exit fullscreen" : "Fullscreen"}
          </ActionButton>
          <ActionButton size="sm" variant="ghost" onClick={reconnect} tooltip="Reconnect">
            <IconRefresh size={14} />
            Reconnect
          </ActionButton>
        </div>
      </div>

      <div className="card-body" style={{ padding: 0 }}>
        <div
          ref={containerRef}
          style={
            fullscreen
              ? {
                  position: "fixed",
                  inset: 0,
                  zIndex: 1000,
                  background: "#000",
                }
              : {
                  position: "relative",
                  width: "100%",
                  height: 600,
                  background: "#000",
                }
          }
        >
          {/* The Guacamole display element is appended here. */}
          <div
            ref={displayHostRef}
            tabIndex={0}
            style={{
              position: "absolute",
              inset: 0,
              display: "flex",
              alignItems: "center",
              justifyContent: "center",
              outline: "none",
              cursor: phase === "connected" ? "none" : "default",
              overflow: "hidden",
            }}
          />

          {fullscreen ? (
            <ActionButton
              size="sm"
              variant="ghost"
              onClick={() => setFullscreen(false)}
              style={{ position: "absolute", top: 12, right: 12, zIndex: 1001 }}
            >
              Exit fullscreen
            </ActionButton>
          ) : null}

          {phase !== "connected" ? (
            <div
              style={{
                position: "absolute",
                inset: 0,
                display: "flex",
                flexDirection: "column",
                alignItems: "center",
                justifyContent: "center",
                gap: "var(--sp-3)",
                color: "var(--text, #E6EEF6)",
                background: "rgba(6,19,32,0.72)",
                textAlign: "center",
                padding: "var(--sp-4)",
                zIndex: 2,
              }}
            >
              {phase === "connecting" ? (
                <span className="text-sm muted">Opening interactive console…</span>
              ) : phase === "error" ? (
                <>
                  <span className="row" style={{ gap: "var(--sp-2)", color: "var(--danger, #E5484D)" }}>
                    <IconAlert size={16} />
                    <span className="text-sm">{errorMsg || "Console connection failed."}</span>
                  </span>
                  <ActionButton size="sm" variant="primary" onClick={reconnect}>
                    <IconRefresh size={14} />
                    Reconnect
                  </ActionButton>
                </>
              ) : (
                <>
                  <span className="text-sm muted">Console disconnected.</span>
                  <ActionButton size="sm" variant="primary" onClick={reconnect}>
                    <IconRefresh size={14} />
                    Reconnect
                  </ActionButton>
                </>
              )}
            </div>
          ) : null}
        </div>
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Native Hyper-V console: the server (serveNativeConsole in
// server/internal/api/console.go) ticks NativeConsoleFrame — a
// Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage call — and pushes each
// thumbnail as {type:"frame",frame:{mimeType,width,height,data}} where `data` is base64 PNG.
// Input goes back as typed {key|mouse|ctrl_alt_del} messages.
// ---------------------------------------------------------------------------

type NativeFramePayload = { mimeType: string; width: number; height: number; data: string };
type NativeFrame = { type: "frame"; frame: NativeFramePayload };
// `fatal` distinguishes a transient miss (VM booting / resetting / changing video mode,
// the server keeps retrying) from the end of the session.
type NativeError = { type: "error"; message: string; fatal?: boolean };

// What the *picture* is doing, as opposed to what the socket is doing: "idle" = the socket
// is open but no frame has ever been painted, "live" = frames are landing on the canvas,
// "stalled" = frames stopped. It is only ever moved to "live" by a frame that actually
// reached the canvas, so the indicator can never claim a stream that is not flowing.
type StreamState = "idle" | "live" | "stalled";

// Pointer motion is throttled because every event costs a real hypervisor round-trip:
// Msvm_SyntheticMouse SetAbsolutePosition/SetButton measures ~43 ms in-process on the
// customer's Windows Server 2022 host. The old 60 ms window was sized for the era when the
// agent spawned powershell.exe per operation (~540 ms/event); at 43 ms a 30 ms window is
// still roughly one event per round-trip while halving the lag of a drag. Button
// transitions bypass the throttle entirely: a click must never be dropped.
const MOUSE_MOVE_INTERVAL_MS = 30;

// The server ticks frames every 500 ms (serveNativeConsole) and a thumbnail costs ~135 ms of
// WMI, so ~650 ms is the normal gap. Past this, frames really have stopped and we say so
// instead of leaving a frozen screenshot looking live.
const STALL_AFTER_MS = 2500;

// Sliding window used to report the frame rate actually observed on this canvas.
const FPS_WINDOW_MS = 4000;

// base64ToBuffer un-base64s the PNG carried in the JSON envelope. The bytes are needed as
// bytes so they can go into a Blob for createImageBitmap; feeding a data: URL to an Image
// instead makes the browser re-parse a several-hundred-kilobyte URL string per frame.
function base64ToBuffer(base64: string): ArrayBuffer {
  const binary = atob(base64);
  const buffer = new ArrayBuffer(binary.length);
  const bytes = new Uint8Array(buffer);
  for (let i = 0; i < binary.length; i += 1) bytes[i] = binary.charCodeAt(i);
  return buffer;
}

type DecodedFrame = { source: CanvasImageSource; release: () => void };

// decodeFrame turns one wire frame into something drawImage() can blit.
//
// Fast path: createImageBitmap() decodes the PNG off the main thread and hands back an
// ImageBitmap that is already in the compositor's format, so the subsequent drawImage() is a
// synchronous blit with no further decoding. The previous path (new Image() + data: URL +
// onload) charged a string parse, a decode and an extra event-loop turn to every frame, and
// queued one Image per frame when they arrived faster than they decoded.
//
// Fallback for browsers without createImageBitmap (older Safari): the original Image path.
// Both reject on a corrupt frame — a frame that cannot be decoded is simply not painted.
async function decodeFrame(frame: NativeFramePayload): Promise<DecodedFrame> {
  if (typeof createImageBitmap === "function") {
    const blob = new Blob([base64ToBuffer(frame.data)], { type: frame.mimeType });
    const bitmap = await createImageBitmap(blob);
    return { source: bitmap, release: () => bitmap.close() };
  }
  const image = new Image();
  const ready = new Promise<void>((resolve, reject) => {
    image.onload = () => resolve();
    image.onerror = () => reject(new Error(`could not decode ${frame.mimeType || "image"} frame`));
  });
  image.src = `data:${frame.mimeType};base64,${frame.data}`;
  await ready;
  return { source: image, release: () => undefined };
}

function NativeConsolePanel({ pid, vmId }: Props) {
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const socketRef = useRef<WebSocket | null>(null);
  const [phase, setPhase] = useState<Phase>("connecting");
  const [stream, setStream] = useState<StreamState>("idle");
  const [fps, setFps] = useState(0);
  const [stalledSeconds, setStalledSeconds] = useState(0);
  const [errorMsg, setErrorMsg] = useState("");
  const [fullscreen, setFullscreen] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const lastMoveRef = useRef(0);
  const lastButtonsRef = useRef(0);
  // True once a frame has been painted, i.e. once canvas.width/height are the frame's real
  // geometry. A blank <canvas> defaults to 300x150, so its size cannot be used to tell
  // "no frame yet" apart from "a 300x150 frame" — and mapping a click through the wrong
  // geometry would send the hypervisor a position the user never pointed at.
  const paintedRef = useRef(false);
  // Trailing-edge motion: the newest position suppressed by the throttle, plus the timer
  // that will actually send it. Never a fabricated position — always one the pointer had.
  const pendingMoveRef = useRef<{ x: number; y: number; buttons: number } | null>(null);
  const moveTimerRef = useRef<number | null>(null);

  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    // One context for the life of the socket. `alpha:false` lets the compositor skip
    // blending (the guest screen is opaque) and `desynchronized:true` allows the browser to
    // present the blit without waiting for the next full page composite — both matter when
    // the whole point of this change is to cut per-frame latency.
    const ctx = canvas.getContext("2d", { alpha: false, desynchronized: true });
    if (!ctx) {
      setErrorMsg("This browser cannot render the console (2D canvas unavailable).");
      setPhase("error");
      return;
    }

    setPhase("connecting");
    setStream("idle");
    setFps(0);
    setStalledSeconds(0);
    setErrorMsg("");
    lastButtonsRef.current = 0;
    lastMoveRef.current = 0;
    paintedRef.current = false;

    let disposed = false;
    // Newest-frame-wins slot. `pending` is what still has to be painted; `decoding` says a
    // decode is already running, so frames never queue up behind a slow decode.
    let pending: NativeFramePayload | null = null;
    let decoding = false;
    // Timestamps of frames that really reached the canvas, for the observed frame rate.
    const paintedAt: number[] = [];
    let lastPaintAt = 0;

    const paint = async () => {
      decoding = true;
      try {
        while (!disposed && pending) {
          const frame = pending;
          // Taking the slot drops any frame that arrived while the previous one decoded:
          // a 600 ms-old screenshot painted late is worse than one never painted, and this
          // guarantees we never draw the same frame twice or draw them out of order.
          pending = null;
          let decoded: DecodedFrame;
          try {
            decoded = await decodeFrame(frame);
          } catch {
            // A frame we could not decode is a frame the user never saw: say so, keep the
            // session, and let the next good frame clear the banner.
            setErrorMsg(`Dropped an unreadable ${frame.mimeType || "image"} frame.`);
            continue;
          }
          if (disposed) {
            decoded.release();
            return;
          }
          // Assigning width/height clears the canvas and reallocates its backing store, so
          // only touch the attributes when the frame geometry actually changed.
          if (canvas.width !== frame.width || canvas.height !== frame.height) {
            canvas.width = frame.width;
            canvas.height = frame.height;
          }
          ctx.drawImage(decoded.source, 0, 0);
          decoded.release();
          paintedRef.current = true;
          const now = performance.now();
          lastPaintAt = now;
          paintedAt.push(now);
          // Pixels are on screen — only now is the stream "live" and the banner stale.
          setStream("live");
          setStalledSeconds(0);
          setErrorMsg("");
        }
      } finally {
        decoding = false;
      }
    };

    const ws = new WebSocket(`${buildWsUrl(pid, vmId)}?w=1024&h=768`);
    socketRef.current = ws;
    // The socket being open is the truth about the socket, not about the picture: the first
    // frame is still ~650 ms away. `stream` carries the picture's truth.
    ws.onopen = () => setPhase("connected");
    ws.onmessage = (event) => {
      let message: NativeFrame | NativeError;
      try {
        message = JSON.parse(String(event.data));
      } catch {
        return;
      }
      if (message.type === "error") {
        setErrorMsg(message.message);
        // Only a fatal error ends the console; otherwise stay connected and let the
        // next frame clear the banner.
        if (message.fatal) setPhase("error");
        return;
      }
      pending = message.frame;
      if (!decoding) void paint();
    };
    ws.onerror = () => {
      setErrorMsg("Native Hyper-V console connection failed.");
      setPhase("error");
    };
    ws.onclose = () => setPhase((current) => (current === "error" ? current : "disconnected"));

    // Health tick: reports the measured rate and, when frames stop, says the picture is
    // stale rather than leaving a frozen screenshot looking live.
    const health = window.setInterval(() => {
      if (disposed || lastPaintAt === 0) return; // nothing painted yet: still "idle"
      const now = performance.now();
      while (paintedAt.length > 0 && now - paintedAt[0] > FPS_WINDOW_MS) paintedAt.shift();
      const silentMs = now - lastPaintAt;
      if (silentMs > STALL_AFTER_MS) {
        setStream("stalled");
        setStalledSeconds(Math.round(silentMs / 1000));
        setFps(0);
        return;
      }
      const span = paintedAt.length >= 2 ? paintedAt[paintedAt.length - 1] - paintedAt[0] : 0;
      const observed = span > 0 ? ((paintedAt.length - 1) * 1000) / span : 0;
      // Only re-render when the displayed figure would actually change.
      setFps((previous) => (Math.abs(previous - observed) < 0.05 ? previous : observed));
    }, 500);

    return () => {
      disposed = true;
      window.clearInterval(health);
      if (moveTimerRef.current !== null) {
        window.clearTimeout(moveTimerRef.current);
        moveTimerRef.current = null;
      }
      pendingMoveRef.current = null;
      socketRef.current = null;
      ws.close();
    };
  }, [pid, vmId, attempt]);

  const send = (value: object) => {
    if (socketRef.current?.readyState === WebSocket.OPEN) socketRef.current.send(JSON.stringify(value));
  };
  const toVirtualKey = (event: React.KeyboardEvent<HTMLCanvasElement>): number => {
    if (/^Key[A-Z]$/.test(event.code)) return event.code.charCodeAt(3);
    if (/^Digit[0-9]$/.test(event.code)) return event.code.charCodeAt(5);
    const byCode: Record<string, number> = {
      Backquote: 192, Minus: 189, Equal: 187, BracketLeft: 219, BracketRight: 221,
      Backslash: 220, Semicolon: 186, Quote: 222, Comma: 188, Period: 190, Slash: 191,
      Numpad0: 96, Numpad1: 97, Numpad2: 98, Numpad3: 99, Numpad4: 100,
      Numpad5: 101, Numpad6: 102, Numpad7: 103, Numpad8: 104, Numpad9: 105,
      NumpadMultiply: 106, NumpadAdd: 107, NumpadSubtract: 109, NumpadDecimal: 110, NumpadDivide: 111,
    };
    return byCode[event.code] ?? ({ Enter: 13, Escape: 27, Backspace: 8, Tab: 9, Space: 32,
      Shift: 16, Control: 17, Alt: 18, Meta: 91, CapsLock: 20, NumLock: 144,
      Insert: 45, Delete: 46, ArrowLeft: 37, ArrowUp: 38, ArrowRight: 39, ArrowDown: 40,
      Home: 36, End: 35, PageUp: 33, PageDown: 34, Pause: 19, PrintScreen: 44,
      F1: 112, F2: 113, F3: 114, F4: 115, F5: 116, F6: 117, F7: 118, F8: 119,
      F9: 120, F10: 121, F11: 122, F12: 123 } as Record<string, number>)[event.key] ?? 0;
  };
  // Keys are sent the instant the DOM event fires — no debounce, no waiting for a frame to
  // come back — because the wire cost of one Msvm_Keyboard PressKey/ReleaseKey is ~43 ms and
  // any UI-side wait would now be the dominant term in how fast a character appears.
  const key = (event: React.KeyboardEvent<HTMLCanvasElement>, down: boolean) => {
    const keyCode = toVirtualKey(event);
    if (!keyCode) return; // unmapped key: leave it to the browser rather than half-send it
    event.preventDefault();
    // The guest keyboard stays pressed between our PressKey and ReleaseKey, so Windows
    // generates its own auto-repeat. Forwarding the browser's repeated keydowns would spend
    // one hypervisor round-trip per repeat and push the eventual key-up behind all of them.
    if (down && event.repeat) return;
    send({ type: "key", keyCode, down });
  };

  // flushPendingMove sends the most recent position the throttle suppressed, so the pointer
  // never comes to rest on a stale pixel just because the last move of a gesture fell inside
  // the throttle window.
  const flushPendingMove = () => {
    moveTimerRef.current = null;
    const move = pendingMoveRef.current;
    pendingMoveRef.current = null;
    if (!move) return;
    lastMoveRef.current = Date.now();
    send({ type: "mouse", ...move });
  };

  const mouse = (event: React.MouseEvent<HTMLCanvasElement>) => {
    const canvas = canvasRef.current;
    // No frame painted yet -> no real coordinate space to map into; nothing meaningful to send.
    if (!canvas || !paintedRef.current) return;
    // MouseEvent.buttons already encodes bit0=left, bit1=right, bit2=middle — the same
    // order as Msvm_SyntheticMouse's 1-based ButtonIndex (1=left, 2=right, 3=middle),
    // so it travels as-is. (An earlier revision re-mapped it and swapped middle/right.)
    const buttons = event.buttons & 7;
    const buttonsChanged = buttons !== lastButtonsRef.current;
    const rect = canvas.getBoundingClientRect();
    const x = Math.max(0, Math.min(canvas.width - 1, Math.round(((event.clientX - rect.left) * canvas.width) / rect.width)));
    const y = Math.max(0, Math.min(canvas.height - 1, Math.round(((event.clientY - rect.top) * canvas.height) / rect.height)));
    const now = Date.now();
    const sinceLast = now - lastMoveRef.current;
    // Throttle pure motion; never throttle a press or a release.
    if (!buttonsChanged && sinceLast < MOUSE_MOVE_INTERVAL_MS) {
      pendingMoveRef.current = { x, y, buttons };
      if (moveTimerRef.current === null) {
        moveTimerRef.current = window.setTimeout(flushPendingMove, MOUSE_MOVE_INTERVAL_MS - sinceLast);
      }
      return;
    }
    // A press, a release or a move past the window supersedes anything still queued: it
    // already carries the newest position.
    pendingMoveRef.current = null;
    if (moveTimerRef.current !== null) {
      window.clearTimeout(moveTimerRef.current);
      moveTimerRef.current = null;
    }
    lastButtonsRef.current = buttons;
    lastMoveRef.current = now;
    send({ type: "mouse", x, y, buttons });
  };

  // Status shown in the header. Everything below "connected" describes the socket; once the
  // socket is up the label describes the picture, and "Live" is reached only by frames that
  // were painted (see `paint`). No indicator here is driven by anything else.
  const live = phase === "connected" && stream === "live";
  const statusLabel =
    phase === "connecting"
      ? "Connecting…"
      : phase === "error"
        ? "Error"
        : phase === "disconnected"
          ? "Disconnected"
          : stream === "idle"
            ? "Waiting for first frame…"
            : stream === "stalled"
              ? `Stalled — no frame for ${stalledSeconds}s`
              : `Live · ${fps.toFixed(1)} fps`;
  const statusColor = live
    ? "var(--success, #13A688)"
    : phase === "error"
      ? "var(--danger, #E5484D)"
      : phase === "connected" && stream === "stalled"
        ? "var(--warning, #E08A00)"
        : "var(--text-muted, #7C93AC)";

  return (
    <div className="card" style={fullscreen ? { position: "fixed", inset: 0, zIndex: 1000, background: "#000" } : { overflow: "hidden" }}>
      <div className="card-header">
        <span className="card-title row" style={{ gap: "var(--sp-2)", alignItems: "center" }}>
          Hyper-V native console
          <span className="text-xs" style={{ display: "inline-flex", alignItems: "center", gap: 6, color: statusColor }}>
            <span
              aria-hidden
              style={{ width: 8, height: 8, borderRadius: "50%", background: statusColor, display: "inline-block" }}
            />
            {statusLabel}
          </span>
        </span>
        <div className="row" style={{ gap: "var(--sp-2)" }}>
          <ActionButton size="sm" variant="ghost" onClick={() => send({ type: "ctrl_alt_del" })}>Ctrl+Alt+Del</ActionButton>
          <ActionButton size="sm" variant="ghost" onClick={() => setFullscreen((value) => !value)}>{fullscreen ? "Exit fullscreen" : "Fullscreen"}</ActionButton>
          <ActionButton size="sm" variant="ghost" onClick={() => setAttempt((value) => value + 1)}><IconRefresh size={14} />Reconnect</ActionButton>
        </div>
      </div>
      <div className="card-body" style={{ position: "relative", padding: 0, height: fullscreen ? "calc(100vh - 52px)" : 600, display: "grid", placeItems: "center", background: "#000" }}>
        {errorMsg ? (
          <div
            style={{
              position: "absolute",
              top: 12,
              left: "50%",
              transform: "translateX(-50%)",
              zIndex: 3,
              color: "var(--danger, #E5484D)",
              background: "rgba(6,19,32,0.86)",
              padding: "var(--sp-2) var(--sp-3)",
              borderRadius: 6,
            }}
          >
            <IconAlert size={16} /> {errorMsg}
            {phase === "error" ? null : " — retrying…"}
          </div>
        ) : null}
        {/* The last painted frame stays on screen while the stream is stalled — dimmed, so a
            frozen screenshot is never mistaken for a live screen. */}
        <canvas
          ref={canvasRef}
          tabIndex={0}
          aria-label="Hyper-V virtual machine console"
          onKeyDown={(event) => key(event, true)}
          onKeyUp={(event) => key(event, false)}
          onMouseMove={mouse}
          onMouseDown={mouse}
          onMouseUp={mouse}
          onContextMenu={(event) => event.preventDefault()}
          style={{
            maxWidth: "100%",
            maxHeight: "100%",
            outline: "none",
            opacity: phase === "connected" && stream === "stalled" ? 0.45 : 1,
            transition: "opacity 120ms linear",
          }}
        />

        {phase !== "connected" || stream === "idle" ? (
          <div
            style={{
              position: "absolute",
              inset: 0,
              display: "flex",
              flexDirection: "column",
              alignItems: "center",
              justifyContent: "center",
              gap: "var(--sp-3)",
              color: "var(--text-primary, #E6EEF6)",
              background: "rgba(6,19,32,0.72)",
              textAlign: "center",
              padding: "var(--sp-4)",
              zIndex: 2,
            }}
          >
            {phase === "connecting" ? (
              <span className="text-sm muted">Opening native console…</span>
            ) : phase === "connected" ? (
              <span className="text-sm muted">Waiting for the first frame from the hypervisor…</span>
            ) : (
              <>
                <span className="text-sm muted">
                  {phase === "error" ? "Console stopped." : "Console disconnected."}
                </span>
                <ActionButton size="sm" variant="primary" onClick={() => setAttempt((value) => value + 1)}>
                  <IconRefresh size={14} />
                  Reconnect
                </ActionButton>
              </>
            )}
          </div>
        ) : null}
      </div>
    </div>
  );
}
