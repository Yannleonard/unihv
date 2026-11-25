import { describe, expect, it } from "vitest";
import {
  guestOsLabel,
  guestStatus,
  isInternalLabel,
  metricsUnavailableReason,
  nicDisplayName,
  powerVerb,
  provisionedBytes,
  resourceFieldsForKind,
  settingName,
  splitLabels,
  volumeFormatSelectable,
} from "./vmDetail";

describe("guestOsLabel", () => {
  it("never shows a virtualization type as the guest OS", () => {
    expect(guestOsLabel(undefined, "hvm")).toBe("");
    expect(guestOsLabel("", "PV")).toBe("");
  });
  it("prefers the agent-reported OS, then the record's", () => {
    expect(guestOsLabel("Ubuntu 24.04 LTS", "hvm")).toBe("Ubuntu 24.04 LTS");
    expect(guestOsLabel(undefined, "debian")).toBe("debian");
    expect(guestOsLabel(undefined, undefined)).toBe("");
  });
});

describe("devices", () => {
  it("names NICs by position", () => {
    expect(nicDisplayName(0)).toBe("Network adapter 1");
    expect(nicDisplayName(2)).toBe("Network adapter 3");
  });
  it("sums provisioned capacity only", () => {
    expect(provisionedBytes([{ capacityGb: 2 }, { capacityGb: 0.5 }])).toBe(2.5 * 1024 ** 3);
    expect(provisionedBytes([{ capacityGb: Number.NaN }, { capacityGb: -1 }])).toBe(0);
    expect(provisionedBytes(undefined)).toBe(0);
  });
});

describe("labels", () => {
  it("separates user labels from hypervisor settings", () => {
    const { user, settings } = splitLabels({
      env: "prod",
      "unihv.cpu.model": "host-passthrough",
      "hyperv.memory.maxMb": "4096",
      owner: "ops",
    });
    expect(user.map((l) => l.key)).toEqual(["env", "owner"]);
    expect(settings).toEqual([
      { key: "hyperv.memory.maxMb", value: "4096", name: "Maximum memory (MB)" },
      { key: "unihv.cpu.model", value: "host-passthrough", name: "CPU model" },
    ]);
    expect(splitLabels(undefined)).toEqual({ user: [], settings: [] });
  });
  it("names known settings and keeps unknown keys verbatim", () => {
    expect(settingName("unihv.res.cpu.capPercent")).toBe("CPU cap (%)");
    expect(settingName("unihv.qos.vda.totalIops")).toBe("Disk vda — total IOPS");
    expect(settingName("unihv.something.new")).toBe("unihv.something.new");
    expect(isInternalLabel("UniHV.pool")).toBe(true);
    expect(isInternalLabel("team")).toBe(false);
  });
});

describe("per-hypervisor form rules", () => {
  it("does not offer CPU reservation or memory shares on Xen", () => {
    expect(resourceFieldsForKind("xen")).toEqual(["cpuShares", "cpuLimitMhz", "memoryReservationMb", "memoryLimitMb"]);
    expect(resourceFieldsForKind("kvm")).toHaveLength(6);
    expect(resourceFieldsForKind(undefined)).toHaveLength(6);
  });
  it("hides the volume format selector on Xen only", () => {
    expect(volumeFormatSelectable("xen")).toBe(false);
    expect(volumeFormatSelectable("XEN")).toBe(false);
    expect(volumeFormatSelectable("kvm")).toBe(true);
    expect(volumeFormatSelectable("hyperv")).toBe(true);
  });
});

describe("guest agent / metrics availability (always-200 reads)", () => {
  it("explains available:false with the server reason", () => {
    expect(guestStatus({ agentConnected: false, available: false, unavailableReason: "The VM is powered off." })).toEqual({
      tone: "neutral",
      label: "Not available",
      hint: "The VM is powered off.",
    });
  });
  it("explains a silent agent with the server note", () => {
    expect(guestStatus({ agentConnected: false, available: true, note: "Guest tools are not installed" })).toEqual({
      tone: "neutral",
      label: "Not connected",
      hint: "Guest tools are not installed",
    });
  });
  it("reports a connected agent and an unknown (not yet loaded) state", () => {
    expect(guestStatus({ agentConnected: true, available: true, os: "Debian 12" })).toEqual({
      tone: "success",
      label: "Connected",
      hint: "",
    });
    expect(guestStatus(undefined).label).toBe("Unknown");
  });
  it("gives the metrics reason only when the server says unavailable", () => {
    expect(
      metricsUnavailableReason({ entityId: "a", samples: [], available: false, unavailableReason: "VM is halted" }),
    ).toBe("VM is halted");
    expect(metricsUnavailableReason({ entityId: "a", samples: [], available: false })).not.toBe("");
    expect(metricsUnavailableReason({ entityId: "a", samples: [], available: true })).toBe("");
    expect(metricsUnavailableReason(undefined)).toBe("");
  });
});

describe("powerVerb", () => {
  it("distinguishes the graceful shut down from the hard power off", () => {
    expect(powerVerb("stop")).toBe("Shut down");
    expect(powerVerb("poweroff")).toBe("Power off");
    expect(powerVerb("start")).toBe("Power on");
  });
});
