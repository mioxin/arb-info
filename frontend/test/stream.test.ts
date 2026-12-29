import assert from "node:assert/strict";
import { beforeEach, mock, test } from "node:test";
import { SignalStream } from "../src/stream.ts";

class FakeSocket {
  static all: FakeSocket[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
  onclose: ((event: { code: number }) => void) | null = null;
  closed = false;
  readonly url: URL;

  constructor(url: URL) {
    this.url = url;
    FakeSocket.all.push(this);
  }

  close() {
    this.closed = true;
  }

  // snapshot opens the connection and makes it live.
  snapshot(cursor = 1) {
    this.onopen?.();
    this.frame({ type: "stream.snapshot.v1", epoch: "e1", cursor, signals: [{ episode_id: "a", revision: 1 }] });
  }

  withdraw(cursor: number) {
    this.frame({
      type: "stream.change.v1", epoch: "e1", cursor,
      change: { type: "signal.withdraw.v1", epoch: "e1", episode_id: "a", revision: 2, withdrawn_at_ms: 1, reason: "stale_book" }
    });
  }

  private frame(frame: object) {
    this.onmessage?.({ data: JSON.stringify(frame) });
  }
}

// The stream reads the browser's globals only when it runs.
Object.assign(globalThis, {
  window: globalThis, WebSocket: FakeSocket, location: { href: "https://qa.test/#/signals" },
  addEventListener: () => {}, removeEventListener: () => {}
});

let elapsed = 0;
const advance = (milliseconds: number) => {
  elapsed += milliseconds;
  mock.timers.tick(milliseconds);
};
const sockets = () => FakeSocket.all.length;
const latest = () => FakeSocket.all[FakeSocket.all.length - 1];

let ended = 0;
let stream: SignalStream;

beforeEach(() => {
  mock.restoreAll();
  mock.timers.reset();
  mock.timers.enable({ apis: ["setTimeout"] });
  elapsed = 1_000;
  mock.method(performance, "now", () => elapsed);
  mock.method(Math, "random", () => 1); // the longest delay: 100 ms + 500 ms * 2^n
  FakeSocket.all = [];
  ended = 0;
  stream = new SignalStream({ preset_version: "p", requested_quote: "100" }, {
    onSignals: () => {}, onAccessEnded: () => { ended++; }, onViewRefused: () => {}
  });
  stream.start();
});

test("a snapshot makes the stream live", () => {
  assert.equal(String(latest().url), "wss://qa.test/v1/stream?preset_version=p&requested_quote=100");
  assert.equal(stream.getState().status, "connecting");
  latest().snapshot();
  assert.equal(stream.getState().status, "live");
  latest().withdraw(2);
  assert.deepEqual(stream.getState().signals, []);
});

test("close code 4401 ends the access and does not reconnect", () => {
  latest().snapshot();
  latest().onclose?.({ code: 4401 });
  assert.equal(ended, 1);
  assert.equal(stream.getState().status, "reconnecting");
  advance(120_000);
  assert.equal(sockets(), 1);
});

for (const code of [1006, 1011]) {
  test(`close code ${code} reconnects`, () => {
    latest().snapshot();
    latest().onclose?.({ code });
    assert.equal(stream.getState().status, "reconnecting");
    assert.equal(stream.getState().signals.length, 1, "the last rows stay, marked out of date");
    advance(599);
    assert.equal(sockets(), 1);
    advance(1);
    assert.equal(sockets(), 2);
    latest().snapshot();
    assert.equal(stream.getState().status, "live");
    assert.equal(ended, 0);
  });
}

for (const [status, problem] of [
  [429, "This account has too many live tables open or sends too many requests. Close one in another tab or program."],
  [503, "The service is temporarily unavailable."]
] as const) {
  test(`a stream refused with ${status} waits for Retry-After and then its own delay`, async () => {
    mock.method(Date, "now", () => 0);
    mock.method(globalThis, "fetch", async () =>
      new Response('{"error":"refused"}', { status, headers: { "Retry-After": "5" } }));
    latest().onclose?.({ code: 1006 }); // never opened
    await new Promise(setImmediate);
    assert.equal(stream.getState().problem, problem);
    advance(5_599);
    assert.equal(sockets(), 1);
    advance(1);
    assert.equal(sockets(), 2);
  });
}

for (const [header, pause] of [["9999999999", 60_600], ["-5", 600], ["soon", 600]] as const) {
  test(`Retry-After: ${header} gives a pause of ${pause} ms`, async () => {
    mock.method(Date, "now", () => 0);
    mock.method(globalThis, "fetch", async () =>
      new Response(null, { status: 503, headers: { "Retry-After": header } }));
    latest().onclose?.({ code: 1006 });
    await new Promise(setImmediate);
    advance(pause - 1);
    assert.equal(sockets(), 1);
    advance(1);
    assert.equal(sockets(), 2);
  });
}

test("a replaced socket changes nothing any more", () => {
  const old = latest();
  old.snapshot();
  old.withdraw(5); // a gap
  assert.equal(old.closed, true);
  advance(600);
  latest().snapshot();
  old.onclose?.({ code: 4401 });
  old.withdraw(2);
  assert.equal(ended, 0);
  assert.equal(stream.getState().status, "live");
  assert.equal(stream.getState().signals.length, 1);
  assert.equal(sockets(), 2);
});

test("backoff grows and starts again only after a healthy connection", () => {
  const reconnectsAfter = (delay: number) => {
    const before = sockets();
    latest().onclose?.({ code: 1006 });
    advance(delay - 1);
    assert.equal(sockets(), before, `no attempt before ${delay} ms`);
    advance(1);
    assert.equal(sockets(), before + 1, `an attempt after ${delay} ms`);
  };
  latest().snapshot();
  reconnectsAfter(600);
  latest().snapshot();
  reconnectsAfter(1_100); // live, but not for long
  latest().snapshot();
  advance(10_001);
  reconnectsAfter(600);
});

test("no snapshot within 10 s is a lost connection", () => {
  latest().onopen?.();
  advance(9_999);
  assert.equal(stream.getState().status, "connecting");
  advance(1);
  assert.equal(stream.getState().status, "reconnecting");
  assert.equal(latest().closed, true);
});

test("a silent connection is given up when the clock fails too", () => {
  latest().snapshot();
  advance(14_000);
  stream.clockPolled(1);
  stream.clockPolled(2);
  assert.equal(stream.getState().status, "live");
  stream.clockPolled(3);
  assert.equal(stream.getState().status, "reconnecting");
  assert.equal(stream.getState().problem, "The server stopped answering.");
});

test("frames prove the connection, whatever the clock does", () => {
  latest().snapshot();
  for (let failures = 1; failures < 10; failures++) {
    advance(5_000);
    latest().withdraw(failures + 1);
    stream.clockPolled(failures);
  }
  assert.equal(stream.getState().status, "live");
  assert.equal(sockets(), 1);
});

test("a failing clock alone reconnects a quiet stream once", () => {
  latest().snapshot();
  let failures = 0;
  const poll = () => {
    advance(5_000);
    stream.clockPolled(++failures);
  };
  for (let i = 0; i < 3; i++) poll();
  advance(600);
  assert.equal(sockets(), 2);
  latest().snapshot();
  for (let i = 0; i < 20; i++) poll();
  assert.equal(stream.getState().status, "live");
  assert.equal(sockets(), 2);
  // The clock answered again: its next failures count.
  stream.clockPolled(0);
  failures = 0;
  for (let i = 0; i < 3; i++) poll();
  assert.equal(stream.getState().status, "reconnecting");
});
