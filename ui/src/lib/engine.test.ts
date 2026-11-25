import { describe, expect, it } from "vitest";
import { engineState, hostNeedsAttention, kubernetesAvailable, versionLabel, MSG_NO_ENGINE } from "./engine";
import { toListing } from "./api";

describe("engineState (container engine of a host)", () => {
  it("treats a never-connected engine as a calm, non-problem state using the server message", () => {
    const s = engineState({
      status: "not_connected",
      degraded: false,
      engineConnected: false,
      engineMessage: "No container engine (Docker) is connected on this host.",
    });
    expect(s.kind).toBe("not_connected");
    expect(s.connected).toBe(false);
    expect(s.isProblem).toBe(false);
    expect(s.tone).toBe("neutral");
    expect(s.label).toBe("No container engine");
    expect(s.message).toBe("No container engine (Docker) is connected on this host.");
  });

  it("falls back to a built-in explanation when the server sends no message", () => {
    expect(engineState({ status: "not_connected" }).message).toBe(MSG_NO_ENGINE);
  });

  it("flags a lost engine (down) as a problem", () => {
    const s = engineState({ status: "down", degraded: true, engineConnected: false, engineMessage: "stopped answering" });
    expect(s.kind).toBe("down");
    expect(s.isProblem).toBe(true);
    expect(s.tone).toBe("danger");
    expect(s.message).toBe("stopped answering");
  });

  it("reports connected, and degraded-while-connected as a problem", () => {
    expect(engineState({ status: "connected", engineConnected: true, degraded: false })).toMatchObject({
      kind: "connected",
      connected: true,
      isProblem: false,
      message: "",
    });
    expect(engineState({ status: "connected", engineConnected: true, degraded: true }).isProblem).toBe(true);
  });

  it("handles pending, missing and unknown hosts without alarming", () => {
    expect(engineState({ status: "pending" })).toMatchObject({ kind: "pending", connected: false, isProblem: false });
    expect(engineState(undefined)).toMatchObject({ kind: "unknown", connected: false, isProblem: false });
    // forward compatibility: an unknown status string
    const odd = engineState({ status: "weird" as never, engineConnected: false });
    expect(odd.kind).toBe("unknown");
    expect(odd.isProblem).toBe(false);
  });

  it("hostNeedsAttention: only down / degraded hosts raise an alarm", () => {
    expect(hostNeedsAttention({ status: "not_connected", degraded: false })).toBe(false);
    expect(hostNeedsAttention({ status: "connected", degraded: false })).toBe(false);
    expect(hostNeedsAttention({ status: "pending" })).toBe(false);
    expect(hostNeedsAttention({ status: "down", degraded: true })).toBe(true);
    expect(hostNeedsAttention({ status: "connected", degraded: true })).toBe(true);
  });
});

describe("kubernetesAvailable", () => {
  it("is true only when a kubernetes provider is registered", () => {
    expect(kubernetesAvailable([{ kind: "docker" }, { kind: "swarm" }])).toBe(false);
    expect(kubernetesAvailable([{ kind: "docker" }, { kind: "kubernetes" }])).toBe(true);
    expect(kubernetesAvailable(undefined)).toBe(false);
  });
});

describe("versionLabel (footer)", () => {
  it("prefers the server-reported version", () => {
    expect(versionLabel({ version: "1.4.0" }, "1.0.0")).toBe("v1.4.0");
    expect(versionLabel({ version: "v1.4.0" }, "1.0.0")).toBe("v1.4.0");
  });
  it("keeps a non-numeric server version verbatim (e.g. a dev build)", () => {
    expect(versionLabel({ version: "dev" }, "1.0.0")).toBe("dev");
  });
  it("falls back to the UI version until the server answers", () => {
    expect(versionLabel(undefined, "1.0.0")).toBe("v1.0.0");
    expect(versionLabel({ version: "" }, "1.0.0")).toBe("v1.0.0");
    expect(versionLabel(undefined, "")).toBe("");
  });
  it("appends a short commit only when the server reports a real one", () => {
    expect(versionLabel({ version: "1.4.0", commit: "0123456789abcdef" }, "1.0.0")).toBe("v1.4.0 (0123456)");
    expect(versionLabel({ version: "1.4.0", commit: "none" }, "1.0.0")).toBe("v1.4.0");
  });
});

describe("toListing (200 [] + X-UniHV-Unavailable)", () => {
  it("carries the unavailable reason next to the rows", () => {
    expect(toListing([], "Snapshots are not supported by this hypervisor.")).toEqual({
      items: [],
      unavailableReason: "Snapshots are not supported by this hypervisor.",
    });
  });
  it("has no reason on a normal answer and tolerates a null body", () => {
    expect(toListing([1, 2], null)).toEqual({ items: [1, 2] });
    expect(toListing(null, "  ")).toEqual({ items: [] });
  });
});
