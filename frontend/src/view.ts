import type { Frame, Signal } from "./types";

// The client rules of the stream contract (docs/contracts/v1/README.md): a
// snapshot replaces the view; a change applies only at the next cursor of
// the same epoch; a repeated or older cursor is ignored; anything else is a
// gap that needs a new snapshot.

export type LiveView = { epoch: string; cursor: number; signals: Record<string, Signal> };

export function applyFrame(view: LiveView | null, frame: Frame): LiveView | null | "gap" {
  if (frame.type === "stream.snapshot.v1") {
    return {
      epoch: frame.epoch,
      cursor: frame.cursor,
      signals: Object.fromEntries(frame.signals.map((signal) => [signal.episode_id, signal]))
    };
  }
  if (frame.type !== "stream.change.v1") return view;
  if (!view || frame.epoch !== view.epoch) return "gap";
  if (frame.cursor <= view.cursor) return view;
  if (frame.cursor !== view.cursor + 1) return "gap";
  const signals = { ...view.signals };
  if (frame.change.type === "signal.upsert.v1") signals[frame.change.signal.episode_id] = frame.change.signal;
  else if (frame.change.type === "signal.withdraw.v1") delete signals[frame.change.episode_id];
  return { epoch: view.epoch, cursor: frame.cursor, signals };
}

const baseDelay = 500;
const maxDelay = 30_000;

// Full-jitter exponential backoff, so clients do not reconnect in step
// after an outage.
export function backoff(failures: number, random: () => number = Math.random): number {
  return 100 + random() * Math.min(baseDelay * 2 ** Math.min(failures, 10), maxDelay);
}
