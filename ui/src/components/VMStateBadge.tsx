// ui/src/components/VMStateBadge.tsx
//
// VM lifecycle state pill. Mirrors StateBadge (container) but over the VMState
// vocabulary, which adds "suspended" (a hypervisor-only state with no container
// analogue). Reuses the same .pill + StatusDot tokens so it reads identically.

import type { VMState } from "../lib/types";
import { StatusDot } from "./StatusDot";

const LABEL: Record<VMState, string> = {
  running: "Running",
  stopped: "Stopped",
  suspended: "Suspended",
  paused: "Paused",
  creating: "Creating",
  migrating: "Migrating",
  error: "Error",
  unknown: "Unknown",
};

const TINT: Record<VMState, { bg: string; fg: string }> = {
  running: { bg: "var(--success-bg)", fg: "var(--state-running)" },
  stopped: { bg: "var(--neutral-bg)", fg: "var(--text-secondary)" },
  suspended: { bg: "var(--pending-bg)", fg: "var(--state-pending)" },
  paused: { bg: "var(--warning-bg)", fg: "var(--state-paused)" },
  creating: { bg: "var(--pending-bg)", fg: "var(--state-pending)" },
  migrating: { bg: "var(--accent-soft)", fg: "var(--accent-text)" },
  error: { bg: "var(--danger-bg)", fg: "var(--danger)" },
  unknown: { bg: "var(--neutral-bg)", fg: "var(--text-secondary)" },
};

// Map a VMState onto a WorkloadState-shaped color for the dot (StatusDot only
// knows WorkloadState/HostStatus); "suspended" reuses the pending color.
const DOT_COLOR: Record<VMState, string> = {
  running: "var(--state-running)",
  stopped: "var(--state-stopped)",
  suspended: "var(--state-pending)",
  paused: "var(--state-paused)",
  creating: "var(--state-pending)",
  migrating: "var(--state-restarting)",
  error: "var(--danger)",
  unknown: "var(--state-unknown)",
};

interface Props {
  state: VMState;
  /** show the hypervisor-native raw string as the badge tooltip */
  raw?: string;
}

/** A pill rendering a normalized VMState with the matching token color. */
export function VMStateBadge({ state, raw }: Props) {
  const tint = TINT[state] ?? TINT.unknown;
  return (
    <span
      className="pill"
      style={{ background: tint.bg, color: tint.fg, borderColor: "transparent" }}
      title={raw || LABEL[state]}
    >
      <StatusDot color={DOT_COLOR[state] ?? DOT_COLOR.unknown} pulse={state === "running" || state === "creating" || state === "migrating"} />
      {LABEL[state] ?? state}
    </span>
  );
}
