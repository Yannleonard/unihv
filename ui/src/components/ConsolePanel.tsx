// ui/src/components/ConsolePanel.tsx
//
// INTEGRATED interactive graphical console — a real, live screen of the VM.
//
// Two transports, chosen by the server (GET /vm/console/status?providerId=):
//
//   native ("rfb")   noVNC over the console/rfb WebSocket: the server bridges the
//                    socket straight to the VM's VNC display (KVM, Xen). No guacd.
//   guacd            guacamole-common-js over the console/ws WebSocket, relayed
//                    to guacd, which speaks VNC/RDP. Used when the hypervisor's
//                    console is RDP (Hyper-V).
//
// When neither can work the server's explanation is shown (for instance: the
// Hyper-V console needs the guacd proxy, which is not configured).
//
// This component is mounted ONLY when the Console tab is active (see
// VirtualMachineDetail), so no socket opens in the background. It tears the
// session down on unmount.

import { useCallback, useEffect, useRef, useState } from "react";
import { ActionButton } from "./ActionButton";
import { IconRefresh, IconAlert } from "./icons";
import {
  consoleStatusUrl,
  decideConsole,
  guacConsoleUrl,
  rfbConsoleUrl,
  type ConsoleEvents,
  type ConsoleMode,
  type ConsoleSession,
  type ConsoleStatus,
} from "../lib/console";

interface Props {
  pid: string;
  vmId: string;
}

type Phase = "connecting" | "connected" | "disconnected" | "error";

// Read how this provider's console is opened. Any failure to read it is an
// error shown to the user: a console is never opened on a guess.
async function fetchConsoleStatus(pid: string, signal: AbortSignal): Promise<ConsoleStatus> {
  const res = await fetch(consoleStatusUrl(pid), {
    credentials: "include",
    cache: "no-store",
    headers: { Accept: "application/json" },
    signal,
  });
  if (!res.ok) {
    let message = `The console status could not be read (HTTP ${res.status}).`;
    try {
      const body = (await res.json()) as { error?: { message?: string }; message?: string };
      message = body?.error?.message || body?.message || message;
    } catch {
      /* keep the generic message */
    }
    throw new Error(message);
  }
  return (await res.json()) as ConsoleStatus;
}

