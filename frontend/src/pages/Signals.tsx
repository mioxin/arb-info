import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  columnFilteringFeature, createColumnHelper, createFilteredRowModel, createSortedRowModel,
  type FilterFn, rowSortingFeature, type SortFn, tableFeatures, useTable
} from "@tanstack/react-table";
import { createContext, type ReactNode, useContext, useEffect, useMemo, useState } from "react";
import { useParams } from "react-router";
import { api, presetsQuery, settingsQuery } from "../api";
import { useServerClock } from "../clock";
import { compareDecimals, isDecimal } from "../decimal";
import { type StreamState, useSignalStream } from "../stream";
import type { Leg, Settings, Signal } from "../types";
import { ErrorNote, PresetSize, Time, toggle, unit } from "../ui";

// Ages and countdowns read the clock here, so that a tick does not rebuild
// the table's columns.
const Now = createContext(0);

const seconds = (milliseconds: number) => `${Math.max(0, milliseconds / 1000).toFixed(1)}s`;
// The time is unknown (0) until the clock's first tick.
const Until = ({ at }: { at: number }) => {
  const now = useContext(Now);
  return <>{now ? seconds(at - now) : "—"}</>;
};
const Since = ({ at }: { at: number }) => {
  const now = useContext(Now);
  return <>{now ? seconds(now - at) : "—"}</>;
};

// Value shows one field of the signal exactly as the API sent it; name is
// its path in the payload.
const Value = ({ name, children }: { name: string; children: ReactNode }) => <span data-field={name}>{children}</span>;

const features = tableFeatures({
  columnFilteringFeature,
  rowSortingFeature,
  filteredRowModel: createFilteredRowModel(),
  sortedRowModel: createSortedRowModel()
});
type Features = typeof features;

const byDecimal: SortFn<Features, Signal> = (a, b, column) =>
  compareDecimals(a.getValue<string>(column), b.getValue<string>(column));
const byText: SortFn<Features, Signal> = (a, b, column) =>
  a.getValue<string>(column).localeCompare(b.getValue<string>(column));
const byNumber: SortFn<Features, Signal> = (a, b, column) =>
  a.getValue<number>(column) - b.getValue<number>(column);
const equals: FilterFn<Features, Signal> = (row, column, value) => row.getValue(column) === value;
const eitherVenue: FilterFn<Features, Signal> = (row, _column, value) =>
  row.original.buy.venue === value || row.original.sell.venue === value;
// An unfinished number filters nothing.
const atLeast: FilterFn<Features, Signal> = (row, column, value: string) =>
  !isDecimal(value) || compareDecimals(row.getValue<string>(column), value) >= 0;

const helper = createColumnHelper<Features, Signal>();
const columns = helper.columns([
  helper.accessor((signal) => signal.buy.base_asset_id, {
    id: "asset", header: "Asset", sortFn: byText, filterFn: equals,
    cell: ({ getValue }) => <Value name="buy.base_asset_id">{getValue()}</Value>
  }),
  helper.accessor((signal) => signal.buy.venue, {
    id: "buy", header: "Buy on", sortFn: byText, filterFn: eitherVenue,
    cell: ({ getValue }) => <Value name="buy.venue">{getValue()}</Value>
  }),
  helper.accessor((signal) => signal.sell.venue, {
    id: "sell", header: "Sell on", sortFn: byText, enableColumnFilter: false,
    cell: ({ getValue }) => <Value name="sell.venue">{getValue()}</Value>
  }),
  helper.accessor("net_profit_quote", {
    header: "Net profit", sortFn: byDecimal, filterFn: atLeast,
    cell: ({ getValue, row }) =>
      <><Value name="net_profit_quote">{getValue()}</Value> {unit(row.original.buy.quote_asset_id)}</>
  }),
  helper.accessor("return_on_purchase_cost_pct", {
    header: "Return", sortFn: byDecimal, filterFn: atLeast,
    cell: ({ getValue }) => <><Value name="return_on_purchase_cost_pct">{getValue()}</Value>%</>
  }),
  helper.accessor("expires_at_ms", {
    header: "Expires in", sortFn: byNumber, enableColumnFilter: false,
    cell: ({ getValue }) => <Until at={getValue()} />
  })
]);

export function Signals() {
  const settings = useQuery(settingsQuery);
  if (!settings.data) {
    return settings.error
      ? <ErrorNote error={settings.error} onRetry={() => void settings.refetch()} />
      : <p className="muted">Loading your view…</p>;
  }
  return (
    <section>
      <h1>Live arbitrage signals</h1>
      <ViewPicker view={settings.data} />
      <LiveTable view={settings.data} />
    </section>
  );
}

