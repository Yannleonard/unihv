// ui/src/lib/vmForms.ts
//
// Pure form / list rules of the hypervisor pages (migration, replication,
// networks, create wizard, bulk actions, clusters). Each rule mirrors what the
// backend really accepts or sends, so the UI neither offers a request that is
// always rejected nor shows a value the server never produced.
//
// No React and no network here: everything is unit-tested in vmForms.test.ts.

import { isRealTime } from "./vmNames";

/* ============================ VM lookup by id ============================ */

export interface VMIdentity {
  id: string;
  name: string;
  providerId: string;
}

/**
 * Find the VM carrying `vmId` when the provider is NOT known (a V2V job reports
 * only VM ids). Returns the VM only when exactly one inventory VM has that id —
 * an ambiguous or unknown id resolves to undefined and the caller shows the id.
 */
export function resolveVmById<T extends VMIdentity>(vms: readonly T[] | undefined, vmId: string | undefined): T | undefined {
  if (!vmId) return undefined;
  const hits = (vms ?? []).filter((v) => v.id === vmId);
  return hits.length === 1 ? hits[0] : undefined;
}

/* ============================ V2V jobs ============================ */

/** Newest first by startedAt (the server lists jobs in map order, i.e. random). */
export function sortJobsNewestFirst<T extends { id: string; startedAt?: string }>(jobs: readonly T[] | undefined): T[] {
  const ts = (j: T) => (isRealTime(j.startedAt) ? Date.parse(j.startedAt as string) : 0);
  return [...(jobs ?? [])].sort((a, b) => ts(b) - ts(a) || b.id.localeCompare(a.id, undefined, { numeric: true }));
}

/* ============================ numbers ============================ */

/**
 * Parse a whole number >= 0 typed in a form field. "" and anything that is not a
 * non-negative integer yield undefined (0 is a valid value, unlike `Number(s) || d`).
 */
export function parseNonNegativeInt(s: string): number | undefined {
  const t = s.trim();
  if (!/^\d+$/.test(t)) return undefined;
  const n = Number(t);
  return Number.isSafeInteger(n) ? n : undefined;
}

/* ============================ replication RPO ============================ */

export interface RpoInput {
  intervalSeconds: number;
  /** Persisted last sync (unix seconds), 0 / undefined when never synced. */
  lastSyncAt?: number;
  state?: { lastSyncAt?: string; measuredRpoSeconds?: number };
}

export type RpoView =
  | { kind: "never"; targetSeconds: number }
  // A sync is recorded but the engine holds no live measurement for it.
  | { kind: "unmeasured"; targetSeconds: number }
  | { kind: "measured"; targetSeconds: number; measuredSeconds: number; breach: boolean };

/**
 * Measured vs. target RPO of a replication policy. The engine reports a
 * never-synced policy with the ZERO time (not null) and measuredRpoSeconds 0, so
 * the measurement only counts when its lastSyncAt is a real instant.
 */
export function replicationRpo(p: RpoInput): RpoView {
  const targetSeconds = p.intervalSeconds;
  const st = p.state;
  if (st && isRealTime(st.lastSyncAt) && typeof st.measuredRpoSeconds === "number") {
    const measuredSeconds = st.measuredRpoSeconds;
    return { kind: "measured", targetSeconds, measuredSeconds, breach: targetSeconds > 0 && measuredSeconds > targetSeconds };
  }
  if (p.lastSyncAt && p.lastSyncAt > 0) return { kind: "unmeasured", targetSeconds };
  return { kind: "never", targetSeconds };
}

/* ============================ virtual-network form ============================ */

export type FieldRule = "required" | "optional" | "hidden";

export interface NetworkFormRules {
  bridge: FieldRule;
  vlan: FieldRule;
  cidr: FieldRule;
  /** Extra constraint to state next to the bridge field ("" when none). */
  bridgeHint: string;
  vlanHint: string;
  cidrHint: string;
  /** Pattern the network name must match on this hypervisor (undefined = any non-empty). */
  namePattern?: RegExp;
  nameHint: string;
}

const isKvm = (kind: string | undefined) => ["kvm", "libvirt"].includes((kind ?? "").toLowerCase());
const isHyperV = (kind: string | undefined) => (kind ?? "").toLowerCase() === "hyperv";

/** Same character set as the KVM provider's name check. */
const KVM_NAME = /^[A-Za-z0-9_.:+-]+$/;

/**
 * Which fields a "create virtual network" request needs for a hypervisor kind +
 * network type.
 *
 * KVM (libvirt): a `bridge` or `vlan` network attaches to an EXISTING host bridge
 * (required) and takes no CIDR; a `vlan` network also needs a tag 1–4094 and is
 * created as an Open vSwitch port, so the bridge must be an OVS bridge. `nat` /
 * `isolated` are managed networks with an optional IPv4 CIDR.
 * Hyper-V: an internal / private switch takes a name only.
 * Other kinds: the generic vocabulary (bridge optional, VLAN tag required for vlan).
 */
