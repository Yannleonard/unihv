// ui/src/lib/engine.ts
// Pure helpers describing the CONTAINER ENGINE state of a host and the
// orchestrators that are actually available. UniHV is routinely installed on a
// hypervisor-only server: "no container engine has ever answered" is then a
// normal, calm state (status "not_connected", degraded:false) and must never be
// rendered as an outage. Only "down" (the engine answered before and stopped) or
// degraded:true is a problem worth an alarm.

import type { HostSummaryEntry, ProviderInfo } from "./types";

export type EngineStateKind = "connected" | "not_connected" | "down" | "pending" | "unknown";

export type EngineTone = "success" | "neutral" | "danger" | "pending";

export interface EngineState {
  kind: EngineStateKind;
  /** The engine answers right now (container reads/writes can work). */
  connected: boolean;
  /** Short status label for a pill. */
  label: string;
  /** Explanation to show the user ("" when connected and healthy). */
  message: string;
  /** A real fault (engine lost / degraded) — worth an alarm. */
  isProblem: boolean;
  tone: EngineTone;
}

type HostLike = Pick<HostSummaryEntry, "status"> &
  Partial<Pick<HostSummaryEntry, "engineConnected" | "engineMessage" | "degraded">>;

export const MSG_NO_ENGINE =
  "No container engine (Docker) is connected on this host. Container features are unavailable; hypervisor features are not affected.";
export const MSG_ENGINE_DOWN = "The container engine stopped answering; the last known state is shown.";
export const MSG_NO_KUBERNETES =
  "No Kubernetes cluster is connected to this UniHV server. Kubernetes and Helm features are unavailable; hypervisor features are not affected.";

/** Describe a host's container engine from the GET /hosts fields. */
export function engineState(host: HostLike | undefined | null): EngineState {
  if (!host) {
    return { kind: "unknown", connected: false, label: "Unknown", message: "", isProblem: false, tone: "neutral" };
  }
  const serverMsg = (host.engineMessage ?? "").trim();
  switch (host.status) {
    case "connected":
      return {
        kind: "connected",
        connected: true,
        label: host.degraded ? "Connected · degraded" : "Connected",
        message: host.degraded ? serverMsg || MSG_ENGINE_DOWN : "",
        isProblem: !!host.degraded,
        tone: host.degraded ? "danger" : "success",
      };
    case "not_connected":
      return {
        kind: "not_connected",
        connected: false,
        label: "No container engine",
        message: serverMsg || MSG_NO_ENGINE,
        isProblem: false,
        tone: "neutral",
      };
    case "down":
      return {
        kind: "down",
        connected: false,
        label: "Engine not responding",
        message: serverMsg || MSG_ENGINE_DOWN,
        isProblem: true,
        tone: "danger",
      };
    case "pending":
      return {
        kind: "pending",
        connected: false,
        label: "Pending",
        message: serverMsg || "This host has not been contacted yet.",
        isProblem: false,
        tone: "pending",
      };
    default:
      // An unknown status string: trust the explicit flag, stay calm otherwise.
      return host.engineConnected
        ? { kind: "connected", connected: true, label: "Connected", message: "", isProblem: !!host.degraded, tone: "success" }
        : { kind: "unknown", connected: false, label: String(host.status || "Unknown"), message: serverMsg, isProblem: !!host.degraded, tone: "neutral" };
  }
}

/** Whether a host should raise an alarm (lost engine / degraded). A host that
 *  simply has no container engine is NOT an alarm. */
export function hostNeedsAttention(host: HostLike): boolean {
  return engineState(host).isProblem;
}

/** A Kubernetes provider is registered (GET /providers lists kind "kubernetes"). */
export function kubernetesAvailable(providers: readonly Pick<ProviderInfo, "kind">[] | undefined | null): boolean {
  return (providers ?? []).some((p) => p.kind === "kubernetes");
}

/* ============================ server version ============================ */

/** Footer label for the version: the server-reported one when known, else the
 *  UI build's own. Accepts "1.2.3" or "v1.2.3"; an empty / "dev"-less value falls
 *  back. A commit (when the server reports one) is appended in short form. */
export function versionLabel(server: { version?: string; commit?: string } | undefined | null, fallback: string): string {
  const raw = (server?.version ?? "").trim();
  const base = raw || fallback.trim();
  if (!base) return "";
  const v = /^v?\d/.test(base) ? `v${base.replace(/^v/, "")}` : base;
  const commit = (server?.commit ?? "").trim();
  const short = commit && commit !== "unknown" && commit !== "none" ? commit.slice(0, 7) : "";
  return short && !v.includes(short) ? `${v} (${short})` : v;
}
