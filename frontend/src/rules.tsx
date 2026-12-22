import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { api, marketsQuery, presetsQuery, settingsQuery } from "./api";
import type { Metric, Rule, RuleInput, RulePage, Settings } from "./types";
import { ActionButton, Checkboxes, ConfirmButton, ErrorNote, LoadMore, PresetSize } from "./ui";

const metrics: Record<Metric, string> = { net_profit_quote: "Net profit", return_pct: "Return, %" };

// A new rule starts from the view the user watches.
const newRule = ({ preset_version, requested_quote }: Settings): RuleInput => ({
  preset_version, requested_quote, assets: [], venues: [], metric: "net_profit_quote",
  threshold: "", rearm_below: null, min_interval_s: 600, enabled: true
});

const inputOf = (rule: Rule): RuleInput => ({
  preset_version: rule.preset_version, requested_quote: rule.requested_quote, assets: rule.assets,
  venues: rule.venues, metric: rule.metric, threshold: rule.threshold, rearm_below: rule.rearm_below,
  min_interval_s: rule.min_interval_s, enabled: rule.enabled
});

// RuleEditor lists and edits the alert rules at path: the caller's own, or
// the shared ones for an admin. Listing and deleting need no grant.
export function RuleEditor({ path, canWrite }: { path: string; canWrite: boolean }) {
  const client = useQueryClient();
  const key = ["rules", path];
  const rules = useInfiniteQuery({
    queryKey: key,
    queryFn: ({ pageParam, signal }) =>
      api<RulePage>("GET", pageParam ? `${path}?after=${encodeURIComponent(pageParam)}` : path, undefined, signal),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next
  });
  const reload = () => { void client.invalidateQueries({ queryKey: key }); };
  const view = useQuery({ ...settingsQuery, enabled: canWrite });
  const [editing, setEditing] = useState<Rule | "new" | null>(null);
  const remove = useMutation({
    mutationFn: (id: string) => api("DELETE", `${path}/${id}`),
    onSettled: reload
  });
  const list = rules.data?.pages.flatMap((page) => page.rules) ?? [];
  return (
    <>
      <ErrorNote error={rules.error} onRetry={() => void rules.refetch()} />
      <ErrorNote error={remove.error} />
      {rules.isSuccess && list.length === 0 && <p className="empty">No rules yet.</p>}
      {list.length > 0 && (
        <div className="scroll">
          <table data-testid="rules">
            <thead>
              <tr><th>View</th><th>Alert when</th><th>Assets</th><th>Venues</th><th>At most every</th><th>Status</th><th /></tr>
            </thead>
            <tbody>
              {list.map((rule) => (
                <tr key={rule.rule_id} data-testid="rule" data-state={rule.valid ? "valid" : "invalid"}>
                  <td>{rule.preset_version}, {rule.requested_quote}</td>
                  <td>
                    {metrics[rule.metric]} ≥ {rule.threshold}
                    {rule.rearm_below !== null && <small>again after falling below {rule.rearm_below}</small>}
                  </td>
                  <td>{rule.assets.join(", ") || "All"}</td>
                  <td>{rule.venues.join(", ") || "All"}</td>
                  <td>{rule.min_interval_s} s</td>
                  <td>
                    {rule.valid ? (rule.enabled ? "On" : "Off")
                      : <span className="bad">Invalid: {rule.reason ?? "the view is no longer offered"}. It never matches.</span>}
                  </td>
                  <td>
                    {canWrite && <button type="button" onClick={() => setEditing(rule)}>Edit</button>}{" "}
                    <ConfirmButton action={remove} testid="rule-delete"
                      onConfirm={() => {
                        if (editing !== "new" && editing?.rule_id === rule.rule_id) setEditing(null);
                        remove.mutate(rule.rule_id);
                      }}>Delete</ConfirmButton>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      <LoadMore list={rules} />
      {canWrite && !editing && (
        <p><button type="button" data-testid="rule-new" disabled={!view.data} onClick={() => setEditing("new")}>New rule</button></p>
      )}
      <ErrorNote error={view.error} onRetry={() => void view.refetch()} />
      {canWrite && editing && view.data && (
        <RuleForm key={editing === "new" ? "new" : editing.rule_id} path={path} rule={editing === "new" ? null : editing}
          initial={editing === "new" ? newRule(view.data) : inputOf(editing)}
          onSettled={reload} onClose={() => setEditing(null)} />
      )}
    </>
  );
}

const decimalPattern = "-?(0|[1-9][0-9]{0,17})(\\.[0-9]{1,8})?";
const decimalTitle = "A number such as 1.5, with at most 8 digits after the point";

function RuleForm({ path, rule, initial, onSettled, onClose }:
  { path: string; rule: Rule | null; initial: RuleInput; onSettled: () => void; onClose: () => void }) {
  const presets = useQuery(presetsQuery);
  const markets = useQuery(marketsQuery);
  const [input, setInput] = useState(initial);
  const [interval, setInterval] = useState(String(input.min_interval_s));
  const change = (part: Partial<RuleInput>) => setInput((current) => ({ ...current, ...part }));
  const save = useMutation({
    mutationFn: () => api(rule ? "PUT" : "POST", rule ? `${path}/${rule.rule_id}` : path,
      { ...input, min_interval_s: Number(interval) }),
    onSuccess: onClose,
    onSettled
  });
  const known = markets.data?.markets ?? [];
  const assets = [...new Set([...known.map((market) => market.base_asset_id).filter((id) => id !== null), ...input.assets])];
  const venues = [...new Set([...known.map((market) => market.venue), ...input.venues])];
  const submit = (event: FormEvent) => {
    event.preventDefault();
    save.mutate();
  };
  return (
    <form className="panel" onSubmit={submit} data-testid="rule-form">
      <h2>{rule ? "Edit the rule" : "New rule"}</h2>
      <div className="controls">
        <PresetSize presets={presets.data ?? []} preset={input.preset_version} size={input.requested_quote}
          onChange={(preset_version, requested_quote) => change({ preset_version, requested_quote })} />
        <label>Alert on
          <select value={input.metric} onChange={(event) => change({ metric: event.target.value as Metric })}>
            {Object.entries(metrics).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
          </select>
        </label>
        <label>At least
          <input required inputMode="decimal" pattern={decimalPattern} title={decimalTitle} data-testid="rule-threshold"
            value={input.threshold} onChange={(event) => change({ threshold: event.target.value.trim() })} />
        </label>
        <label>Alert again after falling below
          <input inputMode="decimal" pattern={decimalPattern} title={decimalTitle} placeholder="the same value"
            value={input.rearm_below ?? ""}
            onChange={(event) => change({ rearm_below: event.target.value.trim() || null })} />
        </label>
        <label>Seconds between alerts of one route
          <input required type="number" min={60} max={86400} value={interval}
            onChange={(event) => setInterval(event.target.value)} />
        </label>
      </div>
      <Checkboxes legend="Assets (none selected: all)" options={assets} value={input.assets}
        onChange={(value) => change({ assets: value })} />
      <Checkboxes legend="Venues (none selected: all; otherwise at least two)" options={venues} value={input.venues}
        onChange={(value) => change({ venues: value })} />
      <label className="check">
        <input type="checkbox" checked={input.enabled} onChange={(event) => change({ enabled: event.target.checked })} />
        Enabled
      </label>
      <ErrorNote error={save.error} mayExist={rule ? undefined : "A rule"} />
      <ErrorNote error={presets.error ?? markets.error} />
      <p>
        <ActionButton type="submit" action={save}>Save rule</ActionButton>{" "}
        <button type="button" onClick={onClose}>Cancel</button>
      </p>
    </form>
  );
}
