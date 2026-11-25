// ui/src/lib/rfbConsole.ts
//
// Native VM console session: noVNC (the open-source in-browser RFB/VNC client,
// @novnc/novnc, MPL-2.0) over the server's console/rfb WebSocket. The server
// bridges that socket to the VM display and has already authenticated to it, so
// the browser is never asked for (and never sees) a VNC password.
//
// This module is loaded on demand (dynamic import from ConsolePanel) so noVNC is
// only downloaded when a console is opened. noVNC renders into a <canvas> and
// talks over a same-origin WebSocket: nothing here needs a relaxed CSP.

import RFB from "@novnc/novnc/core/rfb.js";
import { describeRfbEnd, type ConsoleEvents, type ConsoleSession } from "./console";

export function startRfbConsole(
  target: HTMLElement,
  url: string,
  fit: boolean,
  events: ConsoleEvents,
): ConsoleSession {
  // "binary" is the conventional subprotocol of RFB-over-WebSocket bridges.
  const rfb = new RFB(target, url, { shared: true, wsProtocols: ["binary"] });
  rfb.background = "#000";
  rfb.focusOnClick = true;
  rfb.resizeSession = false; // never resize the guest's screen from the browser
  rfb.scaleViewport = fit;
  rfb.clipViewport = false;

  let disposed = false;
  let connected = false;
  let byUser = false;
  let reason: string | undefined;

  const onConnect = () => {
    if (disposed) return;
    connected = true;
    events.onConnected();
    rfb.focus();
  };
  const onSecurityFailure = (e: Event) => {
    const detail = (e as CustomEvent<{ status?: number; reason?: string }>).detail;
    reason = detail?.reason || reason;
  };
  const onCredentialsRequired = () => {
    // The server authenticates to the display itself; a prompt here means it
    // could not, and there is no credential the user could type.
    reason = "The VM display asked for credentials the server could not supply.";
    try {
      rfb.disconnect();
    } catch {
      /* already closing */
    }
  };
  const onDisconnect = (e: Event) => {
    if (disposed) return;
    const clean = Boolean((e as CustomEvent<{ clean?: boolean }>).detail?.clean);
    events.onEnded(describeRfbEnd({ wasConnected: connected, clean, reason, byUser }));
  };

  rfb.addEventListener("connect", onConnect);
  rfb.addEventListener("securityfailure", onSecurityFailure);
  rfb.addEventListener("credentialsrequired", onCredentialsRequired);
  rfb.addEventListener("disconnect", onDisconnect);

  return {
    disconnect() {
      if (disposed) return;
      disposed = true;
      byUser = true;
      rfb.removeEventListener("connect", onConnect);
      rfb.removeEventListener("securityfailure", onSecurityFailure);
      rfb.removeEventListener("credentialsrequired", onCredentialsRequired);
      rfb.removeEventListener("disconnect", onDisconnect);
      try {
        rfb.disconnect();
      } catch {
        /* never connected or already closed */
      }
    },
    sendCtrlAltDel() {
      if (connected && !disposed) rfb.sendCtrlAltDel();
    },
    sendClipboard(text: string) {
      if (connected && !disposed) rfb.clipboardPasteFrom(text);
    },
    setFit(next: boolean) {
      if (!disposed) rfb.scaleViewport = next;
    },
    focus() {
      if (!disposed) rfb.focus();
    },
  };
}
