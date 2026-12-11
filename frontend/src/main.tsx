import { useEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import "./style.css";

type Level = { price: string; quantity: string };
type Fee = { amount: string; asset_id: string };
type Leg = { venue: string; levels: Level[]; source_time_ms: number; gross_quote: string; fee: Fee };
type Signal = {
  episode_id: string;
  revision: number;
  status: string;
  requested_quote: string;
  net_profit_quote: string;
  return_denominator_quote: string;
  return_on_purchase_cost_pct: string;
  expires_at_ms: number;
  calculated_at_ms: number;
  buy: Leg;
  sell: Leg;
};
type Snapshot = { type: "stream.snapshot.v1"; cursor: number; signals: Signal[] };
type Change = { type: "stream.change.v1"; cursor: number; change: { type: string; signal?: Signal; episode_id?: string } };

declare global {
  interface Window {
    __SLICE_CLOCK_RATE__?: number;
  }
}

function formatAge(now: number, source: number) {
  return `${Math.max(0, (now - source) / 1000).toFixed(1)}s`;
}

function SignalCard({ signal, now }: { signal: Signal; now: number }) {
  const buyPrice = signal.buy.levels[0]?.price ?? "—";
  const sellPrice = signal.sell.levels[0]?.price ?? "—";
  const expires = Math.max(0, (signal.expires_at_ms - now) / 1000).toFixed(1);
  return (
    <article className="signal-card" data-testid={`signal-${signal.episode_id}`}>
      <div className="card-top">
        <div>
          <p className="eyebrow">Active opportunity</p>
          <h2>{signal.buy.venue} <span>→</span> {signal.sell.venue}</h2>
        </div>
        <span className="status">{signal.status}</span>
      </div>
      <div className="prices">
        <div><span>Buy</span><strong>{buyPrice}</strong><small>{signal.buy.venue}</small></div>
        <div><span>Sell</span><strong>{sellPrice}</strong><small>{signal.sell.venue}</small></div>
      </div>
      <dl className="metrics">
        <div><dt>Net profit</dt><dd className="positive">{signal.net_profit_quote} USDT</dd></div>
        <div><dt>Return</dt><dd className="positive">{signal.return_on_purchase_cost_pct}%</dd></div>
        <div><dt>Purchase cost</dt><dd>{signal.return_denominator_quote} USDT</dd></div>
        <div><dt>Requested</dt><dd>{signal.requested_quote} USDT</dd></div>
        <div><dt>Fees</dt><dd>{signal.buy.fee.amount} {signal.buy.fee.asset_id} + {signal.sell.fee.amount} {signal.sell.fee.asset_id}</dd></div>
        <div><dt>Book age</dt><dd>{formatAge(now, signal.buy.source_time_ms)} / {formatAge(now, signal.sell.source_time_ms)}</dd></div>
      </dl>
      <footer>Expires in {expires}s · revision {signal.revision}</footer>
    </article>
  );
}

function Workspace() {
  const [signals, setSignals] = useState<Record<string, Signal>>({});
  const [now, setNow] = useState(0);
  const clock = useRef({
    serverNow: 0,
    observedAt: performance.now(),
    wallMSPerVirtualMS: window.__SLICE_CLOCK_RATE__ || 1
  });
  const clockRequest = useRef<AbortController | null>(null);
  const clockGeneration = useRef(0);
  const signalList = useMemo(() => Object.values(signals), [signals]);
  const effectiveClock = () => clock.current.serverNow +
    (performance.now() - clock.current.observedAt) / clock.current.wallMSPerVirtualMS;
  const anchorClock = (value: number) => {
    if (value <= effectiveClock()) return;
    clock.current = {
      ...clock.current,
      serverNow: value,
      observedAt: performance.now()
    };
  };

  useEffect(() => {
    let alive = true;
    const prune = () => {
      const displayNow = clock.current.serverNow +
        (performance.now() - clock.current.observedAt) / clock.current.wallMSPerVirtualMS;
      if (alive) {
        setNow(displayNow);
        setSignals((current) => Object.fromEntries(
          Object.entries(current).filter(([, signal]) => signal.expires_at_ms >= displayNow)
        ));
      }
    };
    const syncClock = async () => {
      if (clockRequest.current) return;
      const generation = ++clockGeneration.current;
      const controller = new AbortController();
      clockRequest.current = controller;
      const timeout = window.setTimeout(() => controller.abort(), 500);
      try {
        const response = await fetch("/v1/clock", { signal: controller.signal });
        if (!response.ok) throw new Error(`clock status ${response.status}`);
        const value = (await response.json()) as { now_ms: number };
        if (alive && generation === clockGeneration.current) anchorClock(value.now_ms);
      } catch {
        // Local monotonic time remains authoritative while the server clock is unavailable.
      } finally {
        window.clearTimeout(timeout);
        if (clockRequest.current === controller) clockRequest.current = null;
      }
    };
    void syncClock();
    prune();
    const localTimer = window.setInterval(prune, 250);
    const syncTimer = window.setInterval(() => void syncClock(), 1000);
    return () => {
      alive = false;
      clockGeneration.current++;
      clockRequest.current?.abort();
      window.clearInterval(localTimer);
      window.clearInterval(syncTimer);
    };
  }, []);

  useEffect(() => {
    const ws = new WebSocket(`${location.protocol === "https:" ? "wss:" : "ws:"}//${location.host}/v1/stream`);
    const anchorFromSignal = (signal: Signal) => {
      anchorClock(signal.calculated_at_ms);
    };
    ws.onmessage = (event) => {
      const frame = JSON.parse(event.data) as Snapshot | Change;
      if (frame.type === "stream.snapshot.v1") {
        frame.signals.forEach(anchorFromSignal);
        setSignals(Object.fromEntries(frame.signals.map((signal) => [signal.episode_id, signal])));
      } else if (frame.change.type === "signal.upsert.v1" && frame.change.signal) {
        anchorFromSignal(frame.change.signal);
        setSignals((current) => ({ ...current, [frame.change.signal!.episode_id]: frame.change.signal! }));
      } else if (frame.change.type === "signal.withdraw.v1" && frame.change.episode_id) {
        setSignals((current) => {
          const next = { ...current };
          delete next[frame.change.episode_id!];
          return next;
        });
      }
    };
    return () => ws.close();
  }, []);

  return (
    <main>
      <header><span>ArbAnalytics</span><span className="live">Synthetic workspace</span></header>
      <section>
        <p className="eyebrow">Stage 5 vertical slice</p>
        <h1>Live arbitrage signals</h1>
        <p className="description">Two-venue spot opportunities, recalculated from a deterministic synthetic replay.</p>
        {signalList.length === 0 ? (
          <div className="empty" data-testid="empty-state">Waiting for an active opportunity.</div>
        ) : (
          <div className="signals">{signalList.map((signal) => <SignalCard key={signal.episode_id} signal={signal} now={now} />)}</div>
        )}
      </section>
    </main>
  );
}

const root = document.getElementById("root");
if (!root) throw new Error("Missing application root");
createRoot(root).render(<Workspace />);
