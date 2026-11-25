// ui/src/components/StateBadge.tsx
import type { WorkloadState } from "../lib/types";
import { StatusDot } from "./StatusDot";

const LABEL: Record<WorkloadState, string> = {
  running: "Running",
  stopped: "Stopped",
  paused: "Paused",
  restarting: "Restarting",
  pending: "Pending",
  unknown: "Unknown",
};

const TINT: Record<WorkloadState, { bg: string; fg: string }> = {
  running: { bg: "var(--success-bg)", fg: "var(--state-running)" },
  stopped: { bg: "var(--neutral-bg)", fg: "var(--text-secondary)" },
  paused: { bg: "var(--warning-bg)", fg: "var(--state-paused)" },
  restarting: { bg: "var(--accent-soft)", fg: "var(--accent-text)" },
  pending: { bg: "var(--pending-bg)", fg: "var(--state-pending)" },
  unknown: { bg: "var(--neutral-bg)", fg: "var(--text-secondary)" },
};

interface Props {
  state: WorkloadState;
  /** show the engine-native raw string as the badge tooltip */
  raw?: string;
}

/** A pill rendering a normalized WorkloadState with the matching token color. */
export function StateBadge({ state, raw }: Props) {
  const tint = TINT[state] ?? TINT.unknown;
  return (
    <span
      className="pill"
      style={{ background: tint.bg, color: tint.fg, borderColor: "transparent" }}
      title={raw || LABEL[state]}
    >
      <StatusDot state={state} pulse={state === "restarting"} />
      {LABEL[state] ?? state}
    </span>
  );
}
