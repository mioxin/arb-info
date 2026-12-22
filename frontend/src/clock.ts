import { useCallback, useEffect, useRef, useState } from "react";
import { api, noAnswer } from "./api";

declare global {
  interface Window {
    // Wall milliseconds per server millisecond; set only by the slice stand.
    __SLICE_CLOCK_RATE__?: number;
  }
}

const tickEvery = 250;
const syncEvery = 5_000;
// Shorter than syncEvery, so that every poll ends before the next one.
const syncTimeout = 4_000;

// useServerClock estimates the server's time, which decides expiry. The
// estimate runs on the local monotonic clock between anchors and only moves
// forward, so rows expire even while the server cannot be reached. now is 0
// until the first tick. failures counts the polls in a row that the server
// did not answer.
export function useServerClock() {
  const [now, setNow] = useState(0);
  const [failures, setFailures] = useState(0);
  const clock = useRef({ server: 0, at: performance.now(), rate: window.__SLICE_CLOCK_RATE__ || 1 });
  const read = useCallback(() =>
    clock.current.server + (performance.now() - clock.current.at) / clock.current.rate, []);
  const anchor = useCallback((server: number) => {
    if (server > read()) clock.current = { ...clock.current, server, at: performance.now() };
  }, [read]);

  useEffect(() => {
    const controller = new AbortController();
    let pending = false;
    const sync = async () => {
      if (pending) return;
      pending = true;
      try {
        anchor((await api<{ now_ms: number }>("GET", "/v1/clock", undefined, controller.signal, syncTimeout)).now_ms);
        setFailures(0);
      } catch (error) {
        // The local estimate keeps running.
        if (!controller.signal.aborted) setFailures((count) => noAnswer(error) ? count + 1 : 0);
      } finally {
        pending = false;
      }
    };
    void sync();
    const ticking = window.setInterval(() => setNow(read()), tickEvery);
    const syncing = window.setInterval(() => void sync(), syncEvery);
    return () => {
      controller.abort();
      window.clearInterval(ticking);
      window.clearInterval(syncing);
    };
  }, [anchor, read]);

  return { now, anchor, failures };
}
