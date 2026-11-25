// ui/src/lib/console.ts
//
// Pure helpers of the VM console panel: which transport to use, the WebSocket
// URLs, and the texts shown when a console cannot be opened or ends. No DOM
// rendering and no RFB/Guacamole library is imported here, so this file is unit
// tested on its own (console.test.ts).
//
// Two console transports exist on the server:
//
//   rfb        GET /api/v1/vm/providers/{pid}/vms/{vm}/console/rfb   (WebSocket)
//              binary frames carrying the VM display's raw RFB (VNC) stream; the
//              browser runs an RFB client (noVNC). No guacd needed. KVM, Xen.
//   guacamole  GET /api/v1/vm/providers/{pid}/vms/{vm}/console/ws    (WebSocket)
//              the Guacamole protocol relayed to guacd (VNC or RDP). Needed for
//              Hyper-V, whose console is RDP.
//
// GET /api/v1/vm/console/status?providerId={pid} says which one applies.

import { API_BASE, encodePathSegment } from "./api";

/** Body of GET /vm/console/status?providerId=. */
export interface ConsoleStatus {
  /** guacd is configured AND reachable. */
  available?: boolean;
  /** guacd is configured (UNIHV_GUACD_ADDR). */
  configured?: boolean;
  /** Why guacd is not available. */
  reason?: string;
  /** How this provider's console is opened (absent on servers without the native console). */
  transport?: "rfb" | "guacamole" | "none";
  /** Why transport is "none". */
  message?: string;
}

export type ConsoleMode = "rfb" | "guacamole";

export type ConsoleDecision =
  | { kind: "open"; mode: ConsoleMode }
  | { kind: "unavailable"; message: string };

const NO_CONSOLE = "The console is not available for this virtual machine.";

/** Decide how to open the console from the server's status answer. */
export function decideConsole(status: ConsoleStatus | null | undefined): ConsoleDecision {
  if (!status) {
    return { kind: "unavailable", message: "The console status could not be read from the server." };
  }
  switch (status.transport) {
    case "rfb":
      return { kind: "open", mode: "rfb" };
    case "guacamole":
      return { kind: "open", mode: "guacamole" };
    case "none":
      return { kind: "unavailable", message: status.message || status.reason || NO_CONSOLE };
    default:
      // A server that predates the native console only has the guacd path.
      if (status.available) return { kind: "open", mode: "guacamole" };
      return { kind: "unavailable", message: status.reason || NO_CONSOLE };
  }
}

/** Location parts needed to build a same-origin WebSocket URL. */
export interface WsLocation {
  protocol: string;
  host: string;
}

function wsBase(loc: WsLocation, pid: string, vmId: string): string {
  const proto = loc.protocol === "https:" ? "wss" : "ws";
  return (
    `${proto}://${loc.host}${API_BASE}/vm/providers/${encodePathSegment(pid)}` +
    `/vms/${encodePathSegment(vmId)}/console`
  );
}

/** URL of the native (RFB) console WebSocket. */
export function rfbConsoleUrl(loc: WsLocation, pid: string, vmId: string): string {
  return `${wsBase(loc, pid, vmId)}/rfb`;
}

/**
 * URL of the guacd console WebSocket, WITHOUT a query string: guacamole-common-js
 * appends "?<connect string>" itself (see guacConnectString).
 */
export function guacConsoleUrl(loc: WsLocation, pid: string, vmId: string): string {
  return `${wsBase(loc, pid, vmId)}/ws`;
}

/** The query guacamole-common-js appends: the initial display size. */
export function guacConnectString(width: number, height: number): string {
  return `w=${Math.round(width)}&h=${Math.round(height)}&dpi=96`;
}

/** URL of the console status read for one provider. */
export function consoleStatusUrl(pid: string): string {
  return `${API_BASE}/vm/console/status?providerId=${encodeURIComponent(pid)}`;
}

/** How an RFB session ended, as reported by the RFB client. */
export interface RfbEnd {
  /** The session had reached the connected state. */
  wasConnected: boolean;
  /** The socket was closed in an orderly way. */
  clean: boolean;
  /** Reason sent by the server inside the RFB handshake, if any. */
  reason?: string;
  /** The user asked for the disconnection. */
  byUser?: boolean;
}

export interface ConsoleEndText {
  phase: "error" | "disconnected";
  message: string;
}

/**
 * Text for the end of an RFB session. The server reports why a console cannot
 * be opened inside the RFB handshake (VM stopped, display unreachable, ...) and
 * that reason is shown verbatim. A socket that never got that far was refused
 * at the HTTP upgrade, whose body a browser cannot read.
 */
export function describeRfbEnd(end: RfbEnd): ConsoleEndText {
  if (end.byUser) return { phase: "disconnected", message: "Console disconnected." };
  const reason = (end.reason || "").trim();
  if (reason) return { phase: "error", message: reason };
  if (!end.wasConnected) {
    return {
      phase: "error",
      message:
        "The console connection was refused. Your session may have expired, or you may lack the " +
        "permission to open this console (vm.console).",
    };
  }
  if (!end.clean) return { phase: "error", message: "The console connection was lost." };
  return {
    phase: "disconnected",
    message:
      "The console was closed by the server (the VM stopped, or the session reached its idle or time limit).",
  };
}

/** A running console session, whatever its transport (see rfbConsole / guacConsole). */
export interface ConsoleSession {
  /** Close the session (no event is reported afterwards). */
  disconnect(): void;
  /** Send Ctrl+Alt+Del to the guest. */
  sendCtrlAltDel(): void;
  /** Put text on the guest clipboard; absent when the transport cannot. */
  sendClipboard?(text: string): void;
  /** true = scale the remote screen to fit the panel, false = 1:1 pixels. */
  setFit(fit: boolean): void;
  /** Give keyboard focus to the remote screen. */
  focus(): void;
}

/** What a console session reports back to the panel. */
export interface ConsoleEvents {
  onConnected(): void;
  onEnded(end: ConsoleEndText): void;
}
