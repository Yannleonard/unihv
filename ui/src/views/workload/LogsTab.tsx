// ui/src/views/workload/LogsTab.tsx
//
// Logs tab: opens a WS `logs` subscription (follow), demuxed into the LogViewer.
// The subscription itself delivers the backlog: the server starts every logs
// stream with the last BACKLOG_LINES lines and then follows. So there is no
// separate REST tail — fetching one as well showed every recent line twice.
// (Asking the WS for tail=0 is not an option: the server reads 0 as "all".)
// Multiple logs subs are allowed (scoped to open views); the sub closes on
// unmount.

import { useEffect, useRef, useState } from "react";
import { subscribeLogs } from "../../lib/ws";
import { LogViewer, type LogLine } from "../../components/LogViewer";
import { toastError } from "../../lib/toast";
import type { WsRefKind } from "../../lib/types";

interface Props {
  hostId: string;
  workloadId: string;
  refKind: WsRefKind;
  // K8s multi-container pods: selectable container names (spec.containers[].name).
  // Empty for Docker/Swarm and single-container pods — the picker is then hidden
  // and the provider's default/first container is streamed.
  containers: string[];
}

const MAX_LINES = 5000;
// Backlog replayed by the server at the start of each logs subscription.
const BACKLOG_LINES = 200;

export function LogsTab({ hostId, workloadId, refKind, containers }: Props) {
  const [lines, setLines] = useState<LogLine[]>([]);
  const [follow, setFollow] = useState(true);
  const [connected, setConnected] = useState(false);
  const [error, setError] = useState("");
  // The server closed the stream (container exited/removed, or after an error).
  const [ended, setEnded] = useState(false);
  const [containerIdx, setContainerIdx] = useState(0);
  const seqRef = useRef(0);

  // Only K8s pods with >1 container expose a picker; otherwise stream the default.
  const showContainerPicker = refKind === "pod" && containers.length > 1;
  const container = showContainerPicker ? (containers[containerIdx] ?? "") : "";

  const append = (incoming: LogLine[]) => {
    setLines((prev) => {
      const next = prev.concat(incoming);
      return next.length > MAX_LINES ? next.slice(next.length - MAX_LINES) : next;
    });
  };

  // Backlog + live follow via WS. Every (re)subscription — first open, a
  // container switch, or a reconnect after the socket dropped — is acknowledged
  // and then replays the backlog, so the buffer restarts on each ack instead of
  // accumulating a second copy of the same lines.
  useEffect(() => {
    setError("");
    setConnected(false);
    setEnded(false);
    setLines([]);
    seqRef.current = 0;
    const sub = subscribeLogs(
      hostId,
      { kind: refKind, id: workloadId },
      {
        onAck: () => {
          setLines([]);
          seqRef.current = 0;
          setError("");
          setEnded(false);
          setConnected(true);
        },
        onData: (payload) => {
          append([{ seq: ++seqRef.current, stream: payload.stream, line: payload.line }]);
        },
        onError: (err) => {
          setError(err.message || err.code);
          setConnected(false);
          if (err.code === "forbidden" || err.code === "unsupported") {
            toastError("Logs", new Error(err.message || err.code));
          }
        },
        onEnd: () => {
          setConnected(false);
          setEnded(true);
        },
      },
      container ? { tail: BACKLOG_LINES, container } : { tail: BACKLOG_LINES },
    );
    return () => sub.close();
  }, [hostId, workloadId, refKind, container]);

  return (
    <div className="col" style={{ gap: "var(--sp-3)" }}>
      {showContainerPicker ? (
        <div className="row-wrap" style={{ gap: "var(--sp-2)" }}>
          <span className="text-sm muted">Container</span>
          <select
            className="select"
            style={{ width: 180 }}
            value={containerIdx}
            onChange={(e) => setContainerIdx(Number(e.target.value))}
          >
            {containers.map((name, i) => (
              <option key={name} value={i}>
                {name}
              </option>
            ))}
          </select>
        </div>
      ) : null}
      {error ? (
        <div className="banner danger">
          Log stream error: {error}
        </div>
      ) : null}
      <LogViewer
        lines={lines}
        follow={follow}
        onToggleFollow={setFollow}
        onClear={() => setLines([])}
        status={connected ? "streaming" : error ? "error" : ended ? "stream ended" : "connecting…"}
      />
    </div>
  );
}
