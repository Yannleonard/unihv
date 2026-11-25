// ui/src/lib/containers.ts
//
// Pure helpers for the container views (workloads, volumes, stats, marketplace).
// Each one mirrors a server rule or derives a value from server data; none of
// them invents data. Covered by containers.test.ts.

import type { RemoteTemplate, Template } from "./types";

/* ---------------------------------------------------------------- volumes */

/**
 * Whether the server will refuse to remove this volume as the self-protected
 * data volume. Mirrors `nameLooksLikeData` in server/internal/api/volumes.go
 * exactly: the lower-cased name contains "castor-data" or equals "castor_data".
 * (The server's mountpoint check is a stub that always returns false, so the
 * mountpoint plays no part.)
 */
export function isProtectedVolumeName(name: string): boolean {
  const n = name.toLowerCase();
  return n.includes("castor-data") || n === "castor_data";
}

/* ------------------------------------------------------- remove conflicts */

/** The server's 409 message for a container that is still running
 *  (provider.MsgContainerRunning) starts with this text. */
const RUNNING_CONFLICT_RE = /\bcontainer is running\b/i;

/**
 * Whether an API error is the specific "container is running" refusal — the
 * only 409 a force-remove can resolve. Every other 409 `conflict` (generic
 * provider conflict, removal already in progress, …) and every
 * `protected_resource` 409 must be shown as-is, not turned into a force prompt.
 * The server uses the same `conflict` code for both, so the message decides.
 */
export function isContainerRunningConflict(err: {
  status?: number;
  code?: string;
  message?: string;
}): boolean {
  return err.status === 409 && err.code === "conflict" && RUNNING_CONFLICT_RE.test(err.message ?? "");
}

/* ------------------------------------------------------------------ stats */

/** One reading of a cumulative counter: `t` in milliseconds, `value` in units. */
export interface CounterSample {
  t: number;
  value: number;
}

/**
 * Average rate (units per second) of a cumulative counter between the oldest
 * and the newest sample of a window. Returns null when no rate can be stated
 * honestly: fewer than two samples, no elapsed time, non-finite input, or a
 * counter that went backwards (container restart resets the counters).
 */
export function counterRate(samples: readonly CounterSample[]): number | null {
  if (samples.length < 2) return null;
  const first = samples[0]!;
  const last = samples[samples.length - 1]!;
  const dtMs = last.t - first.t;
  const delta = last.value - first.value;
  if (!Number.isFinite(dtMs) || !Number.isFinite(delta)) return null;
  if (dtMs <= 0 || delta < 0) return null;
  // Any decrease inside the window means a reset happened part-way through.
  for (let i = 1; i < samples.length; i++) {
    if (samples[i]!.value < samples[i - 1]!.value) return null;
  }
  return delta / (dtMs / 1000);
}

/** Append a sample and keep at most `max` (the newest ones). */
export function pushSample(
  samples: readonly CounterSample[],
  sample: CounterSample,
  max: number,
): CounterSample[] {
  const next = [...samples, sample];
  return next.length > max ? next.slice(next.length - max) : next;
}

/* ------------------------------------------------------------ marketplace */

/** True for a template that comes from a remote catalog (source "remote:<name>"). */
export function isRemoteTemplate(t: Pick<Template, "source">): boolean {
  return t.source.startsWith("remote:");
}

/** The catalog name of a remote template's source tag ("remote:<name>" → name). */
export function remoteCatalogName(source: string): string {
  return source.startsWith("remote:") ? source.slice("remote:".length) : "";
}

/**
 * Convert a remote-catalog template (GET /catalogs/{id}/templates) into the
 * Marketplace card shape. Remote templates have no row id and carry their logo
 * in `logoUrl`; arrays the server may send as null are normalized to [].
 */
export function remoteToTemplate(rt: RemoteTemplate): Template {
  return {
    id: "",
    source: rt.source as Template["source"],
    name: rt.name,
    slug: rt.slug,
    category: rt.category,
    image: rt.image,
    description: rt.description,
    ports: rt.ports ?? [],
    env: (rt.env ?? []).map((e) => ({ key: e.key, value: e.value, required: !!e.required })),
    volumes: rt.volumes ?? [],
    logo: rt.logoUrl ?? "",
  };
}

/* ----------------------------------------------------------------- engine */

/**
 * The engine-state message as one complete sentence, for composing banners and
 * tooltips. The message comes from the server (or lib/engine.ts) and may be
 * empty (state unknown) or lack a final period.
 */
export function engineSentence(message: string | undefined): string {
  const m = (message ?? "").trim();
  if (m === "") return "The container engine state of this host is unknown.";
  return /[.!?…]$/.test(m) ? m : `${m}.`;
}
