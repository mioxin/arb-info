import { useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useSyncExternalStore } from "react";
import { ApiError, api, endSession, explain, settingsQuery } from "./api.ts";
import type { Frame, Settings, Signal } from "./types";
import { applyFrame, backoff, type LiveView } from "./view.ts";

const accessRevoked = 4401;
const snapshotTimeout = 10_000;
// A connection that lived this long proves the server healthy again.
const healthyAfter = 10_000;
// The longest Retry-After that is followed. A proxy may send any number.
const maxWait = 60_000;
// A connection can die without a close event, and the server sends nothing
// while the market is quiet. So a live stream is given up when this many
// clock polls in a row had no answer and no frame arrived for quietAfter.
// With a poll every 5 s and its timeout of 4 s that takes at most 20 s.
const clockFailureLimit = 3;
const quietAfter = 10_000;

export type StreamState = {
  // live: the rows are the server's current view. Otherwise they are the
  // last known ones and must not be shown as active.
  status: "connecting" | "live" | "reconnecting";
  signals: Signal[];
  problem: string | null;
};

type Hooks = {
  onSignals: (signals: Signal[]) => void;
  onAccessEnded: () => void;
  onViewRefused: () => void;
};

// SignalStream follows one view: it reconnects with backoff, starts again
// from a snapshot after a gap, and ends when the access was revoked.
export class SignalStream {
  private state: StreamState = { status: "connecting", signals: [], problem: null };
  private view: LiveView | null = null;
  private socket: WebSocket | null = null;
  private timer = 0;
  private failures = 0;
  private liveSince = 0;
  private lastFrame = 0;
  private clockDistrusted = false;
  private running = false;
  private listeners = new Set<() => void>();
  private readonly hooks: Hooks;
  private readonly path: string;

  constructor(view: Settings, hooks: Hooks) {
    this.hooks = hooks;
    this.path = `/v1/stream?${new URLSearchParams(view)}`;
  }

  subscribe = (listener: () => void) => {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  };

  getState = () => this.state;

  start() {
    this.running = true;
    window.addEventListener("offline", this.offline);
    window.addEventListener("online", this.online);
    this.connect();
  }

  stop() {
    this.running = false;
    window.removeEventListener("offline", this.offline);
    window.removeEventListener("online", this.online);
    window.clearTimeout(this.timer);
    this.drop();
  }

  // clockPolled takes the number of clock polls in a row without an answer.
  // One series of failures ends at most one live connection: when the next
  // one gets its snapshot, it is the clock that fails, not the connection.
  clockPolled(failures: number) {
    if (failures === 0) this.clockDistrusted = false;
    if (failures < clockFailureLimit || this.clockDistrusted || !this.liveSince) return;
    if (performance.now() - this.lastFrame < quietAfter) return;
    this.clockDistrusted = true;
    this.lost("The server stopped answering.", 0);
  }

  private publish(change: Partial<StreamState>) {
    this.state = { ...this.state, ...change };
    this.listeners.forEach((listener) => listener());
  }

  private drop() {
    const socket = this.socket;
    this.socket = null;
    socket?.close();
  }

  private offline = () => {
    if (this.socket) this.lost("Your device is offline.", 0);
  };

  private online = () => {
    this.failures = 0;
    if (!this.socket) this.connect();
  };

  private connect = () => {
    window.clearTimeout(this.timer);
    this.drop();
    const url = new URL(this.path, location.href);
    url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
    const socket = new WebSocket(url);
    this.socket = socket;
    this.view = null;
    this.liveSince = 0;
    this.timer = window.setTimeout(() => this.lost(null, 0), snapshotTimeout);
    let opened = false;
    socket.onopen = () => { opened = true; };
    socket.onmessage = (event) => {
      if (this.socket === socket) this.receive(JSON.parse(event.data) as Frame);
    };
    socket.onclose = (event) => {
      if (this.socket !== socket) return;
      if (event.code === accessRevoked) {
        this.stop();
        this.publish({ status: "reconnecting" });
        this.hooks.onAccessEnded();
      } else if (opened) {
        this.lost(null, 0);
      } else {
        void this.diagnose();
      }
    };
  };

  private receive(frame: Frame) {
    this.lastFrame = performance.now();
    const next = applyFrame(this.view, frame);
    if (next === "gap") {
      // The local rows are incomplete: only a new snapshot is trusted.
      this.lost(null, 0);
      return;
    }
    if (next === this.view || !next) return;
    this.view = next;
    if (!this.liveSince) {
      window.clearTimeout(this.timer);
      this.liveSince = performance.now();
    }
    const signals = Object.values(next.signals);
    this.hooks.onSignals(signals);
    this.publish({ status: "live", signals, problem: null });
  }

  // lost marks the rows as not live and schedules the next attempt. The
  // random pause comes after wait, the server's Retry-After, so that clients
  // that were refused together do not return together.
  private lost(problem: string | null, wait: number) {
    window.clearTimeout(this.timer);
    this.drop();
    if (this.liveSince && performance.now() - this.liveSince > healthyAfter) this.failures = 0;
    this.liveSince = 0;
    const pause = Math.min(Math.max(wait, 0), maxWait) + backoff(this.failures++);
    this.timer = window.setTimeout(this.connect, pause);
    this.publish({ status: "reconnecting", problem });
  }

  // diagnose asks the stream endpoint over plain HTTP why the handshake
  // failed: the browser hides the status of a refused upgrade. The same
  // checks answer it; 426 means that only the upgrade was missing.
  private async diagnose() {
    const socket = this.socket;
    const error = await api("GET", this.path).then(() => null, (reason: unknown) => reason);
    if (!this.running || this.socket !== socket) return;
    if (!(error instanceof ApiError) || error.status === 426) {
      this.lost(null, 0);
      return;
    }
    if (error.status === 401) {
      this.stop();
      this.publish({ status: "reconnecting" });
      this.hooks.onAccessEnded();
      return;
    }
    if (error.status === 400) this.hooks.onViewRefused();
    const problem = error.status === 429
      ? "This account has too many live tables open or sends too many requests. Close one in another tab or program."
      : explain(error);
    this.lost(problem, error.retryAt === null ? 0 : error.retryAt - Date.now());
  }
}

// useSignalStream follows view while mounted. Another view is another
// stream: it starts without rows, from its own snapshot. clockFailures is
// the failures count of useServerClock.
export function useSignalStream(view: Settings, clockFailures: number,
  onSignals: (signals: Signal[]) => void): StreamState {
  const client = useQueryClient();
  const { preset_version, requested_quote } = view;
  const stream = useMemo(() => new SignalStream({ preset_version, requested_quote }, {
    onSignals,
    onAccessEnded: () => void endSession(client),
    onViewRefused: () => void client.invalidateQueries({ queryKey: settingsQuery.queryKey })
  }), [client, onSignals, preset_version, requested_quote]);
  useEffect(() => {
    stream.start();
    return () => stream.stop();
  }, [stream]);
  useEffect(() => stream.clockPolled(clockFailures), [stream, clockFailures]);
  return useSyncExternalStore(stream.subscribe, stream.getState);
}
