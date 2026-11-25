// ui/src/lib/ws.test.ts
//
// The shared WebSocket client must never close a socket that is still
// connecting: that is what browsers report as
//   "WebSocket connection to 'ws://…/api/v1/ws' failed: WebSocket is closed
//    before the connection is established."
// It happened whenever a view unsubscribed right after subscribing (route change,
// effect re-run), because the last unsubscribe closed the socket immediately.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

class FakeSocket {
  static instances: FakeSocket[] = [];
  readyState = 0; // CONNECTING
  sent: string[] = [];
  closedWhileConnecting = false;
  closeCalls = 0;
  onopen: (() => void) | null = null;
  onclose: (() => void) | null = null;
  onmessage: ((ev: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(public url: string) {
    FakeSocket.instances.push(this);
  }
  send(data: string) {
    this.sent.push(data);
  }
  close() {
    this.closeCalls++;
    if (this.readyState === 0) this.closedWhileConnecting = true;
    this.readyState = 3;
    this.onclose?.();
  }
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
}

async function freshClient() {
  vi.resetModules();
  const mod = await import("./ws");
  return mod.wsClient;
}

beforeEach(() => {
  FakeSocket.instances = [];
  vi.useFakeTimers();
  vi.stubGlobal("WebSocket", FakeSocket);
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("wsClient", () => {
  it("does not close a connecting socket when the only subscription closes", async () => {
    const ws = await freshClient();
    const sub = ws.subscribe({ channel: "events", hostId: "local" }, {});
    sub.close();
    const sock = FakeSocket.instances[0]!;
    expect(sock.closeCalls).toBe(0);

    // Still connecting when the grace period elapses: keep waiting, never abort.
    vi.advanceTimersByTime(5000);
    expect(sock.closedWhileConnecting).toBe(false);

    // Once established with nothing subscribed, it is closed cleanly.
    sock.open();
    vi.advanceTimersByTime(5000);
    expect(sock.closeCalls).toBe(1);
    expect(sock.closedWhileConnecting).toBe(false);
    expect(ws.isOpen()).toBe(false);
  });

  it("reuses the socket when a view re-subscribes right away", async () => {
    const ws = await freshClient();
    ws.subscribe({ channel: "events", hostId: "a" }, {}).close();
    ws.subscribe({ channel: "events", hostId: "b" }, {});
    expect(FakeSocket.instances).toHaveLength(1);

    const sock = FakeSocket.instances[0]!;
    sock.open();
    vi.advanceTimersByTime(5000);
    expect(sock.closeCalls).toBe(0);
    const frames = sock.sent.map((f) => JSON.parse(f));
    expect(frames).toHaveLength(1);
    expect(frames[0]).toMatchObject({ v: 1, type: "subscribe", channel: "events", hostId: "b" });
  });

  it("reconnects and resubscribes after an unexpected close", async () => {
    const ws = await freshClient();
    ws.subscribe({ channel: "events", hostId: "a" }, {});
    const first = FakeSocket.instances[0]!;
    first.open();
    first.close(); // server dropped us
    vi.advanceTimersByTime(1000);
    expect(FakeSocket.instances).toHaveLength(2);
    const second = FakeSocket.instances[1]!;
    second.open();
    expect(second.sent.map((f) => JSON.parse(f).type)).toEqual(["subscribe"]);
    expect(ws.isOpen()).toBe(true);
  });

  it("ignores the late close event of a socket it already replaced", async () => {
    const ws = await freshClient();
    const sub = ws.subscribe({ channel: "events", hostId: "a" }, {});
    const first = FakeSocket.instances[0]!;
    first.open();
    sub.close();
    vi.advanceTimersByTime(2000); // idle close of the first socket
    ws.subscribe({ channel: "events", hostId: "b" }, {});
    const second = FakeSocket.instances[1]!;
    second.open();
    first.onclose?.(); // stale event
    expect(ws.isOpen()).toBe(true);
  });
});
