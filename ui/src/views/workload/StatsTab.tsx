// ui/src/views/workload/StatsTab.tsx
//
// Stats tab: opens EXACTLY ONE live WS `stats` subscription. The server enforces
// the one-live-stats-per-session rule — when another stats sub opens elsewhere,
// this one receives error{superseded}+end and we surface a quiet notice rather
// than crashing. Switching workloads relies on server superseded handling.
//
// k8s workloads never reach this tab (CapStats unset → tab hidden upstream).
//
// Network and block I/O arrive as CUMULATIVE byte counters (since the container
// started), not as rates, and the payload carries no sample timestamp. The tab
// therefore shows the total as sent, plus a rate it derives itself: the counter
// delta over the time between frames as received here, averaged over a short
// window (counterRate in lib/containers.ts). No rate is shown until two frames
// have arrived, or across a counter reset.

import { useEffect, useRef, useState } from "react";
import { subscribeStats } from "../../lib/ws";
import { StatsChart } from "../../components/StatsChart";
import { formatBytes, formatPct, formatRate } from "../../lib/format";
import { counterRate, pushSample, type CounterSample } from "../../lib/containers";
import type { WsRefKind, WsStatsPayload } from "../../lib/types";

interface Props {
  hostId: string;
  workloadId: string;
  refKind: WsRefKind;
}

const WINDOW = 60; // samples retained (~1/sec → 60s)
// Frames used for the I/O rate average (the server emits about one per second).
const RATE_WINDOW = 6;

type IoKey = "netRx" | "netTx" | "blkRead" | "blkWrite";
type IoSamples = Record<IoKey, CounterSample[]>;
const IO_KEYS: IoKey[] = ["netRx", "netTx", "blkRead", "blkWrite"];
const EMPTY_IO: IoSamples = { netRx: [], netTx: [], blkRead: [], blkWrite: [] };

export function StatsTab({ hostId, workloadId, refKind }: Props) {
  const [cpu, setCpu] = useState<number[]>([]);
  const [mem, setMem] = useState<number[]>([]);
  const [latest, setLatest] = useState<WsStatsPayload | null>(null);
  const [io, setIo] = useState<IoSamples>(EMPTY_IO);
  const [status, setStatus] = useState<"connecting" | "live" | "superseded" | "error" | "ended">(
    "connecting",
  );
  const [errMsg, setErrMsg] = useState("");
  const supersededRef = useRef(false);

  useEffect(() => {
    supersededRef.current = false;
    setStatus("connecting");
    setErrMsg("");
    setCpu([]);
    setMem([]);
    setLatest(null);
    setIo(EMPTY_IO);

    const sub = subscribeStats(
      hostId,
      { kind: refKind, id: workloadId },
      {
        onAck: () => {
          // A (re)subscription starts a new series: never bridge a rate across
          // the gap of a dropped connection.
          setIo(EMPTY_IO);
          setStatus("live");
        },
        onData: (p) => {
          const t = performance.now();
          setLatest(p);
          setIo((prev) => {
            const next = { ...prev };
            for (const k of IO_KEYS) next[k] = pushSample(prev[k], { t, value: p[k] }, RATE_WINDOW);
            return next;
          });
          setCpu((prev) => trim([...prev, p.cpuPct]));
          setMem((prev) => trim([...prev, p.memPct]));
        },
        onError: (err) => {
          if (err.code === "superseded") {
            supersededRef.current = true;
            setStatus("superseded");
          } else {
            setStatus("error");
            setErrMsg(err.message || err.code);
          }
        },
        onEnd: () => {
          if (!supersededRef.current) setStatus((s) => (s === "error" ? s : "ended"));
        },
      },
    );
    return () => sub.close();
  }, [hostId, workloadId, refKind]);

  return (
    <div className="col" style={{ gap: "var(--sp-4)" }}>
      {status === "superseded" ? (
        <div className="banner warning">
          Live stats were taken over by another workload (one live stream per session). Reopen this tab to
          resume here.
        </div>
      ) : null}
      {status === "error" ? <div className="banner danger">Stats stream error: {errMsg}</div> : null}

      <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(280px, 1fr))", gap: "var(--sp-4)" }}>
        <div className="card card-pad">
          <StatsChart
            data={cpu}
            color="var(--accent)"
            max={undefined}
            label="CPU"
            valueLabel={latest ? formatPct(latest.cpuPct) : "—"}
          />
        </div>
        <div className="card card-pad">
          <StatsChart
            data={mem}
            color="var(--success)"
            max={100}
            label="Memory"
            valueLabel={latest ? formatPct(latest.memPct) : "—"}
          />
        </div>
      </div>

      <div className="card card-pad">
        <div className="kv-grid">
          <Metric label="CPU" value={latest ? formatPct(latest.cpuPct) : "—"} />
          <Metric
            label="Memory"
            value={latest ? `${formatBytes(latest.memUsed)} / ${formatBytes(latest.memLimit)}` : "—"}
          />
          <IoMetric label="Net RX" total={latest?.netRx} samples={io.netRx} />
          <IoMetric label="Net TX" total={latest?.netTx} samples={io.netTx} />
          <IoMetric label="Block read" total={latest?.blkRead} samples={io.blkRead} />
          <IoMetric label="Block write" total={latest?.blkWrite} samples={io.blkWrite} />
        </div>
      </div>

      <div className="text-xs muted">
        Status:{" "}
        <span style={{ color: status === "live" ? "var(--success)" : "var(--text-secondary)" }}>{status}</span>{" "}
        · one live stats stream per session (server-enforced). Network and block figures are totals since
        the container started; the rate is averaged over the last few seconds.
      </div>
    </div>
  );
}

function Metric({ label, value, sub }: { label: string; value: string; sub?: string }) {
  return (
    <div className="col" style={{ gap: 2 }}>
      <span className="text-xs muted">{label}</span>
      <span className="mono" style={{ fontWeight: 600 }}>
        {value}
      </span>
      {sub ? <span className="text-xs muted mono">{sub}</span> : null}
    </div>
  );
}

/** A cumulative byte counter: the total as sent by the server, and the rate
 *  derived from the recent frames ("—" until one can be computed). */
function IoMetric({ label, total, samples }: { label: string; total: number | undefined; samples: CounterSample[] }) {
  if (total === undefined) return <Metric label={label} value="—" />;
  const rate = counterRate(samples);
  return (
    <Metric
      label={`${label} (total)`}
      value={formatBytes(total)}
      sub={rate === null ? "rate: —" : `rate: ${formatRate(Math.round(rate))}`}
    />
  );
}

function trim(arr: number[]): number[] {
  return arr.length > WINDOW ? arr.slice(arr.length - WINDOW) : arr;
}
