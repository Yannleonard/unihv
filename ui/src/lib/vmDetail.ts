// ui/src/lib/vmDetail.ts
// Pure presentation logic for the VM detail page and the VM action forms: what
// is a real guest OS, how a NIC is named, which labels are user labels vs
// hypervisor settings, which resource-control fields a hypervisor supports, and
// how the guest-agent / metrics "not available" answers read.

import type { GuestInfo, VMDisk, VMMetricsResponse, VMPowerOp } from "./types";

/* ============================ guest OS ============================ */

// Values some hypervisors put in the "guest OS" slot that are the VIRTUALIZATION
// TYPE (libvirt <os><type>, Xen domain type), not an operating system.
const VIRT_TYPES = new Set(["hvm", "pv", "pvh", "pvhvm", "pv-in-pvh", "xen", "exe", "uml"]);

/** The guest OS to display: the agent-reported one, else the VM record's — but
 *  never a virtualization type such as "hvm". "" when no real OS is known. */
export function guestOsLabel(agentOs: string | undefined | null, recordOs: string | undefined | null): string {
  for (const raw of [agentOs, recordOs]) {
    const v = (raw ?? "").trim();
    if (v && !VIRT_TYPES.has(v.toLowerCase())) return v;
  }
  return "";
}

/* ============================ devices ============================ */

/** Display name of the n-th (0-based) virtual NIC. The id (often
 *  "<vm-uuid>-nic0") is kept as a tooltip by the caller. */
export function nicDisplayName(index: number): string {
  return `Network adapter ${index + 1}`;
}

/** Total PROVISIONED size of the disks, in bytes. This is capacity, not usage:
 *  the API does not report per-disk allocation, so no usage figure is derived. */
export function provisionedBytes(disks: readonly Pick<VMDisk, "capacityGb">[] | undefined | null): number {
  let total = 0;
  for (const d of disks ?? []) {
    if (Number.isFinite(d.capacityGb) && d.capacityGb > 0) total += d.capacityGb * 1024 ** 3;
  }
  return total;
}

/* ============================ labels ============================ */

// Label namespaces written by UniHV / the hypervisor drivers (settings surfaced as
// labels), as opposed to labels a user put on the VM.
const INTERNAL_PREFIXES = ["unihv.", "hyperv.", "xen.", "kvm.", "libvirt.", "vmware.", "esxi."];

const SETTING_NAMES: Record<string, string> = {
  "unihv.cpu.model": "CPU model",
  "unihv.pool": "Resource pool",
  "unihv.template": "Template",
  "unihv.res.cpu.shares": "CPU shares",
  "unihv.res.cpu.reservationMhz": "CPU reservation (MHz)",
  "unihv.res.cpu.limitMhz": "CPU limit (MHz)",
  "unihv.res.cpu.capPercent": "CPU cap (%)",
  "unihv.res.mem.shares": "Memory shares",
  "unihv.res.mem.reservationMb": "Memory reservation (MB)",
  "unihv.res.mem.limitMb": "Memory limit (MB)",
  "hyperv.cpu.weight": "CPU weight",
  "hyperv.cpu.reservationPercent": "CPU reservation (%)",
  "hyperv.cpu.limitPercent": "CPU limit (%)",
  "hyperv.memory.minMb": "Minimum memory (MB)",
  "hyperv.memory.maxMb": "Maximum memory (MB)",
  "hyperv.memory.priority": "Memory priority",
};

const QOS_NAMES: Record<string, string> = {
  totalIops: "total IOPS",
  readIops: "read IOPS",
  writeIops: "write IOPS",
  totalBps: "total bytes/s",
  readBps: "read bytes/s",
  writeBps: "write bytes/s",
};

export interface LabelEntry {
  key: string;
  value: string;
  /** Readable name for a known setting; the raw key otherwise. */
  name: string;
}

export function isInternalLabel(key: string): boolean {
  const k = key.toLowerCase();
  return INTERNAL_PREFIXES.some((p) => k.startsWith(p));
}

