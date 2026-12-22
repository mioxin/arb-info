import assert from "node:assert/strict";
import { test } from "node:test";
import { ApiError, noAnswer, poll, retryDelay } from "../src/api.ts";

const refused = (status: number, seconds?: number) =>
  new ApiError(status, "", seconds === undefined ? null : Date.now() + seconds * 1000);

test("retryDelay doubles up to 30 s and never undercuts Retry-After", (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  assert.equal(retryDelay(0, refused(503)), 1_000);
  assert.equal(retryDelay(3, refused(503)), 8_000);
  assert.equal(retryDelay(20, refused(503)), 30_000);
  assert.equal(retryDelay(0, refused(429, 12)), 12_000);
  assert.equal(retryDelay(4, refused(429, 12)), 16_000);
  assert.equal(retryDelay(0, new Error("other")), 1_000);
});

test("poll keeps its interval but waits for Retry-After", (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 1_000_000 });
  const next = (error: unknown) => poll(2_000)({ state: { error } });
  assert.equal(next(null), 2_000);
  assert.equal(next(refused(503)), 2_000);
  assert.equal(next(refused(429, 60)), 60_000);
  assert.equal(next(refused(429, 1)), 2_000);
});

test("noAnswer covers a lost answer and a failing server, not a refusal", () => {
  assert.deepEqual([0, 500, 502, 503].map((status) => noAnswer(refused(status))), [true, true, true, true]);
  assert.deepEqual([400, 401, 409, 429].map((status) => noAnswer(refused(status))), [false, false, false, false]);
  assert.equal(noAnswer(new DOMException("aborted", "AbortError")), false);
});
