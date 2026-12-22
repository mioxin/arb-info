import assert from "node:assert/strict";
import { test } from "node:test";
import type { Frame, Signal } from "../src/types.ts";
import { applyFrame, backoff, type LiveView } from "../src/view.ts";

const signal = (episode_id: string, revision = 1) => ({ episode_id, revision }) as Signal;
const upsert = (cursor: number, value: Signal, epoch = "e1"): Frame =>
  ({ type: "stream.change.v1", epoch, cursor, change: { type: "signal.upsert.v1", epoch, signal: value } });
const withdraw = (cursor: number, episode_id: string): Frame => ({
  type: "stream.change.v1", epoch: "e1", cursor,
  change: { type: "signal.withdraw.v1", epoch: "e1", episode_id, revision: 9, withdrawn_at_ms: 1, reason: "stale_book" }
});
const start = applyFrame(null, { type: "stream.snapshot.v1", epoch: "e1", cursor: 5, signals: [signal("a"), signal("b")] }) as LiveView;

test("applies changes in cursor order", () => {
  const updated = applyFrame(start, upsert(6, signal("a", 2))) as LiveView;
  assert.equal(updated.cursor, 6);
  assert.equal(updated.signals.a.revision, 2);
  const withdrawn = applyFrame(updated, withdraw(7, "a")) as LiveView;
  assert.deepEqual(Object.keys(withdrawn.signals), ["b"]);
  assert.deepEqual(Object.keys(start.signals), ["a", "b"], "the previous view is not modified");
});

test("ignores repeated and older cursors", () => {
  assert.equal(applyFrame(start, upsert(5, signal("a", 7))), start);
  assert.equal(applyFrame(start, withdraw(4, "a")), start);
});

test("reports a gap on a skipped cursor, another epoch or a missing snapshot", () => {
  assert.equal(applyFrame(start, upsert(7, signal("a", 2))), "gap");
  assert.equal(applyFrame(start, upsert(6, signal("a", 2), "e2")), "gap");
  assert.equal(applyFrame(null, upsert(1, signal("a"))), "gap");
});

test("a snapshot replaces the view", () => {
  const next = applyFrame(start, { type: "stream.snapshot.v1", epoch: "e2", cursor: 1, signals: [signal("c")] }) as LiveView;
  assert.deepEqual(next, { epoch: "e2", cursor: 1, signals: { c: signal("c") } });
});

test("backoff grows, is jittered and is bounded", () => {
  assert.equal(backoff(0, () => 0), 100);
  assert.equal(backoff(0, () => 1), 600);
  assert.equal(backoff(3, () => 1), 4100);
  assert.equal(backoff(1000, () => 1), 30_100);
});
