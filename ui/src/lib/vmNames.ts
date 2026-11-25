// ui/src/lib/vmNames.ts
//
// Pure helpers for the hypervisor / VM pages: human names for raw identifiers
// (provider UUIDs, Xen "OpaqueRef:…" host/cluster/storage/network refs), the
// per-hypervisor create-form rules, error text extraction, and the inventory
// merge that keeps one unreachable provider from blanking the others.
//
// No React and no network here, so everything is unit-testable (vmNames.test.ts).

import { ApiError } from "./api";
import type {
  HvConn,
  Inventory,
  VMCluster,
  VMHost,
  VMNetwork,
  VMProvider,
  VMStorage,
  VMTask,
} from "./types";

/* ============================ hypervisor kinds ============================ */

const KIND_LABEL: Record<string, string> = {
  kvm: "KVM",
  libvirt: "KVM",
  xen: "Xen",
  hyperv: "Hyper-V",
  vmware: "VMware",
  vsphere: "VMware",
  esxi: "VMware",
  proxmox: "Proxmox",
};

/** Display label for a hypervisor kind token ("hyperv" -> "Hyper-V"). */
export function kindLabel(kind: string | undefined): string {
  if (!kind) return "Hypervisor";
  return KIND_LABEL[kind.toLowerCase()] ?? kind.charAt(0).toUpperCase() + kind.slice(1);
}

/* ============================ provider names ============================ */

export interface ProviderNames {
  /** Connection display name, falling back to the id only when nothing is known. */
  name: (id: string | undefined) => string;
  /** "name (Kind)" — for selects and sentences. */
  label: (id: string | undefined) => string;
  kind: (id: string | undefined) => string | undefined;
}

/**
 * Build provider id -> name lookups. The name comes from GET /vm/providers
 * (`name`, may be empty for built-in providers), else from the hypervisor
 * connection with the same id (GET /vm/connections), else the id itself.
 * `extraKinds` supplies a kind for providers known only through their objects.
 */
export function buildProviderNames(
  providers: VMProvider[] | undefined,
  connections: HvConn[] | undefined,
  extraKinds?: Map<string, string>,
): ProviderNames {
  const names = new Map<string, string>();
  const kinds = new Map<string, string>();
  for (const c of connections ?? []) {
    if (c.name?.trim()) names.set(c.id, c.name.trim());
    if (c.kind) kinds.set(c.id, c.kind);
  }
  for (const p of providers ?? []) {
    if (p.name?.trim()) names.set(p.id, p.name.trim());
    if (p.kind) kinds.set(p.id, p.kind);
  }
  const kind = (id: string | undefined) => (id ? kinds.get(id) ?? extraKinds?.get(id) : undefined);
  const name = (id: string | undefined) => (id ? names.get(id) ?? id : "—");
  const label = (id: string | undefined) => {
    if (!id) return "—";
    const k = kind(id);
    return k ? `${name(id)} (${kindLabel(k)})` : name(id);
  };
  return { name, label, kind };
}

/* ====================== host / cluster / pool / network names ====================== */

export interface ObjectNames {
  host: (providerId: string | undefined, id: string | undefined) => string;
  cluster: (providerId: string | undefined, id: string | undefined) => string;
  storage: (providerId: string | undefined, id: string | undefined) => string;
  network: (providerId: string | undefined, id: string | undefined) => string;
  vm: (providerId: string | undefined, id: string | undefined) => string;
}

const key = (pid: string | undefined, id: string) => `${pid ?? ""}\u0000${id}`;

/** A cluster's display name; an unnamed pool (Xen) is described by its member hosts. */
export function clusterDisplayName(c: VMCluster, hostName: (id: string) => string): string {
  if (c.name?.trim()) return c.name.trim();
  const members = (c.hostIds ?? []).map(hostName).filter((n) => n && !isOpaqueId(n));
  if (members.length === 1) return `Pool of ${members[0]}`;
  if (members.length > 1) return `Pool of ${members[0]} +${members.length - 1}`;
  return c.id;
}

/** True for identifiers that mean nothing to a person (Xen refs, UUIDs). */
export function isOpaqueId(s: string): boolean {
  return /^OpaqueRef:/i.test(s) || /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(s);
}

/**
 * Resolve host / cluster / storage / network ids to their names, per provider.
 * An id that is not in the lists is returned unchanged (never invented). Pools
 * and networks are also matched by name because some hypervisors (libvirt) report
 * a disk's pool / a NIC's network by name rather than by id.
 */