/** Readable name of a hypervisor-setting label (the key itself when unknown). */
export function settingName(key: string): string {
  const known = SETTING_NAMES[key];
  if (known) return known;
  // unihv.qos.<disk>.<metric>
  const m = /^unihv\.qos\.(.+)\.([A-Za-z]+)$/.exec(key);
  if (m && QOS_NAMES[m[2]!]) return `Disk ${m[1]} — ${QOS_NAMES[m[2]!]}`;
  return key;
}

/** Split a VM's labels into the user's own labels and hypervisor settings that
 *  are merely surfaced as labels (both sorted by key). */
export function splitLabels(labels: Record<string, string> | undefined | null): {
  user: LabelEntry[];
  settings: LabelEntry[];
} {
  const user: LabelEntry[] = [];
  const settings: LabelEntry[] = [];
  for (const key of Object.keys(labels ?? {}).sort()) {
    const value = String((labels as Record<string, string>)[key] ?? "");
    if (isInternalLabel(key)) settings.push({ key, value, name: settingName(key) });
    else user.push({ key, value, name: key });
  }
  return { user, settings };
}

/* ============================ resource control ============================ */

export type ResourceField =
  | "cpuShares"
  | "cpuReservationMhz"
  | "cpuLimitMhz"
  | "memoryShares"
  | "memoryReservationMb"
  | "memoryLimitMb";

const ALL_RESOURCE_FIELDS: ResourceField[] = [
  "cpuShares",
  "cpuReservationMhz",
  "cpuLimitMhz",
  "memoryShares",
  "memoryReservationMb",
  "memoryLimitMb",
];

/** Resource-control fields a hypervisor kind accepts. Xen has no CPU reservation
 *  and no memory shares (the server answers 405 for them), so they are not
 *  offered there. */
export function resourceFieldsForKind(kind: string | undefined | null): ResourceField[] {
  if ((kind ?? "").toLowerCase() === "xen") {
    return ALL_RESOURCE_FIELDS.filter((f) => f !== "cpuReservationMhz" && f !== "memoryShares");
  }
  return ALL_RESOURCE_FIELDS;
}

/** Whether the user may choose the on-disk format when creating a volume. On Xen
 *  the storage repository decides it, so the selector is hidden and no format is
 *  sent. */
export function volumeFormatSelectable(kind: string | undefined | null): boolean {
  return (kind ?? "").toLowerCase() !== "xen";
}

/* ============================ guest agent / metrics ============================ */

export interface GuestStatus {
  tone: "success" | "neutral";
  label: string;
  /** Why there is no guest data ("" when connected). */
  hint: string;
}

/** How the guest-agent answer reads. The endpoint always answers 200:
 *  available:false → guest information does not exist right now (reason given);
 *  agentConnected:false → supported but no agent answered (note may say why). */
export function guestStatus(guest: GuestInfo | undefined | null): GuestStatus {
  if (!guest) return { tone: "neutral", label: "Unknown", hint: "" };
  if (guest.available === false) {
    return {
      tone: "neutral",
      label: "Not available",
      hint: (guest.unavailableReason ?? "").trim() || "Guest information is not available for this VM.",
    };
  }
  if (!guest.agentConnected) {
    return {
      tone: "neutral",
      label: "Not connected",
      hint: (guest.note ?? "").trim() || "The guest agent did not answer.",
    };
  }
  return { tone: "success", label: "Connected", hint: "" };
}

/** Why a VM has no metrics, or "" when samples can be expected. Never an error:
 *  the endpoint answers 200 with available:false + a reason. */
export function metricsUnavailableReason(m: VMMetricsResponse | undefined | null): string {
  if (!m || m.available !== false) return "";
  return (m.unavailableReason ?? "").trim() || "This hypervisor cannot report metrics for this VM right now.";
}

/* ============================ power ============================ */

const POWER_VERB: Record<string, string> = {
  start: "Power on",
  stop: "Shut down",
  reset: "Reset",
  suspend: "Suspend",
  resume: "Resume",
  poweroff: "Power off",
};

/** Human verb of a power operation ("Shut down", "Power off"…). */
export function powerVerb(op: VMPowerOp): string {
  return POWER_VERB[op] ?? op;
}
