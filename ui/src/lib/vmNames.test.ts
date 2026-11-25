// ui/src/lib/vmNames.test.ts
import { describe, it, expect } from "vitest";
import { ApiError, encodePathSegment } from "./api";
import {
  buildObjectNames,
  buildProviderNames,
  clusterDisplayName,
  coerceDiskFormat,
  createFeaturesForKind,
  degradedProviderIds,
  describeError,
  diskFormatsForKind,
  errorLine,
  isRealTime,
  isUsableDiskPool,
  kindLabel,
  mergeInventory,
  networkTypesForKind,
  nicModelsForKind,
  pickDefaultPool,
  taskFailure,
  transferRoleBlock,
} from "./vmNames";
import type { HvConn, Inventory, VM, VMCluster, VMHost, VMProvider, VMStorage } from "./types";

const KVM = "833790c4-ead9-4046-96e0-915936d31826";
const XEN = "472ed0b2-7745-4225-a0c6-5aa165d7857e";
const XEN_HOST = "OpaqueRef:9a30f7b6-3933-6b57-972a-3727c9032a36";
const XEN_POOL = "OpaqueRef:5d473297-e47b-0330-b688-d89387000a0b";

const conn = (id: string, name: string, kind: HvConn["kind"]): HvConn => ({
  id,
  name,
  kind,
  registered: true,
  endpoint: "",
  username: "",
  hasSecret: false,
  insecureTls: false,
  enabled: true,
  status: "connected",
  createdAt: 0,
});

describe("provider names", () => {
  const providers: VMProvider[] = [
    { id: KVM, kind: "kvm", capabilities: [] },
    { id: XEN, name: "unihv-xcp1", kind: "xen", capabilities: [] },
  ];

  it("prefers the provider's own name", () => {
    const n = buildProviderNames(providers, [conn(XEN, "stale-name", "xen")]);
    expect(n.name(XEN)).toBe("unihv-xcp1");
    expect(n.label(XEN)).toBe("unihv-xcp1 (Xen)");
  });

  it("falls back to the connection with the same id when the provider has no name", () => {
    const n = buildProviderNames(providers, [conn(KVM, "unihv-kvm1", "kvm")]);
    expect(n.name(KVM)).toBe("unihv-kvm1");
    expect(n.label(KVM)).toBe("unihv-kvm1 (KVM)");
  });

  it("falls back to the id only when nothing is known", () => {
    const n = buildProviderNames([{ id: KVM, kind: "kvm", capabilities: [] }], []);
    expect(n.name(KVM)).toBe(KVM);
    expect(n.name("ghost")).toBe("ghost");
    expect(n.label("ghost")).toBe("ghost");
    expect(n.name(undefined)).toBe("—");
  });

  it("treats a blank name as absent and uses extra kinds for object-only providers", () => {
    const n = buildProviderNames([{ id: KVM, name: "  ", kind: "", capabilities: [] }], undefined, new Map([[KVM, "kvm"]]));
    expect(n.name(KVM)).toBe(KVM);
    expect(n.kind(KVM)).toBe("kvm");
  });

  it("labels hypervisor kinds", () => {
    expect(kindLabel("hyperv")).toBe("Hyper-V");
    expect(kindLabel("kvm")).toBe("KVM");
    expect(kindLabel("somethingelse")).toBe("Somethingelse");
    expect(kindLabel(undefined)).toBe("Hypervisor");
  });
});