export function buildObjectNames(src: {
  hosts?: VMHost[];
  clusters?: VMCluster[];
  storage?: VMStorage[];
  networks?: VMNetwork[];
  vms?: { id: string; name: string; providerId: string }[];
}): ObjectNames {
  const hosts = new Map<string, string>();
  for (const h of src.hosts ?? []) if (h.name?.trim()) hosts.set(key(h.providerId, h.id), h.name.trim());
  const host = (pid: string | undefined, id: string | undefined) => (id ? hosts.get(key(pid, id)) ?? id : "—");

  const clusters = new Map<string, string>();
  for (const c of src.clusters ?? []) {
    clusters.set(key(c.providerId, c.id), clusterDisplayName(c, (hid) => host(c.providerId, hid)));
  }
  const pools = new Map<string, string>();
  for (const s of src.storage ?? []) if (s.name?.trim()) pools.set(key(s.providerId, s.id), s.name.trim());
  const nets = new Map<string, string>();
  for (const n of src.networks ?? []) if (n.name?.trim()) nets.set(key(n.providerId, n.id), n.name.trim());

  const vms = new Map<string, string>();
  for (const v of src.vms ?? []) if (v.name?.trim()) vms.set(key(v.providerId, v.id), v.name.trim());

  return {
    host,
    vm: (pid, id) => (id ? vms.get(key(pid, id)) ?? id : "—"),
    cluster: (pid, id) => (id ? clusters.get(key(pid, id)) ?? id : "—"),
    storage: (pid, id) => (id ? pools.get(key(pid, id)) ?? id : "—"),
    network: (pid, id) => (id ? nets.get(key(pid, id)) ?? id : "—"),
  };
}

/* ============================ create-form rules ============================ */

/**
 * Disk formats a hypervisor kind can create. An empty list means the format is
 * not a user choice on that hypervisor (the field is hidden and nothing is sent).
 */
export function diskFormatsForKind(kind: string | undefined): string[] {
  switch ((kind ?? "").toLowerCase()) {
    case "kvm":
    case "libvirt":
      return ["qcow2", "raw"];
    case "hyperv":
      return ["vhdx", "vhd"];
    case "xen":
      return ["vhd", "raw"];
    case "vmware":
    case "vsphere":
    case "esxi":
      return ["vmdk"];
    default:
      return [];
  }
}

/** Keep `current` when valid for the kind, else the kind's first format ("" if none). */
export function coerceDiskFormat(kind: string | undefined, current: string): string {
  const formats = diskFormatsForKind(kind);
  if (formats.length === 0) return "";
  return formats.includes(current) ? current : formats[0]!;
}

/**
 * Virtual NIC models a hypervisor kind lets the user pick (first = default). An
 * empty list means the adapter type is fixed by the hypervisor: the field is
 * hidden and no model is sent (Hyper-V rejects e.g. "virtio").
 */
export function nicModelsForKind(kind: string | undefined): { value: string; label: string }[] {
  switch ((kind ?? "").toLowerCase()) {
    case "kvm":
    case "libvirt":
      return [
        { value: "virtio", label: "virtio (paravirtual, fastest)" },
        { value: "e1000", label: "e1000" },
        { value: "rtl8139", label: "rtl8139" },
      ];
    case "vmware":
    case "vsphere":
    case "esxi":
      return [
        { value: "vmxnet3", label: "vmxnet3 (paravirtual, fastest)" },
        { value: "e1000e", label: "e1000e" },
        { value: "e1000", label: "e1000" },
      ];
    default:
      return [];
  }
}

/**
 * Virtual-network types a hypervisor kind can create (first = default). Hyper-V
 * only creates internal / private switches from here; the others use the
 * bridge / NAT / VLAN / isolated vocabulary.
 */
export function networkTypesForKind(kind: string | undefined): { value: string; label: string }[] {
  if ((kind ?? "").toLowerCase() === "hyperv") {
    return [
      { value: "internal", label: "Internal (host + guests)" },
      { value: "private", label: "Private (guests only)" },
    ];
  }
  return [
    { value: "bridge", label: "Bridge" },
    { value: "nat", label: "NAT" },
    { value: "vlan", label: "VLAN" },
    { value: "isolated", label: "Isolated" },
  ];
}

/** What the create wizard may offer for a hypervisor kind (mirrors backend rejections). */
export interface CreateFeatures {
  tpm: boolean; // emulated TPM 2.0
  cloudInit: boolean; // NoCloud seed
  sysprep: boolean; // autounattend seed
  cpuModel: boolean; // named CPU model
}

export function createFeaturesForKind(kind: string | undefined): CreateFeatures {
  const kvm = ["kvm", "libvirt"].includes((kind ?? "").toLowerCase());
  return { tpm: kvm, cloudInit: kvm, sysprep: kvm, cpuModel: kvm };
}

/** A pool a new disk can actually be written to: accessible, with free space, not ISO/removable media. */
export function isUsableDiskPool(p: VMStorage): boolean {
  if (p.accessible === false) return false;
  if (["iso", "udev"].includes((p.type ?? "").toLowerCase())) return false;
  // freeGb undefined = the hypervisor does not report it; do not exclude on a guess.
  return p.freeGb === undefined || p.freeGb > 0;
}

/**
 * Default pool for a new disk: the usable pool with the most free space, so a
 * 0-byte "Removable storage" entry is never preselected. Returns "" when no pool
 * is usable (the caller then shows that instead of silently picking a full one).
 */
export function pickDefaultPool(pools: VMStorage[]): string {
  const usable = pools.filter(isUsableDiskPool);
  if (usable.length === 0) return "";
  return usable.reduce((best, p) => ((p.freeGb ?? 0) > (best.freeGb ?? 0) ? p : best)).id;
}

