import { describe, expect, it } from "vitest";
import {
  consoleStatusUrl,
  decideConsole,
  describeRfbEnd,
  guacConnectString,
  guacConsoleUrl,
  rfbConsoleUrl,
} from "./console";

describe("decideConsole", () => {
  it("uses the native RFB console when the server offers it, guacd or not", () => {
    expect(decideConsole({ transport: "rfb", available: false, reason: "guacd is not configured" })).toEqual({
      kind: "open",
      mode: "rfb",
    });
    expect(decideConsole({ transport: "rfb", available: true })).toEqual({ kind: "open", mode: "rfb" });
  });

  it("falls back to guacd when the provider only offers that", () => {
    expect(decideConsole({ transport: "guacamole", available: true })).toEqual({ kind: "open", mode: "guacamole" });
  });

  it("shows the server's explanation when no console can be opened", () => {
    const d = decideConsole({
      transport: "none",
      available: false,
      reason: "guacd down",
      message: "The Hyper-V console uses RDP and needs the guacd console proxy.",
    });
    expect(d).toEqual({
      kind: "unavailable",
      message: "The Hyper-V console uses RDP and needs the guacd console proxy.",
    });
    const bare = decideConsole({ transport: "none" });
    expect(bare.kind).toBe("unavailable");
    expect(bare.kind === "unavailable" && bare.message).toBeTruthy();
  });

  it("treats a server without the transport field as guacd-only", () => {
    expect(decideConsole({ available: true, configured: true })).toEqual({ kind: "open", mode: "guacamole" });
    expect(decideConsole({ available: false, reason: "VM console proxy (guacd) is not configured" })).toEqual({
      kind: "unavailable",
      message: "VM console proxy (guacd) is not configured",
    });
  });

  it("never opens a console on an unreadable status", () => {
    expect(decideConsole(null).kind).toBe("unavailable");
    expect(decideConsole(undefined).kind).toBe("unavailable");
  });
});

describe("console URLs", () => {
  const http = { protocol: "http:", host: "localhost:8080" };
  const https = { protocol: "https:", host: "unihv.example" };

  it("builds same-origin ws/wss URLs for both transports", () => {
    expect(rfbConsoleUrl(http, "kvm-1", "vm-1")).toBe(
      "ws://localhost:8080/api/v1/vm/providers/kvm-1/vms/vm-1/console/rfb",
    );
    expect(guacConsoleUrl(https, "hv-1", "vm-1")).toBe(
      "wss://unihv.example/api/v1/vm/providers/hv-1/vms/vm-1/console/ws",
    );
  });

  it("keeps ids with ':' '/' and spaces inside one path segment", () => {
    const url = rfbConsoleUrl(http, "xen pool/1", "OpaqueRef:8f2c/a b");
    const path = url.slice("ws://localhost:8080".length);
    const segs = path.split("/");
    // "" / api / v1 / vm / providers / {pid} / vms / {vm} / console / rfb
    expect(segs).toHaveLength(10);
    expect(decodeURIComponent(segs[5])).toBe("xen pool/1");
    expect(decodeURIComponent(segs[7])).toBe("OpaqueRef:8f2c/a b");
    expect(url).not.toContain(" ");
    expect(url).not.toContain("?");
  });

  it("builds the guacamole connect string and the status URL", () => {
    expect(guacConnectString(1024.4, 767.6)).toBe("w=1024&h=768&dpi=96");
    expect(consoleStatusUrl("xen pool/1&x=1")).toBe("/api/v1/vm/console/status?providerId=xen%20pool%2F1%26x%3D1");
  });
});

describe("describeRfbEnd", () => {
  it("shows the server's in-protocol reason verbatim", () => {
    expect(
      describeRfbEnd({
        wasConnected: false,
        clean: false,
        reason: " Conflict with the current state: the VM is halted ",
      }),
    ).toEqual({ phase: "error", message: "Conflict with the current state: the VM is halted" });
  });

  it("explains a socket refused before the RFB handshake", () => {
    const end = describeRfbEnd({ wasConnected: false, clean: false });
    expect(end.phase).toBe("error");
    expect(end.message).toMatch(/refused/);
    expect(end.message).toMatch(/vm\.console/);
  });

  it("tells a lost connection from an orderly close", () => {
    expect(describeRfbEnd({ wasConnected: true, clean: false })).toEqual({
      phase: "error",
      message: "The console connection was lost.",
    });
    expect(describeRfbEnd({ wasConnected: true, clean: true }).phase).toBe("disconnected");
  });

  it("is quiet when the user disconnected", () => {
    expect(describeRfbEnd({ wasConnected: true, clean: true, byUser: true, reason: "x" })).toEqual({
      phase: "disconnected",
      message: "Console disconnected.",
    });
  });
});
