import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { api, marketsQuery, presetsQuery } from "../api";
import type { HistoryPage, Mutation } from "../types";
import { ErrorNote, LoadMore, PresetSize, Time, unit } from "../ui";

const noFilters = { preset_version: "", requested_quote: "", asset_id: "", from: "", to: "" };

const reasons: Record<string, string> = {
  stale_book: "market data became too old",
  invalid_book: "market data was interrupted",
  no_opportunity: "no longer profitable",
  market_unavailable: "market unavailable",
  preset_changed: "preset changed"
};

// The filters are applied by the server, so they cover all retained
// history and not only the loaded pages.
function historyPath(filters: typeof noFilters, after: string | null): string {
  const query = new URLSearchParams();
  for (const name of ["preset_version", "requested_quote", "asset_id"] as const) {
    if (filters[name]) query.set(name, filters[name]);
  }
  if (filters.from) query.set("from_ms", String(new Date(filters.from).getTime()));
  // The picker has minutes; the end minute is included.
  if (filters.to) query.set("to_ms", String(new Date(filters.to).getTime() + 59_999));
  if (after) query.set("after", after);
  return `/v1/history?${query}`;
}

export function History() {
  const [filters, setFilters] = useState(noFilters);
  const presets = useQuery(presetsQuery);
  const markets = useQuery(marketsQuery);
  const history = useInfiniteQuery({
    queryKey: ["history", filters],
    queryFn: ({ pageParam, signal }) => api<HistoryPage>("GET", historyPath(filters, pageParam), undefined, signal),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next
  });
  const assets = [...new Set(markets.data?.markets.map((market) => market.base_asset_id).filter((id) => id !== null))];
  const changes = history.data?.pages.flatMap((page) => page.changes) ?? [];
  return (
    <section>
      <h1>Signal history</h1>
      <div className="panel controls">
        <PresetSize any presets={presets.data ?? []} preset={filters.preset_version} size={filters.requested_quote}
          onChange={(preset_version, requested_quote) => setFilters({ ...filters, preset_version, requested_quote })} />
        <label>Asset
          <select value={filters.asset_id} data-testid="history-asset"
            onChange={(event) => setFilters({ ...filters, asset_id: event.target.value })}>
            <option value="">Any</option>
            {assets.map((asset) => <option key={asset}>{asset}</option>)}
          </select>
        </label>
        <label>From
          <input type="datetime-local" value={filters.from}
            onChange={(event) => setFilters({ ...filters, from: event.target.value })} />
        </label>
        <label>To
          <input type="datetime-local" value={filters.to}
            onChange={(event) => setFilters({ ...filters, to: event.target.value })} />
        </label>
        <button type="button" onClick={() => setFilters(noFilters)}>Clear</button>
        <button type="button" onClick={() => void history.refetch()} disabled={history.isFetching}>Refresh</button>
      </div>
      <ErrorNote error={history.error ?? presets.error ?? markets.error} onRetry={() => {
        for (const query of [history, presets, markets]) if (query.isError) void query.refetch();
      }} />
      {history.isPending && !history.error && <p className="muted">Loading history…</p>}
      {history.isSuccess && changes.length === 0 && <p className="empty">No recorded change matches the filters.</p>}
      {changes.length > 0 && (
        <div className="scroll">
          <table data-testid="history-table">
            <thead>
              <tr><th>Time</th><th>Change</th><th>Asset</th><th>Route</th><th>View</th><th>Net profit</th><th>Return</th></tr>
            </thead>
            <tbody>{changes.map((change) => <Row key={rowKey(change)} change={change} />)}</tbody>
          </table>
        </div>
      )}
      <LoadMore list={history} />
    </section>
  );
}

const rowKey = (change: Mutation) => change.type === "signal.upsert.v1"
  ? `${change.signal.episode_id}/${change.signal.revision}`
  : `${change.episode_id}/${change.revision}`;

function Row({ change }: { change: Mutation }) {
  if (change.type === "signal.withdraw.v1") {
    return (
      <tr data-kind="withdraw">
        <td><Time value={change.withdrawn_at_ms} /></td>
        <td>Withdrawn</td>
        <td colSpan={5} className="muted">{reasons[change.reason] ?? change.reason} ({change.episode_id})</td>
      </tr>
    );
  }
  const { signal } = change;
  return (
    <tr data-kind="upsert">
      <td><Time value={signal.calculated_at_ms} /></td>
      <td>{signal.revision === 1 ? "Opened" : `Revision ${signal.revision}`}</td>
      <td data-field="asset">{signal.buy.base_asset_id}</td>
      <td>{signal.buy.venue} → {signal.sell.venue}</td>
      <td data-field="preset">{signal.preset_version}, {signal.requested_quote}</td>
      <td>{signal.net_profit_quote} {unit(signal.buy.quote_asset_id)}</td>
      <td>{signal.return_on_purchase_cost_pct}%</td>
    </tr>
  );
}