export function ConsolePanel({ pid, vmId }: Props) {
  const containerRef = useRef<HTMLDivElement>(null);
  const displayHostRef = useRef<HTMLDivElement>(null);
  const sessionRef = useRef<ConsoleSession | null>(null);
  const fitRef = useRef(true);

  const [phase, setPhase] = useState<Phase>("connecting");
  const [message, setMessage] = useState<string>("");
  const [mode, setMode] = useState<ConsoleMode | null>(null);
  const [fullscreen, setFullscreen] = useState(false);
  const [fit, setFit] = useState(true);
  const [notice, setNotice] = useState<string>("");
  // Bumping this re-runs the connect effect (Reconnect button).
  const [attempt, setAttempt] = useState(0);

  const reconnect = useCallback(() => {
    setMessage("");
    setNotice("");
    setPhase("connecting");
    setAttempt((n) => n + 1);
  }, []);

  const disconnect = useCallback(() => {
    sessionRef.current?.disconnect();
    sessionRef.current = null;
    setMessage("Console disconnected.");
    setPhase("disconnected");
  }, []);

  useEffect(() => {
    const host = displayHostRef.current;
    if (!host) return;

    let cancelled = false;
    const abort = new AbortController();
    setPhase("connecting");
    setMessage("");
    setMode(null);

    const events: ConsoleEvents = {
      onConnected: () => {
        if (cancelled) return;
        setPhase("connected");
      },
      onEnded: (end) => {
        if (cancelled) return;
        sessionRef.current = null;
        setMessage(end.message);
        setPhase(end.phase);
      },
    };
    const fail = (err: unknown, fallback: string) => {
      if (cancelled || (err as DOMException)?.name === "AbortError") return;
      setMessage(err instanceof Error && err.message ? err.message : fallback);
      setPhase("error");
    };

    (async () => {
      let decision;
      try {
        decision = decideConsole(await fetchConsoleStatus(pid, abort.signal));
      } catch (err) {
        fail(err, "The console status could not be read from the server.");
        return;
      }
      if (cancelled) return;
      if (decision.kind === "unavailable") {
        setMessage(decision.message);
        setPhase("error");
        return;
      }
      setMode(decision.mode);
      try {
        let session: ConsoleSession;
        if (decision.mode === "rfb") {
          // Loaded on demand: noVNC is only downloaded when a console is opened.
          const { startRfbConsole } = await import("../lib/rfbConsole");
          if (cancelled) return;
          session = startRfbConsole(host, rfbConsoleUrl(window.location, pid, vmId), fitRef.current, events);
        } else {
          const { startGuacConsole } = await import("../lib/guacConsole");
          if (cancelled) return;
          session = startGuacConsole(host, guacConsoleUrl(window.location, pid, vmId), fitRef.current, events);
        }
        sessionRef.current = session;
      } catch (err) {
        fail(err, "Failed to open the console.");
      }
    })();

    return () => {
      cancelled = true;
      abort.abort();
      sessionRef.current?.disconnect();
      sessionRef.current = null;
    };
    // pid/vmId define the target; attempt forces a manual reconnect.
  }, [pid, vmId, attempt]);

  const toggleFit = useCallback(() => {
    setFit((f) => {
      const next = !f;
      fitRef.current = next;
      sessionRef.current?.setFit(next);
      return next;
    });
  }, []);

  const sendCtrlAltDel = useCallback(() => {
    sessionRef.current?.sendCtrlAltDel();
    sessionRef.current?.focus();
  }, []);

  // Put the local clipboard text on the guest clipboard; the user then pastes
  // inside the guest. Reading the clipboard needs a secure context + permission.
  const sendClipboard = useCallback(async () => {
    const session = sessionRef.current;
    if (!session?.sendClipboard) return;
    setNotice("");
    try {
      if (!navigator.clipboard?.readText) {
        throw new Error("no clipboard access");
      }
      const text = await navigator.clipboard.readText();
      if (!text) {
        setNotice("The clipboard holds no text.");
        return;
      }
      session.sendClipboard(text);
      setNotice("Clipboard text sent to the VM: paste it inside the guest.");
    } catch {
      setNotice("The browser did not allow reading the clipboard (it needs HTTPS or localhost, and your permission).");
    }
    session.focus();
  }, []);

  const connected = phase === "connected";
  const canSendClipboard = connected && mode === "rfb";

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
            role="status"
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
          {mode ? (
            <span className="text-xs muted" title="How this console reaches the VM display">
              {mode === "rfb" ? "VNC (direct)" : "via guacd"}
            </span>
          ) : null}
        </span>
        <div className="row" style={{ gap: "var(--sp-2)", flexWrap: "wrap" }}>
          <ActionButton
            size="sm"
            variant="ghost"
            onClick={sendCtrlAltDel}
            disabled={!connected}
            tooltip={connected ? "Send Ctrl+Alt+Del to the VM" : "Available once the console is connected"}
          >
            Ctrl+Alt+Del
          </ActionButton>
          {mode === "rfb" ? (
            <ActionButton
              size="sm"
              variant="ghost"
              onClick={sendClipboard}
              disabled={!canSendClipboard}
              tooltip={
                canSendClipboard
                  ? "Send your clipboard text to the VM clipboard"
                  : "Available once the console is connected"
              }
            >
              Send clipboard
            </ActionButton>
          ) : null}
          <ActionButton
            size="sm"
            variant="ghost"
            onClick={toggleFit}
            tooltip={fit ? "Show the VM screen at its real size" : "Scale the VM screen to fit the window"}
          >
            {fit ? "Actual size" : "Fit to window"}
          </ActionButton>
          <ActionButton
            size="sm"
            variant="ghost"
            onClick={() => setFullscreen((f) => !f)}
            tooltip={fullscreen ? "Exit fullscreen" : "Fullscreen"}
          >
            {fullscreen ? "Exit fullscreen" : "Fullscreen"}
          </ActionButton>
          {connected ? (
            <ActionButton size="sm" variant="ghost" onClick={disconnect} tooltip="Close the console session">
              Disconnect
            </ActionButton>
          ) : (
            <ActionButton size="sm" variant="ghost" onClick={reconnect} tooltip="Reconnect">
              <IconRefresh size={14} />
              Reconnect
            </ActionButton>
          )}
        </div>
      </div>

      {notice ? (
        <div className="text-xs muted" role="status" style={{ padding: "var(--sp-2) var(--sp-4)" }}>
          {notice}
        </div>
      ) : null}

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
          {/* The remote screen (noVNC canvas / Guacamole display) is mounted here. */}
          <div
            ref={displayHostRef}
            tabIndex={0}
            style={
              mode === "rfb"
                ? // noVNC sizes and centres its own screen inside the target.
                  { position: "absolute", inset: 0, outline: "none", overflow: "hidden" }
                : {
                    position: "absolute",
                    inset: 0,
                    display: "flex",
                    alignItems: "center",
                    justifyContent: "center",
                    outline: "none",
                    cursor: connected ? "none" : "default",
                    overflow: fit ? "hidden" : "auto",
                  }
            }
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

          {!connected ? (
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
                  <span
                    className="row"
                    role="alert"
                    style={{ gap: "var(--sp-2)", color: "var(--danger, #E5484D)", maxWidth: 720 }}
                  >
                    <IconAlert size={16} />
                    <span className="text-sm">{message || "Console connection failed."}</span>
                  </span>
                  <ActionButton size="sm" variant="primary" onClick={reconnect}>
                    <IconRefresh size={14} />
                    Reconnect
                  </ActionButton>
                </>
              ) : (
                <>
                  <span className="text-sm muted">{message || "Console disconnected."}</span>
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
