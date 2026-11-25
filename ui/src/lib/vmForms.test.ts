import { describe, expect, it } from "vitest";
import {
  backupBackendBlock,
  effectiveVcpus,
  isLibvirtPoolBackend,
  networkCreateBody,
  networkFormRules,
  nodeTone,
  parseNonNegativeInt,
  replicationRpo,
  resolveVmById,
  sortJobsNewestFirst,
  splitProtected,
  validateNetworkForm,
} from "./vmForms";

const ZERO_TIME = "0001-01-01T00:00:00Z";

describe("resolveVmById", () => {
  const vms = [
    { id: "a", name: "web", providerId: "p1" },
    { id: "b", name: "db", providerId: "p1" },
    { id: "b", name: "db-copy", providerId: "p2" },
  ];
  it("resolves a unique id", () => {
    expect(resolveVmById(vms, "a")?.name).toBe("web");
  });
  it("does not guess when the id exists on two providers", () => {
    expect(resolveVmById(vms, "b")).toBeUndefined();
  });
  it("returns undefined for unknown / empty ids and a missing inventory", () => {
    expect(resolveVmById(vms, "zzz")).toBeUndefined();
    expect(resolveVmById(vms, undefined)).toBeUndefined();
    expect(resolveVmById(undefined, "a")).toBeUndefined();
  });
});

describe("sortJobsNewestFirst", () => {
  it("orders by startedAt descending and keeps the input untouched", () => {
    const jobs = [
      { id: "mig-1", startedAt: "2026-01-01T10:00:00Z" },
      { id: "mig-3", startedAt: "2026-01-03T10:00:00Z" },
      { id: "mig-2", startedAt: "2026-01-02T10:00:00Z" },
    ];
    expect(sortJobsNewestFirst(jobs).map((j) => j.id)).toEqual(["mig-3", "mig-2", "mig-1"]);
    expect(jobs[0]!.id).toBe("mig-1");
  });
  it("puts jobs without a real start time last, newest id first", () => {
    const jobs = [{ id: "mig-2", startedAt: ZERO_TIME }, { id: "mig-10" }, { id: "mig-5", startedAt: "2026-01-01T00:00:00Z" }];
    expect(sortJobsNewestFirst(jobs).map((j) => j.id)).toEqual(["mig-5", "mig-10", "mig-2"]);
  });
  it("accepts undefined", () => {
    expect(sortJobsNewestFirst(undefined)).toEqual([]);
  });
});

describe("parseNonNegativeInt", () => {
  it("keeps 0 as a value", () => {
    expect(parseNonNegativeInt("0")).toBe(0);
    expect(parseNonNegativeInt(" 12 ")).toBe(12);
  });
  it("rejects blanks, negatives, decimals and text", () => {
    for (const s of ["", " ", "-1", "1.5", "abc", "1e3"]) expect(parseNonNegativeInt(s)).toBeUndefined();
  });
});

describe("replicationRpo", () => {
  it("reports never synced when the engine sends the zero time", () => {
    expect(replicationRpo({ intervalSeconds: 300, state: { lastSyncAt: ZERO_TIME, measuredRpoSeconds: 0 } })).toEqual({
      kind: "never",
      targetSeconds: 300,
    });
  });
  it("reports never synced without any state", () => {
    expect(replicationRpo({ intervalSeconds: 300 }).kind).toBe("never");
  });
  it("reports a measurement only for a real sync time", () => {
    const r = replicationRpo({ intervalSeconds: 300, state: { lastSyncAt: "2026-01-01T00:00:00Z", measuredRpoSeconds: 120 } });
    expect(r).toEqual({ kind: "measured", targetSeconds: 300, measuredSeconds: 120, breach: false });
  });
  it("flags a breach when the measured RPO exceeds the target", () => {
    const r = replicationRpo({ intervalSeconds: 300, state: { lastSyncAt: "2026-01-01T00:00:00Z", measuredRpoSeconds: 900 } });
    expect(r.kind === "measured" && r.breach).toBe(true);
  });
  it("does not invent a measurement from the persisted sync time alone", () => {
    expect(replicationRpo({ intervalSeconds: 300, lastSyncAt: 1767225600 }).kind).toBe("unmeasured");
    expect(
      replicationRpo({ intervalSeconds: 300, lastSyncAt: 1767225600, state: { lastSyncAt: ZERO_TIME, measuredRpoSeconds: 0 } }).kind,
    ).toBe("unmeasured");
  });
});

describe("networkFormRules", () => {
  it("KVM bridge needs an existing host bridge and takes no VLAN / CIDR", () => {
    const r = networkFormRules("kvm", "bridge");
    expect([r.bridge, r.vlan, r.cidr]).toEqual(["required", "hidden", "hidden"]);
  });
  it("KVM vlan needs both the bridge and a tag", () => {
    const r = networkFormRules("kvm", "vlan");
    expect([r.bridge, r.vlan, r.cidr]).toEqual(["required", "required", "hidden"]);
  });
  it("KVM nat / isolated take an optional CIDR only", () => {
    for (const t of ["nat", "isolated"]) {
      const r = networkFormRules("libvirt", t);
      expect([r.bridge, r.vlan, r.cidr]).toEqual(["hidden", "hidden", "optional"]);
    }
  });
  it("Hyper-V switches take a name only", () => {
    for (const t of ["internal", "private"]) {
      const r = networkFormRules("hyperv", t);
      expect([r.bridge, r.vlan, r.cidr]).toEqual(["hidden", "hidden", "hidden"]);
    }
  });
});