describe("host / cluster / storage / network names", () => {
  const hosts: VMHost[] = [
    { id: XEN_HOST, name: "unihv-xcp1", providerId: XEN },
    { id: "unihv-kvm1", name: "unihv-kvm1", providerId: KVM },
  ];
  const clusters: VMCluster[] = [
    { id: XEN_POOL, name: "", providerId: XEN, hostIds: [XEN_HOST] },
    { id: "kvm-logical-cluster", name: "kvm-unihv-kvm1", providerId: KVM, hostIds: ["unihv-kvm1"] },
  ];
  const names = buildObjectNames({
    hosts,
    clusters,
    storage: [{ id: "OpaqueRef:sr1", name: "Local storage", providerId: XEN }],
    networks: [{ id: "OpaqueRef:net1", name: "Pool-wide network 0", providerId: XEN }],
    vms: [{ id: "OpaqueRef:vm1", name: "demo-xen", providerId: XEN }],
  });

  it("resolves a Xen OpaqueRef host to its name", () => {
    expect(names.host(XEN, XEN_HOST)).toBe("unihv-xcp1");
  });

  it("names an unnamed Xen pool after its member host instead of the OpaqueRef", () => {
    expect(names.cluster(XEN, XEN_POOL)).toBe("Pool of unihv-xcp1");
    expect(names.cluster(KVM, "kvm-logical-cluster")).toBe("kvm-unihv-kvm1");
  });

  it("resolves pools, networks and VMs", () => {
    expect(names.storage(XEN, "OpaqueRef:sr1")).toBe("Local storage");
    expect(names.network(XEN, "OpaqueRef:net1")).toBe("Pool-wide network 0");
    expect(names.vm(XEN, "OpaqueRef:vm1")).toBe("demo-xen");
  });

  it("returns the id unchanged when unknown, and never resolves across providers", () => {
    expect(names.host(XEN, "OpaqueRef:unknown")).toBe("OpaqueRef:unknown");
    expect(names.host(KVM, XEN_HOST)).toBe(XEN_HOST);
    expect(names.storage(KVM, "default")).toBe("default");
    expect(names.host(XEN, undefined)).toBe("—");
  });

  it("falls back to the cluster id when an unnamed cluster has no resolvable host", () => {
    const c: VMCluster = { id: XEN_POOL, name: "", providerId: XEN, hostIds: ["OpaqueRef:zzz"] };
    expect(clusterDisplayName(c, (id) => id)).toBe(XEN_POOL);
    const two: VMCluster = { id: "c", name: "", providerId: XEN, hostIds: ["a", "b", "c"] };
    expect(clusterDisplayName(two, (id) => `host-${id}`)).toBe("Pool of host-a +2");
  });
});

describe("per-hypervisor form rules", () => {
  it("restricts disk formats to what each kind can create", () => {
    expect(diskFormatsForKind("kvm")).toEqual(["qcow2", "raw"]);
    expect(diskFormatsForKind("hyperv")).toEqual(["vhdx", "vhd"]);
    expect(diskFormatsForKind("xen")).toEqual(["vhd", "raw"]);
    expect(diskFormatsForKind("vmware")).toEqual(["vmdk"]);
    expect(diskFormatsForKind("mystery")).toEqual([]);
    expect(diskFormatsForKind(undefined)).toEqual([]);
  });

  it("coerces an invalid format to the kind's default and keeps a valid one", () => {
    expect(coerceDiskFormat("hyperv", "qcow2")).toBe("vhdx");
    expect(coerceDiskFormat("kvm", "raw")).toBe("raw");
    expect(coerceDiskFormat("xen", "vmdk")).toBe("vhd");
    expect(coerceDiskFormat(undefined, "qcow2")).toBe("");
  });

  it("offers TPM / cloud-init / sysprep / CPU model on KVM only", () => {
    expect(createFeaturesForKind("kvm")).toEqual({ tpm: true, cloudInit: true, sysprep: true, cpuModel: true });
    for (const k of ["xen", "hyperv", "vmware", undefined]) {
      expect(createFeaturesForKind(k)).toEqual({ tpm: false, cloudInit: false, sysprep: false, cpuModel: false });
    }
  });

  it("offers NIC models and network types per kind", () => {
    expect(nicModelsForKind("kvm").map((m) => m.value)).toEqual(["virtio", "e1000", "rtl8139"]);
    expect(nicModelsForKind("hyperv")).toEqual([]);
    expect(nicModelsForKind("xen")).toEqual([]);
    expect(networkTypesForKind("hyperv").map((t) => t.value)).toEqual(["internal", "private"]);
    expect(networkTypesForKind("kvm").map((t) => t.value)).toEqual(["bridge", "nat", "vlan", "isolated"]);
  });

  it("gates transfer roles on the capabilities the backend checks", () => {
    expect(transferRoleBlock(["export"], "source")).toBe("");
    expect(transferRoleBlock([], "source")).not.toBe("");
    expect(transferRoleBlock(["create_vm", "disk_import"], "target")).toBe("");
    expect(transferRoleBlock(["create_vm"], "target")).toBe("cannot receive disks");
    expect(transferRoleBlock(["disk_import"], "target")).toBe("cannot create VMs");
    expect(transferRoleBlock(undefined, "any")).toBe("");
  });
});