// ViewPicker saves another preset or size; the table then follows it from
// a new snapshot.
function ViewPicker({ view }: { view: Settings }) {
  const client = useQueryClient();
  const presets = useQuery(presetsQuery);
  const save = useMutation({
    mutationFn: (next: Settings) => api<Settings>("PUT", "/v1/settings", next),
    onSuccess: (saved) => client.setQueryData(settingsQuery.queryKey, saved),
    onSettled: () => { void client.invalidateQueries({ queryKey: settingsQuery.queryKey }); }
  });
  const preset = presets.data?.find((item) => item.preset_version === view.preset_version);
  return (
    <div className="panel">
      <div className="controls">
        <PresetSize presets={presets.data ?? []} preset={view.preset_version} size={view.requested_quote}
          disabled={save.isPending || !presets.data}
          onChange={(preset_version, requested_quote) => save.mutate({ preset_version, requested_quote })} />
        {preset && (
          <p className="muted" data-testid="fee-source">
            Sizes in {unit(preset.quote_asset_id)}. Fees: {preset.fee_source}, reviewed on {preset.reviewed_on}.
          </p>
        )}
      </div>
      <ErrorNote error={save.error} />
      <ErrorNote error={presets.error} onRetry={() => void presets.refetch()} />
    </div>
  );
}

function StreamStatus({ stream }: { stream: StreamState }) {
  const text = {
    live: "Live",
    connecting: "Connecting…",
    reconnecting: "Connection lost. Reconnecting; the rows below may be out of date."
  }[stream.status];
  return (
    <p className={`note ${stream.status}`} role="status" data-testid="stream-status" data-status={stream.status}>
      {text}{stream.problem && ` ${stream.problem}`}
    </p>
  );
}

function LiveTable({ view }: { view: Settings }) {
  const { episodeId } = useParams();
  const { now, anchor, failures } = useServerClock();
  const anchorSignals = useMemo(() => (signals: Signal[]) => {
    for (const signal of signals) anchor(signal.calculated_at_ms);
  }, [anchor]);
  const stream = useSignalStream(view, failures, anchorSignals);
  // Expired rows disappear by the clock, without waiting for the server.
  const data = useMemo(() => {
    const valid = stream.signals.filter((signal) => signal.expires_at_ms >= now);
    return valid.length === stream.signals.length ? stream.signals : valid;
  }, [stream.signals, now]);
  const table = useTable({
    features, columns, data,
    getRowId: (signal) => signal.episode_id,
    initialState: { sorting: [{ id: "return_on_purchase_cost_pct", desc: true }] }
  });
  const [open, setOpen] = useState<string[]>([]);
  useEffect(() => {
    if (episodeId) setOpen((current) => current.includes(episodeId) ? current : [...current, episodeId]);
  }, [episodeId]);

  const options = (id: string, values: string[]) => {
    const chosen = table.getColumn(id)?.getFilterValue() as string | undefined;
    return [...new Set(chosen ? [...values, chosen] : values)].sort();
  };
  const select = (id: string, label: string, values: string[]) => (
    <label>{label}
      <select data-testid={`filter-${id}`} value={(table.getColumn(id)?.getFilterValue() as string | undefined) ?? ""}
        onChange={(event) => table.getColumn(id)?.setFilterValue(event.target.value)}>
        <option value="">All</option>
        {options(id, values).map((value) => <option key={value}>{value}</option>)}
      </select>
    </label>
  );
  const minimum = (id: string, label: string) => {
    const value = (table.getColumn(id)?.getFilterValue() as string | undefined) ?? "";
    return (
      <label>{label}
        <input inputMode="decimal" placeholder="0" data-testid={`filter-${id}`} value={value}
          aria-invalid={value !== "" && !isDecimal(value)}
          onChange={(event) => table.getColumn(id)?.setFilterValue(event.target.value.trim())} />
      </label>
    );
  };
  const rows = table.getRowModel().rows;
  const live = stream.status === "live";

  return (
    <Now.Provider value={now}>
      <StreamStatus stream={stream} />
      {episodeId && !data.some((signal) => signal.episode_id === episodeId) && live && (
        <p className="note" data-testid="alerted-signal-missing">
          The signal of this link is not in the current view. It has ended, or it belongs to another preset or
          size: choose the ones the alert names.
        </p>
      )}
      <div className="controls">
        {select("asset", "Asset", data.map((signal) => signal.buy.base_asset_id))}
        {select("buy", "Venue", data.flatMap((signal) => [signal.buy.venue, signal.sell.venue]))}
        {minimum("net_profit_quote", "Minimum profit")}
        {minimum("return_on_purchase_cost_pct", "Minimum return, %")}
      </div>
      {rows.length === 0 ? (
        <div className="empty" data-testid="empty-state">
          {data.length > 0 ? "No active opportunity matches the filters." : "Waiting for an active opportunity."}
        </div>
      ) : (
        <div className="scroll">
          <table className="signals" data-testid="signals-table">
            <thead>
              {table.getHeaderGroups().map((group) => (
                <tr key={group.id}>
                  {group.headers.map((header) => {
                    const sorted = header.column.getIsSorted();
                    return (
                      <th key={header.id} aria-sort={sorted === "asc" ? "ascending" : sorted ? "descending" : "none"}>
                        <button type="button" className="sort" onClick={header.column.getToggleSortingHandler()}>
                          <table.FlexRender header={header} />{sorted === "asc" ? " ▲" : sorted ? " ▼" : ""}
                        </button>
                      </th>
                    );
                  })}
                  <th>Status</th>
                  <th><span className="hidden">Details</span></th>
                </tr>
              ))}
            </thead>
            {rows.map((row) => (
              <tbody key={row.id} data-testid={`signal-${row.id}`} data-state={live ? "active" : "stale"}
                data-revision={row.original.revision}>
                <tr>
                  {row.getAllCells().map((cell) => <td key={cell.id}><table.FlexRender cell={cell} /></td>)}
                  <td><span className="status">{live ? "Active" : "Out of date"}</span></td>
                  <td>
                    <button type="button" aria-expanded={open.includes(row.id)}
                      onClick={() => setOpen(toggle(open, row.id))}>Details</button>
                  </td>
                </tr>
                {open.includes(row.id) && (
                  <tr className="details"><td colSpan={columns.length + 2}><Card signal={row.original} /></td></tr>
                )}
              </tbody>
            ))}
          </table>
        </div>
      )}
    </Now.Provider>
  );
}