describe("validateNetworkForm", () => {
  const base = { name: "net1", type: "bridge", bridge: "", vlan: "", cidr: "" };
  it("KVM bridge without a bridge is an error", () => {
    expect(validateNetworkForm("kvm", base).bridge).toBeTruthy();
    expect(validateNetworkForm("kvm", { ...base, bridge: "br0" })).toEqual({});
  });
  it("KVM vlan needs a bridge and rejects tag 0", () => {
    const e = validateNetworkForm("kvm", { ...base, type: "vlan", vlan: "0" });
    expect(e.bridge).toBeTruthy();
    expect(e.vlan).toBeTruthy();
    expect(validateNetworkForm("kvm", { ...base, type: "vlan", bridge: "ovsbr0", vlan: "4095" }).vlan).toBeTruthy();
    expect(validateNetworkForm("kvm", { ...base, type: "vlan", bridge: "ovsbr0", vlan: "100" })).toEqual({});
  });
  it("KVM names follow the libvirt character set", () => {
    expect(validateNetworkForm("kvm", { ...base, name: "my net", bridge: "br0" }).name).toBeTruthy();
    expect(validateNetworkForm("hyperv", { ...base, type: "internal", name: "my net" })).toEqual({});
  });
  it("KVM CIDR must be IPv4 and /30 or larger", () => {
    const nat = { ...base, type: "nat" };
    expect(validateNetworkForm("kvm", nat)).toEqual({});
    expect(validateNetworkForm("kvm", { ...nat, cidr: "10.0.0.0/24" })).toEqual({});
    expect(validateNetworkForm("kvm", { ...nat, cidr: "10.0.0.0/31" }).cidr).toBeTruthy();
    expect(validateNetworkForm("kvm", { ...nat, cidr: "300.0.0.0/24" }).cidr).toBeTruthy();
    expect(validateNetworkForm("kvm", { ...nat, cidr: "fd00::/64" }).cidr).toBeTruthy();
  });
  it("an empty name is always an error", () => {
    expect(validateNetworkForm("hyperv", { ...base, type: "private", name: " " }).name).toBeTruthy();
  });
});

describe("networkCreateBody", () => {
  it("sends the bridge for a KVM vlan network", () => {
    expect(networkCreateBody("kvm", { name: " v100 ", type: "vlan", bridge: "ovsbr0", vlan: "100", cidr: "10.0.0.0/24" })).toEqual({
      name: "v100",
      type: "vlan",
      bridge: "ovsbr0",
      vlan: 100,
      cidr: undefined,
    });
  });
  it("sends only the name and type for Hyper-V", () => {
    expect(networkCreateBody("hyperv", { name: "sw", type: "internal", bridge: "x", vlan: "5", cidr: "10.0.0.0/24" })).toEqual({
      name: "sw",
      type: "internal",
      bridge: undefined,
      vlan: undefined,
      cidr: undefined,
    });
  });
});

describe("effectiveVcpus", () => {
  it("uses the flat count without a topology", () => {
    expect(effectiveVcpus(false, 4, 1, 2, 1)).toBe(4);
  });
  it("uses sockets × cores × threads with a topology, ignoring the flat field", () => {
    expect(effectiveVcpus(true, 2, 2, 4, 2)).toBe(16);
  });
  it("is undefined for invalid inputs", () => {
    expect(effectiveVcpus(false, 0, 1, 1, 1)).toBeUndefined();
    expect(effectiveVcpus(false, 1.5, 1, 1, 1)).toBeUndefined();
    expect(effectiveVcpus(true, 2, 0, 4, 2)).toBeUndefined();
    expect(effectiveVcpus(true, 2, 1, NaN, 1)).toBeUndefined();
  });
});

describe("splitProtected", () => {
  it("leaves protected VMs out", () => {
    const { eligible, skipped } = splitProtected([{ id: 1, protected: false }, { id: 2, protected: true }, { id: 3 }]);
    expect(eligible.map((v) => v.id)).toEqual([1, 3]);
    expect(skipped.map((v) => v.id)).toEqual([2]);
  });
});

describe("nodeTone", () => {
  it("maps the server's node states", () => {
    expect(nodeTone("up")).toBe("ok");
    expect(nodeTone("maintenance")).toBe("warn");
    expect(nodeTone("degraded")).toBe("warn");
    expect(nodeTone("down")).toBe("down");
    expect(nodeTone("unknown")).toBe("unknown");
    expect(nodeTone(undefined)).toBe("unknown");
    expect(nodeTone("running")).toBe("unknown");
  });
});

describe("storage backend helpers", () => {
  it("knows the libvirt-pool types", () => {
    expect(["nfs", "iscsi", "smb"].every(isLibvirtPoolBackend)).toBe(true);
    expect(["s3", "azureblob", "local"].some(isLibvirtPoolBackend)).toBe(false);
  });
  it("blocks iSCSI as a backup target only", () => {
    expect(backupBackendBlock("iscsi")).toBeTruthy();
    expect(backupBackendBlock("nfs")).toBe("");
    expect(backupBackendBlock("s3")).toBe("");
  });
});