describe("default storage pool", () => {
  const pool = (id: string, freeGb: number | undefined, extra: Partial<VMStorage> = {}): VMStorage => ({
    id,
    name: id,
    providerId: XEN,
    freeGb,
    ...extra,
  });
  // The Xen pool list as reported by the live host (first entry has 0 B free).
  const xenPools = [
    pool("removable", 0, { type: "udev", capacityGb: 0 }),
    pool("dvd", 0, { type: "udev" }),
    pool("tools", 0, { type: "iso" }),
    pool("local", 8.25, { type: "ext" }),
  ];

  it("skips pools with no free space", () => {
    expect(pickDefaultPool(xenPools)).toBe("local");
  });

  it("picks the pool with the most free space", () => {
    expect(pickDefaultPool([pool("a", 5), pool("b", 50), pool("c", 20)])).toBe("b");
  });

  it("returns no default when no pool is usable", () => {
    expect(pickDefaultPool([pool("a", 0), pool("b", 3, { accessible: false })])).toBe("");
    expect(pickDefaultPool([])).toBe("");
  });

  it("does not exclude a pool whose free space is simply not reported", () => {
    expect(isUsableDiskPool(pool("a", undefined))).toBe(true);
    expect(pickDefaultPool([pool("a", undefined)])).toBe("a");
  });

  it("never treats ISO / removable media as a disk target, even with free space", () => {
    expect(isUsableDiskPool(pool("iso", 10, { type: "iso" }))).toBe(false);
  });
});

describe("error extraction", () => {
  it("returns the server message, status and requestId of an ApiError", () => {
    const err = new ApiError(422, "validation_failed", "Invalid specification for this hypervisor.", "req-123");
    expect(describeError(err)).toEqual({
      message: "Invalid specification for this hypervisor.",
      requestId: "req-123",
      status: 422,
    });
    expect(errorLine(err)).toBe("Invalid specification for this hypervisor. (HTTP 422 · request req-123)");
  });

  it("omits what is absent", () => {
    const err = new ApiError(0, "network_error", "Network request failed.", "");
    expect(describeError(err)).toEqual({ message: "Network request failed.", requestId: undefined, status: undefined });
    expect(errorLine(err)).toBe("Network request failed.");
    expect(errorLine(new ApiError(500, "internal", "boom", ""))).toBe("boom (HTTP 500)");
  });

  it("handles plain errors and non-errors", () => {
    expect(describeError(new Error("nope")).message).toBe("nope");
    expect(describeError("text").message).toBe("text");
    expect(describeError(undefined).message).toBe("Unknown error");
  });

  it("detects a failed hypervisor task in a 2xx response", () => {
    expect(taskFailure({ id: "t", state: "failed", error: "disk full" })).toBe("disk full");
    expect(taskFailure({ id: "t", state: "cancelled" })).toBe("The hypervisor task cancelled.");
    expect(taskFailure({ id: "t", state: "succeeded" })).toBe("");
    expect(taskFailure({ id: "t", state: "running", message: "working" })).toBe("");
    expect(taskFailure(undefined)).toBe("");
  });
});

describe("path segment encoding", () => {
  it("keeps ':' literal so Xen OpaqueRef ids resolve", () => {
    expect(encodePathSegment("OpaqueRef:91a7f89d-9f0a")).toBe("OpaqueRef:91a7f89d-9f0a");
  });
  it("percent-encodes file-path ids (KVM volume path, Hyper-V Windows path)", () => {
    expect(encodePathSegment("/var/lib/libvirt/images/a.qcow2")).toBe("%2Fvar%2Flib%2Flibvirt%2Fimages%2Fa.qcow2");
    expect(encodePathSegment("C:\\UniHV-Lab\\x.vhdx")).toBe("C:%5CUniHV-Lab%5Cx.vhdx");
  });
  it("still encodes separators and spaces", () => {
    expect(encodePathSegment("a/b c?d#e")).toBe("a%2Fb%20c%3Fd%23e");
  });
});

