import { describe, expect, it } from "vitest";
import {
  blockGate,
  canReadTab,
  firstReadableTab,
  gatePermission,
  hpaCurrentCpu,
  listPhase,
  requireProvider,
  rows,
  swarmMembership,
} from "./orchestrators";
import type { Capability, EngineInfo } from "./types";

const q = (over: Partial<{ isLoading: boolean; isError: boolean; error: unknown; data: unknown }>) => ({
  isLoading: false,
  isError: false,
  error: null,
  data: undefined,
  ...over,
});

describe("listPhase", () => {
  it("is loading on the first fetch", () => {
    expect(listPhase(q({ isLoading: true }))).toBe("loading");
  });
  it("is error when the fetch failed without data", () => {
    expect(listPhase(q({ isError: true, error: new Error("boom") }))).toBe("error");
  });
  it("is stale when a refetch failed but rows exist (even an empty list)", () => {
    expect(listPhase(q({ isError: true, error: new Error("boom"), data: [] }))).toBe("stale");
    expect(listPhase(q({ isError: true, error: new Error("boom"), data: [{ id: 1 }] }))).toBe("stale");
  });
  it("is ready with data, including an empty list and a disabled query", () => {
    expect(listPhase(q({ data: [] }))).toBe("ready");
    expect(listPhase(q({}))).toBe("ready");
  });
  it("treats a JSON null payload as no data when the fetch failed", () => {
    expect(listPhase(q({ isError: true, data: null }))).toBe("error");
  });
});

describe("rows", () => {
  it("turns null / undefined into an empty array and keeps arrays", () => {
    expect(rows(null)).toEqual([]);
    expect(rows(undefined)).toEqual([]);
    expect(rows([1, 2])).toEqual([1, 2]);
  });
});

describe("swarmMembership", () => {
  const engine = (swarmActive: boolean) => ({ swarmActive }) as EngineInfo;
  it("reads engine.swarmActive", () => {
    expect(swarmMembership({ engine: engine(true) })).toBe("active");
    expect(swarmMembership({ engine: engine(false) })).toBe("inactive");
  });
  it("is unknown without a host or engine details", () => {
    expect(swarmMembership(undefined)).toBe("unknown");
    expect(swarmMembership({ engine: null })).toBe("unknown");
    expect(swarmMembership({})).toBe("unknown");
  });
});

describe("write gates", () => {
  const open = { allowed: true, reason: "" };
  const caps: Capability[] = ["logs"];

  it("requireProvider closes the gate when the provider is not registered", () => {
    expect(requireProvider(open, undefined, "Kubernetes")).toEqual({
      allowed: false,
      reason: "Kubernetes is not available on this server",
    });
    expect(requireProvider(open, caps, "Kubernetes")).toBe(open);
  });

  it("blockGate only closes for a non-empty reason", () => {
    expect(blockGate(open, "")).toBe(open);
    expect(blockGate(open, "nope")).toEqual({ allowed: false, reason: "nope" });
  });

  it("gatePermission checks provider, read-only, then permission", () => {
    expect(gatePermission(["helm.repo.write"], "helm.repo.write", undefined, "Kubernetes").allowed).toBe(false);
    expect(gatePermission(["helm.repo.write"], "helm.repo.write", ["readonly"], "Kubernetes").reason).toBe(
      "Kubernetes is read-only on this host",
    );
    expect(gatePermission([], "helm.repo.write", caps, "Kubernetes").reason).toBe(
      "You lack the helm.repo.write permission",
    );
    expect(gatePermission(["*"], "helm.repo.write", caps, "Kubernetes")).toEqual({ allowed: true, reason: "" });
  });
});

describe("permission-aware tabs", () => {
  type Tab = "repos" | "charts" | "releases";
  const order: Tab[] = ["repos", "charts", "releases"];
  const perms: Record<Tab, string> = {
    repos: "helm.repo.read",
    charts: "helm.repo.read",
    releases: "helm.release.read",
  };

  it("picks the first tab the user may read", () => {
    expect(firstReadableTab(order, perms, ["helm.release.read"])).toBe("releases");
    expect(firstReadableTab(order, perms, ["helm.repo.read", "helm.release.read"])).toBe("repos");
    expect(firstReadableTab(order, perms, ["*"])).toBe("repos");
  });
  it("falls back to the first tab when none is readable", () => {
    expect(firstReadableTab(order, perms, [])).toBe("repos");
  });
  it("canReadTab follows the permission map", () => {
    expect(canReadTab("charts", perms, ["helm.release.read"])).toBe(false);
    expect(canReadTab("releases", perms, ["helm.release.read"])).toBe(true);
  });
});

describe("hpaCurrentCpu", () => {
  it("shows a positive measurement as a percentage", () => {
    expect(hpaCurrentCpu(42, false)).toEqual({ text: "42%", known: true, hint: "" });
  });
  it("does not invent 0% when metrics are unavailable or unknown", () => {
    expect(hpaCurrentCpu(0, false).text).toBe("—");
    expect(hpaCurrentCpu(0, false).known).toBe(false);
    expect(hpaCurrentCpu(0, undefined).text).toBe("—");
    expect(hpaCurrentCpu(undefined, undefined).text).toBe("—");
  });
  it("trusts 0% only when metrics-server is serving", () => {
    expect(hpaCurrentCpu(0, true).text).toBe("0%");
  });
});