export function networkFormRules(kind: string | undefined, type: string): NetworkFormRules {
  const t = type.toLowerCase();
  if (isHyperV(kind)) {
    return { bridge: "hidden", vlan: "hidden", cidr: "hidden", bridgeHint: "", vlanHint: "", cidrHint: "", nameHint: "" };
  }
  if (isKvm(kind)) {
    const base = {
      namePattern: KVM_NAME,
      nameHint: "Letters, digits and _ . : + - only.",
    };
    if (t === "bridge") {
      return {
        ...base,
        bridge: "required",
        vlan: "hidden",
        cidr: "hidden",
        bridgeHint: "Name of an existing bridge interface on the hypervisor host. It is not created for you.",
        vlanHint: "",
        cidrHint: "",
      };
    }
    if (t === "vlan") {
      return {
        ...base,
        bridge: "required",
        vlan: "required",
        cidr: "hidden",
        bridgeHint: "Name of an existing Open vSwitch bridge on the hypervisor host. VLAN tagging is done by Open vSwitch.",
        vlanHint: "802.1Q tag, 1–4094.",
        cidrHint: "",
      };
    }
    return {
      ...base,
      bridge: "hidden",
      vlan: "hidden",
      cidr: "optional",
      bridgeHint: "",
      vlanHint: "",
      cidrHint:
        t === "nat"
          ? "IPv4 subnet of the network, /30 or larger. Left blank, a 192.168.x.0/24 subnet is derived from the name."
          : "IPv4 subnet of the network, /30 or larger. Left blank, the network has no managed addressing.",
    };
  }
  return {
    bridge: t === "bridge" ? "optional" : "hidden",
    vlan: t === "vlan" ? "required" : "hidden",
    cidr: t === "nat" || t === "isolated" ? "optional" : "hidden",
    bridgeHint: "Host bridge interface to attach to.",
    vlanHint: "802.1Q tag, 1–4094.",
    cidrHint: "Subnet of the network.",
    nameHint: "",
  };
}

export interface NetworkFormValues {
  name: string;
  type: string;
  bridge: string;
  vlan: string;
  cidr: string;
}

export interface NetworkFormErrors {
  name?: string;
  bridge?: string;
  vlan?: string;
  cidr?: string;
}

/** IPv4 CIDR with a prefix the backend accepts for a managed network (<= /30). */
function validIPv4Cidr(s: string): boolean {
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\/(\d{1,2})$/.exec(s);
  if (!m) return false;
  if ([m[1], m[2], m[3], m[4]].some((o) => Number(o) > 255)) return false;
  return Number(m[5]) <= 30;
}

/** Field errors of the create-network form ({} when it can be submitted). */
export function validateNetworkForm(kind: string | undefined, v: NetworkFormValues): NetworkFormErrors {
  const rules = networkFormRules(kind, v.type);
  const errors: NetworkFormErrors = {};
  const name = v.name.trim();
  if (!name) errors.name = "Enter a name.";
  else if (rules.namePattern && !rules.namePattern.test(name)) errors.name = rules.nameHint;

  if (rules.bridge === "required" && !v.bridge.trim()) errors.bridge = "Enter the host bridge to attach to.";

  if (rules.vlan === "required") {
    const n = parseNonNegativeInt(v.vlan);
    if (n === undefined || n < 1 || n > 4094) errors.vlan = "Enter a VLAN tag from 1 to 4094.";
  }

  if (rules.cidr !== "hidden" && v.cidr.trim() && isKvm(kind) && !validIPv4Cidr(v.cidr.trim())) {
    errors.cidr = "Enter an IPv4 subnet such as 10.0.0.0/24 (/30 or larger).";
  }
  return errors;
}

/** The request body of the create-network form: only the fields its rules use. */
export function networkCreateBody(
  kind: string | undefined,
  v: NetworkFormValues,
): { name: string; type: string; bridge?: string; vlan?: number; cidr?: string } {
  const rules = networkFormRules(kind, v.type);
  return {
    name: v.name.trim(),
    type: v.type,
    bridge: rules.bridge !== "hidden" && v.bridge.trim() ? v.bridge.trim() : undefined,
    vlan: rules.vlan !== "hidden" ? parseNonNegativeInt(v.vlan) : undefined,
    cidr: rules.cidr !== "hidden" && v.cidr.trim() ? v.cidr.trim() : undefined,
  };
}

/* ============================ create wizard: vCPUs ============================ */

/**
 * The vCPU count to send with a VM spec. With an explicit topology it MUST equal
 * sockets × cores × threads (Hyper-V rejects a mismatch, Xen would silently use
 * the flat count). Returns undefined when the inputs are not positive integers.
 */
export function effectiveVcpus(
  topology: boolean,
  flat: number,
  sockets: number,
  cores: number,
  threads: number,
): number | undefined {
  const pos = (n: number) => Number.isInteger(n) && n > 0;
  if (!topology) return pos(flat) ? flat : undefined;
  return pos(sockets) && pos(cores) && pos(threads) ? sockets * cores * threads : undefined;
}

/* ============================ bulk actions ============================ */

/**
 * Split bulk candidates into the VMs to act on and the protected ones that are
 * left out. Protected VMs are never stopped or deleted in bulk.
 */
export function splitProtected<T extends { protected?: boolean }>(vms: readonly T[]): { eligible: T[]; skipped: T[] } {
  const eligible: T[] = [];
  const skipped: T[] = [];
  for (const v of vms) (v.protected ? skipped : eligible).push(v);
  return { eligible, skipped };
}

/* ============================ cluster nodes ============================ */

export type NodeTone = "ok" | "warn" | "down" | "unknown";

/** Tone of a cluster node state. The server sends up | down | maintenance | degraded | unknown. */
export function nodeTone(state: string | undefined): NodeTone {
  switch ((state ?? "").toLowerCase()) {
    case "up":
      return "ok";
    case "maintenance":
    case "degraded":
      return "warn";
    case "down":
      return "down";
    default:
      return "unknown";
  }
}

/* ============================ storage backends ============================ */

/** Backend types realized as a libvirt storage pool on a KVM host. */
export function isLibvirtPoolBackend(type: string): boolean {
  return type === "nfs" || type === "iscsi" || type === "smb";
}

/**
 * Why a storage backend cannot hold VM backups ("" when it can). iSCSI exposes a
 * raw block device, which the backup engine cannot write files to.
 */
export function backupBackendBlock(type: string): string {
  return type === "iscsi" ? "iSCSI targets cannot store backups" : "";
}
