import { useInfiniteQuery } from "@tanstack/react-query";
import { api, poll } from "./api";
import type { DeliveryPage, DeliveryState } from "./types";
import { ErrorNote, LoadMore, Time, unit } from "./ui";

const states: Record<DeliveryState, [label: string, meaning: string]> = {
  pending: ["Waiting", "Queued for sending."],
  sending: ["Sending", "Being sent now."],
  retry_wait: ["Retrying", "Telegram asked to wait or the send failed; it is tried again while the signal is valid."],
  sent: ["Sent", "Telegram confirmed the message."],
  unknown: ["Unknown", "The message may or may not have arrived: Telegram's answer was lost. It is not sent again."],
  failed: ["Failed", "Telegram refused the message."],
  expired: ["Expired", "Not sent: the signal was no longer valid."],
  superseded: ["Superseded", "Not sent: the rule changed or the signal ended first."],
  revoked: ["Revoked", "Not sent: the access, the Telegram link or the channel was removed."],
  suppressed: ["Suppressed",
    "Not sent: an alert for this rule and route was already attempted within the rule's minimum interval."]
};

// Deliveries is the delivery log at path. It refreshes itself while only
// the newest page is open.
export function Deliveries({ path, admin = false }: { path: string; admin?: boolean }) {
  const log = useInfiniteQuery({
    queryKey: ["deliveries", path],
    queryFn: ({ pageParam, signal }) =>
      api<DeliveryPage>("GET", pageParam ? `${path}?after=${encodeURIComponent(pageParam)}` : path, undefined, signal),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next,
    refetchInterval: (query) => (query.state.data?.pages.length ?? 0) > 1 ? false : poll(5_000)(query)
  });
  const deliveries = log.data?.pages.flatMap((page) => page.deliveries) ?? [];
  return (
    <>
      <ErrorNote error={log.error} onRetry={() => void log.refetch()} />
      {log.isSuccess && deliveries.length === 0 && <p className="empty">No alerts yet.</p>}
      {deliveries.length > 0 && (
        <div className="scroll">
          <table data-testid="deliveries">
            <thead>
              <tr>
                <th>Reference</th><th>Created</th>{admin && <th>Recipient</th>}<th>Signal</th><th>Net profit</th>
                <th>Return</th><th>Outcome</th>
              </tr>
            </thead>
            <tbody>
              {deliveries.map(({ payload, ...delivery }) => {
                const [label, meaning] = states[delivery.state] ?? [delivery.state, ""];
                return (
                  <tr key={delivery.delivery_id} data-testid="delivery" data-state={delivery.state}>
                    <td>D{delivery.delivery_id}</td>
                    <td><Time value={delivery.created_at} /></td>
                    {admin && <td>{delivery.target === "channel" ? "Channel" : delivery.username}</td>}
                    <td>
                      {payload.asset_id}: {payload.buy_venue} → {payload.sell_venue}
                      <small>{payload.preset_version}, {payload.requested_quote}</small>
                    </td>
                    <td>{payload.net_profit_quote} {unit(payload.quote_asset_id ?? "")}</td>
                    <td>{payload.return_on_purchase_cost_pct}%</td>
                    <td>
                      <strong>{label}</strong>
                      <small>{meaning}{delivery.last_error && ` Reason: ${delivery.last_error}`}</small>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      <LoadMore list={log} />
    </>
  );
}