/* ====================== cross-hypervisor transfer roles ====================== */

/**
 * Whether a provider can play a role in a disk transfer (V2V migration,
 * replication, backup / restore). Mirrors the backend pre-checks: the SOURCE must
 * advertise "export"; the TARGET must advertise "create_vm" and "disk_import".
 * Returns "" when eligible, else the reason to show next to the disabled option.
 */
export function transferRoleBlock(caps: readonly string[] | undefined, role: "source" | "target" | "any"): string {
  if (role === "any") return "";
  const has = (c: string) => !!caps && caps.includes(c);
  if (role === "source") return has("export") ? "" : "cannot export disks";
  if (!has("create_vm")) return "cannot create VMs";
  if (!has("disk_import")) return "cannot receive disks";
  return "";
}

/* ============================ errors & tasks ============================ */

export interface ErrorText {
  message: string;
  requestId?: string;
  status?: number;
}

/** Extract the user-facing text of any thrown value (server message + requestId when present). */
export function describeError(err: unknown): ErrorText {
  if (err instanceof ApiError) {
    return {
      message: err.message || err.code || `HTTP ${err.status}`,
      requestId: err.requestId || undefined,
      status: err.status || undefined,
    };
  }
  if (err instanceof Error) return { message: err.message || err.name };
  return { message: typeof err === "string" && err ? err : "Unknown error" };
}

/** One-line form of describeError: "message (HTTP 422 · request abc123)". */
export function errorLine(err: unknown): string {
  const e = describeError(err);
  const parts: string[] = [];
  if (e.status) parts.push(`HTTP ${e.status}`);
  if (e.requestId) parts.push(`request ${e.requestId}`);
  return parts.length ? `${e.message} (${parts.join(" · ")})` : e.message;
}

/**
 * The failure text of a hypervisor task returned by a mutation, or "" when it did
 * not fail. A 2xx response can still carry a failed/cancelled task, which must
 * never be reported as a success.
 */
export function taskFailure(task: VMTask | void | null | undefined): string {
  if (!task || typeof task !== "object") return "";
  const state = (task.state ?? "").toLowerCase();
  if (state === "failed" || state === "error" || state === "cancelled") {
    return task.error || task.message || `The hypervisor task ${state}.`;
  }
  return task.error ?? "";
}

/* ============================ inventory merge ============================ */

/** VM provider ids listed as degraded ("container-host:…" entries are not VM providers). */
export function degradedProviderIds(inv: { degraded?: readonly unknown[] | null } | undefined): string[] {
  const out: string[] = [];
  for (const d of inv?.degraded ?? []) {
    // The backend sends "hypervisor:<providerId>" / "container-host:<hostId>".
    // A bare id or an {id} object is tolerated.
    const raw = typeof d === "string" ? d : (d as { id?: unknown } | null)?.id;
    if (typeof raw !== "string" || !raw || raw.startsWith("container-host:")) continue;
    out.push(raw.startsWith("hypervisor:") ? raw.slice("hypervisor:".length) : raw);
  }
  return out;
}

/**
 * Carry a degraded provider's last-known objects into a new snapshot. The backend
 * drops whatever read failed for a degraded provider, which made its VMs appear
 * and vanish between polls. For each degraded provider, any object list that came
 * back empty is filled from the previous snapshot and the provider is recorded in
 * `staleProviders` so the UI can say the rows are last-known, not live. Providers
 * that answered normally are always taken from `next` as-is.
 */
export function mergeInventory(prev: Inventory | undefined, next: Inventory): Inventory {
  const degraded = degradedProviderIds(next);
  // The backend omits `degraded` when empty; normalize so readers get an array.
  if (!prev || degraded.length === 0) return { ...next, degraded: next.degraded ?? [], staleProviders: [] };

  const stale: string[] = [];
  const carry = <T extends { providerId: string }>(cur: T[] | undefined, old: T[] | undefined, pid: string): T[] => {
    const list = cur ?? [];
    if (list.some((x) => x.providerId === pid)) return list;
    const kept = (old ?? []).filter((x) => x.providerId === pid);
    if (kept.length === 0) return list;
    if (!stale.includes(pid)) stale.push(pid);
    return [...list, ...kept];
  };

  const out: Inventory = { ...next };
  for (const pid of degraded) {
    out.vms = carry(out.vms, prev.vms, pid);
    out.hosts = carry(out.hosts, prev.hosts, pid);
    out.clusters = carry(out.clusters, prev.clusters, pid);
    out.storage = carry(out.storage, prev.storage, pid);
    out.networks = carry(out.networks, prev.networks, pid);
  }
  out.staleProviders = stale;
  return out;
}

/* ============================ timestamps ============================ */

/**
 * Whether a timestamp is a real instant. Hypervisors that do not record a
 * creation time send the zero value ("0001-01-01T00:00:00Z" / 0), which must be
 * shown as unknown rather than as "2000 years ago".
 */
export function isRealTime(input: string | number | undefined | null): boolean {
  if (input === undefined || input === null || input === "") return false;
  const ms = typeof input === "number" ? input * 1000 : Date.parse(input);
  return Number.isFinite(ms) && ms > 0;
}
