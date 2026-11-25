// ui/src/lib/orchestrators.ts
// Pure helpers shared by the Swarm / Kubernetes / Helm views: which of the four
// list states to render (loading · error · stale · ready), swarm membership of a
// Docker engine, permission-aware tab selection, provider-aware write gates and
// honest rendering of values the server cannot distinguish from "unknown".

import { can, type GateResult } from "./rbac";
import type { Capability, HostSummaryEntry } from "./types";

/* ============================ list states ============================ */

/** The subset of a react-query result the views need to pick a state. */
export interface QueryLike {
  isLoading: boolean;
  isError: boolean;
  error: unknown;
  data: unknown;
}

/**
 * - "loading": first fetch in flight, nothing to show yet.
 * - "error"  : the fetch failed and there is no data to show.
 * - "stale"  : a background refetch failed but earlier data exists — show the
 *              error banner AND keep the last known rows.
 * - "ready"  : data is available (possibly empty — the table renders "no rows").
 */
export type ListPhase = "loading" | "error" | "stale" | "ready";

export function listPhase(q: QueryLike): ListPhase {
  const hasData = q.data !== undefined && q.data !== null;
  if (q.isError) return hasData ? "stale" : "error";
  if (q.isLoading) return "loading";
  return "ready";
}

/** A list payload that may arrive as JSON `null` (Go nil slice) -> always an array. */
export function rows<T>(data: readonly T[] | null | undefined): T[] {
  return Array.isArray(data) ? (data as T[]) : [];
}

/* ============================ swarm membership ============================ */

/**
 * - "active"  : `docker info` reports this engine as an active swarm node.
 * - "inactive": the engine answers but is not part of a swarm.
 * - "unknown" : the host or its engine details have not been reported (yet).
 */
export type SwarmMembership = "active" | "inactive" | "unknown";

export function swarmMembership(
  host: Pick<HostSummaryEntry, "engine"> | undefined | null,
): SwarmMembership {
  const engine = host?.engine;
  if (!engine || typeof engine.swarmActive !== "boolean") return "unknown";
  return engine.swarmActive ? "active" : "inactive";
}

export const MSG_SWARM_INACTIVE = "This Docker engine is not part of a swarm";
export const MSG_SWARM_UNKNOWN = "The swarm status of this Docker engine is not known yet";

/* ============================ write gates ============================ */

/**
 * Close a write gate when the owning provider is not registered on the server
 * (its capability list is undefined): the action cannot work, so the button is
 * disabled with an explanation instead of failing after the click.
 */
export function requireProvider(
  gate: GateResult,
  caps: Capability[] | undefined,
  providerLabel: string,
): GateResult {
  if (!caps) return { allowed: false, reason: `${providerLabel} is not available on this server` };
  return gate;
}

/** Close a gate for an extra reason (kept open/closed as-is when `blocked` is ""). */
export function blockGate(gate: GateResult, blocked: string): GateResult {
  return blocked ? { allowed: false, reason: blocked } : gate;
}

/** Gate for an action guarded by a single permission plus a registered provider. */
export function gatePermission(
  permissions: string[] | undefined,
  perm: string,
  caps: Capability[] | undefined,
  providerLabel: string,
): GateResult {
  if (!caps) return { allowed: false, reason: `${providerLabel} is not available on this server` };
  if (caps.includes("readonly")) return { allowed: false, reason: `${providerLabel} is read-only on this host` };
  if (!can(permissions, perm)) return { allowed: false, reason: `You lack the ${perm} permission` };
  return { allowed: true, reason: "" };
}

/* ============================ permission-aware tabs ============================ */

/** True when the user may read a tab (a tab with no listed permission is open). */
export function canReadTab<T extends string>(
  tab: T,
  readPerms: Record<T, string>,
  permissions: string[] | undefined,
): boolean {
  const perm = readPerms[tab];
  return !perm || can(permissions, perm);
}

/** The first tab (in display order) the user may read; the first tab when none. */
export function firstReadableTab<T extends string>(
  order: readonly T[],
  readPerms: Record<T, string>,
  permissions: string[] | undefined,
): T {
  return order.find((t) => canReadTab(t, readPerms, permissions)) ?? order[0]!;
}

/* ============================ HPA utilization ============================ */

export interface HpaCpuCell {
  /** Text for the "current" half of the cell ("42%" or "—"). */
  text: string;
  /** Whether the current utilization is a real measurement. */
  known: boolean;
  /** Tooltip explaining an unknown value ("" when known). */
  hint: string;
}

/**
 * The server sends `currentCpuPercent: 0` both for "0% used" and for "the HPA has
 * no current CPU metric" (it cannot tell them apart in its payload). A positive
 * value is always a measurement. A zero is only trusted as "0%" when
 * metrics-server is known to be serving metrics; otherwise it is shown as
 * unknown rather than as a fabricated 0%.
 */
export function hpaCurrentCpu(
  currentCpuPercent: number | null | undefined,
  metricsAvailable: boolean | undefined,
): HpaCpuCell {
  const n = typeof currentCpuPercent === "number" && Number.isFinite(currentCpuPercent) ? currentCpuPercent : 0;
  if (n > 0) return { text: `${n}%`, known: true, hint: "" };
  if (metricsAvailable === true) {
    return { text: "0%", known: true, hint: "Reported as 0% (idle, or not measured yet)." };
  }
  return {
    text: "—",
    known: false,
    hint:
      metricsAvailable === false
        ? "Current CPU utilization is unknown: metrics-server is not installed."
        : "Current CPU utilization has not been reported.",
  };
}
