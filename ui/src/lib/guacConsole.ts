// ui/src/lib/guacConsole.ts
//
// VM console session through the guacd proxy: guacamole-common-js over the
// server's console/ws WebSocket (browser <-> UniHV <-> guacd <-> VNC/RDP). This
// is the transport of hypervisors whose console is RDP (Hyper-V); VNC
// hypervisors use the native path (rfbConsole.ts) and need no guacd.

import Guacamole, { type MouseState as GuacMouseState } from "guacamole-common-js";
import { guacConnectString, type ConsoleEvents, type ConsoleSession } from "./console";

// Guacamole.Client.onstatechange numeric states.
const STATE_CONNECTED = 3;
const STATE_DISCONNECTING = 4;
const STATE_DISCONNECTED = 5;

// X11 keysyms of Ctrl+Alt+Del.
const KEY_CTRL_L = 0xffe3;
const KEY_ALT_L = 0xffe9;
const KEY_DELETE = 0xffff;

/**
 * Open a guacd console into `host`. `url` is the tunnel URL WITHOUT a query
 * string (guacamole-common-js appends "?<connect string>" itself).
 */
export function startGuacConsole(
  host: HTMLElement,
  url: string,
  fit: boolean,
  events: ConsoleEvents,
): ConsoleSession {
  const w = Math.max(640, Math.round(host.clientWidth) || 1024);
  const h = Math.max(480, Math.round(host.clientHeight) || 768);

  const tunnel = new Guacamole.WebSocketTunnel(url);
  const client = new Guacamole.Client(tunnel);
  const display = client.getDisplay();
  const displayEl = display.getElement();
  host.appendChild(displayEl);

  let disposed = false;
  let failed = false;
  let fitToWindow = fit;

  // Scale the remote display to fit the panel (never above 1:1), or show it 1:1.
  const applyScale = () => {
    const dw = display.getWidth();
    const dh = display.getHeight();
    if (!dw || !dh) return;
    if (!fitToWindow) {
      display.scale(1);
      return;
    }
    const scale = Math.min((host.clientWidth || w) / dw, (host.clientHeight || h) / dh, 1);
    display.scale(scale > 0 ? scale : 1);
  };
  display.onresize = () => applyScale();

  client.onstatechange = (state: number) => {
    if (disposed) return;
    if (state === STATE_CONNECTED) {
      events.onConnected();
      applyScale();
    } else if ((state === STATE_DISCONNECTING || state === STATE_DISCONNECTED) && !failed) {
      events.onEnded({ phase: "disconnected", message: "Console disconnected." });
    }
  };
  client.onerror = (status) => {
    if (disposed) return;
    failed = true;
    events.onEnded({
      phase: "error",
      message: status?.message || `Console error (code ${status?.code ?? "?"})`,
    });
    try {
      client.disconnect();
    } catch {
      /* already gone */
    }
  };

  // Mouse over the display, keyboard on the document.
  const mouse = new Guacamole.Mouse(displayEl);
  const sendMouse = (state: GuacMouseState) => {
    // Translate from CSS pixels to the unscaled remote coordinate space.
    const scale = display.getScale() || 1;
    client.sendMouseState({ ...state, x: state.x / scale, y: state.y / scale });
  };
  mouse.onmousedown = sendMouse;
  mouse.onmouseup = sendMouse;
  mouse.onmousemove = sendMouse;

  const keyboard = new Guacamole.Keyboard(document);
  keyboard.onkeydown = (keysym: number) => {
    client.sendKeyEvent(1, keysym);
  };
  keyboard.onkeyup = (keysym: number) => {
    client.sendKeyEvent(0, keysym);
  };

  const ro = new ResizeObserver(() => applyScale());
  ro.observe(host);

  // connect() with no argument would append the literal "?undefined" to the URL.
  client.connect(guacConnectString(w, h));

  return {
    disconnect() {
      if (disposed) return;
      disposed = true;
      ro.disconnect();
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
      try {
        client.disconnect();
      } catch {
        /* ignore */
      }
      if (displayEl.parentNode === host) host.removeChild(displayEl);
    },
    sendCtrlAltDel() {
      if (disposed) return;
      for (const k of [KEY_CTRL_L, KEY_ALT_L, KEY_DELETE]) client.sendKeyEvent(1, k);
      for (const k of [KEY_DELETE, KEY_ALT_L, KEY_CTRL_L]) client.sendKeyEvent(0, k);
    },
    setFit(next: boolean) {
      fitToWindow = next;
      applyScale();
    },
    focus() {
      host.focus();
    },
  };
}