function LegCard({ side, leg }: { side: "buy" | "sell"; leg: Leg }) {
  const quote = unit(leg.quote_asset_id);
  return (
    <div>
      <h3>{side === "buy" ? "Buy" : "Sell"} on {leg.venue}</h3>
      <dl>
        <dt>Best price</dt>
        <dd><Value name={`${side}.levels.0.price`}>{leg.levels[0].price}</Value> {quote}</dd>
        <dt>Filled</dt>
        <dd><Value name={`${side}.filled_base`}>{leg.filled_base}</Value> {unit(leg.base_asset_id)}</dd>
        <dt>Gross</dt>
        <dd><Value name={`${side}.gross_quote`}>{leg.gross_quote}</Value> {quote}</dd>
        <dt>Fee</dt>
        <dd>
          <Value name={`${side}.fee.amount`}>{leg.fee.amount}</Value>{" "}
          <Value name={`${side}.fee.asset_id`}>{leg.fee.asset_id}</Value>
        </dd>
        <dt>Book age</dt>
        <dd><Since at={leg.source_time_ms} /></dd>
      </dl>
    </div>
  );
}

function Card({ signal }: { signal: Signal }) {
  const quote = unit(signal.buy.quote_asset_id);
  return (
    <div className="card">
      <LegCard side="buy" leg={signal.buy} />
      <LegCard side="sell" leg={signal.sell} />
      <div>
        <h3>Result</h3>
        <dl>
          <dt>Requested</dt>
          <dd><Value name="requested_quote">{signal.requested_quote}</Value> {quote}, <Value name="fill">{signal.fill}</Value> fill</dd>
          <dt>Purchase cost</dt>
          <dd><Value name="return_denominator_quote">{signal.return_denominator_quote}</Value> {quote}</dd>
          <dt>Buffer and rebalancing</dt>
          <dd>
            <Value name="execution_buffer_quote">{signal.execution_buffer_quote}</Value> +{" "}
            <Value name="rebalancing_quote">{signal.rebalancing_quote}</Value> {quote}
          </dd>
          <dt>First seen</dt>
          <dd><Time value={signal.first_seen_ms} /></dd>
        </dl>
      </div>
      <footer className="muted">
        {signal.mode === "synthetic" && "Synthetic data. "}
        Preset {signal.preset_version}, revision {signal.revision}. {signal.assumptions.join(" ")}
      </footer>
    </div>
  );
}