describe("inventory merge (one failing provider must not blank the others)", () => {
  const vm = (id: string, providerId: string): VM => ({
    id,
    name: id,
    kind: "x",
    providerId,
    state: "running",
    vcpus: 1,
    memoryMb: 512,
    snapshotCount: 0,
    protected: false,
  });
  const inv = (vms: VM[], degraded: string[] | undefined, hosts: VMHost[] = []): Inventory =>
    ({
      vms,
      hosts,
      clusters: [],
      storage: [],
      networks: [],
      workloads: [],
      counts: {} as Inventory["counts"],
      degraded,
      generatedAt: "",
    }) as Inventory;

  it("reads provider ids from the string form and ignores container hosts", () => {
    expect(degradedProviderIds(inv([], ["container-host:local", XEN]))).toEqual([XEN]);
    expect(degradedProviderIds(inv([], undefined))).toEqual([]);
    // The wire format: "hypervisor:<providerId>" — the prefix is not part of the id.
    expect(degradedProviderIds({ degraded: [`hypervisor:${KVM}`, "container-host:local"] })).toEqual([KVM]);
    expect(degradedProviderIds({ degraded: [{ id: KVM }] })).toEqual([KVM]);
  });

  it("keeps a degraded provider's last-known VMs and flags it stale", () => {
    const prev = inv([vm("demo-kvm", KVM), vm("demo-xen", XEN)], undefined);
    const next = inv([vm("demo-kvm", KVM)], [XEN]);
    const merged = mergeInventory(prev, next);
    expect(merged.vms.map((v) => v.id).sort()).toEqual(["demo-kvm", "demo-xen"]);
    expect(merged.staleProviders).toEqual([XEN]);
  });

  it("takes healthy providers from the new snapshot as-is (a deleted VM disappears)", () => {
    const prev = inv([vm("demo-kvm", KVM), vm("old-kvm", KVM), vm("demo-xen", XEN)], undefined);
    const next = inv([vm("demo-kvm", KVM)], [XEN]);
    expect(mergeInventory(prev, next).vms.map((v) => v.id).sort()).toEqual(["demo-kvm", "demo-xen"]);
  });

  it("does not carry anything over once the provider answers again", () => {
    const prev = mergeInventory(inv([vm("demo-xen", XEN)], undefined), inv([], [XEN]));
    expect(prev.vms).toHaveLength(1);
    const healthy = mergeInventory(prev, inv([], undefined));
    expect(healthy.vms).toEqual([]);
    expect(healthy.staleProviders).toEqual([]);
    expect(healthy.degraded).toEqual([]);
  });

  it("uses the degraded provider's own rows when it returned some", () => {
    const prev = inv([vm("a", XEN), vm("b", XEN)], undefined);
    const next = inv([vm("a", XEN)], [XEN]);
    const merged = mergeInventory(prev, next);
    expect(merged.vms.map((v) => v.id)).toEqual(["a"]);
    expect(merged.staleProviders).toEqual([]);
  });

  it("has nothing to carry on the first load", () => {
    const merged = mergeInventory(undefined, inv([], [XEN]));
    expect(merged.vms).toEqual([]);
    expect(merged.staleProviders).toEqual([]);
  });
});

describe("timestamps", () => {
  it("treats the zero time as unknown", () => {
    expect(isRealTime("0001-01-01T00:00:00Z")).toBe(false);
    expect(isRealTime(0)).toBe(false);
    expect(isRealTime("")).toBe(false);
    expect(isRealTime(undefined)).toBe(false);
    expect(isRealTime("not a date")).toBe(false);
  });
  it("accepts real instants (RFC3339 or unix seconds)", () => {
    expect(isRealTime("2026-11-25T00:18:00Z")).toBe(true);
    expect(isRealTime(1795560145)).toBe(true);
  });
});
