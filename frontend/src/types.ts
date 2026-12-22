// The parts of the v1 contract (docs/contracts/v1/openapi.yaml) the
// workspace reads. Amounts, prices and percentages are decimal strings and
// stay strings: they are displayed exactly as received.

export type Grant = "api" | "bot" | "channel";
export type Role = "admin" | "member";
export type Scope = "read" | "settings";

export type Me = { user_id: string; username: string; role: Role; grants: Grant[] };
export type Settings = { preset_version: string; requested_quote: string };
export type Preset = {
  preset_version: string;
  quote_asset_id: string;
  quote_budgets: string[];
  fee_source: string;
  reviewed_on: string;
};
export type Markets = { markets: { venue: string; base_asset_id: string | null }[] };

export type Leg = {
  venue: string;
  instrument: string;
  base_asset_id: string;
  quote_asset_id: string;
  source_time_ms: number;
  levels: { price: string; quantity: string }[];
  filled_base: string;
  gross_quote: string;
  fee: { asset_id: string; amount: string };
};
export type Signal = {
  episode_id: string;
  revision: number;
  mode: "synthetic" | "live";
  preset_version: string;
  requested_quote: string;
  fill: "full" | "partial";
  first_seen_ms: number;
  calculated_at_ms: number;
  expires_at_ms: number;
  buy: Leg;
  sell: Leg;
  execution_buffer_quote: string;
  rebalancing_quote: string;
  net_profit_quote: string;
  return_denominator_quote: string;
  return_on_purchase_cost_pct: string;
  assumptions: string[];
};
export type Upsert = { type: "signal.upsert.v1"; epoch: string; signal: Signal };
export type Withdraw = {
  type: "signal.withdraw.v1";
  epoch: string;
  episode_id: string;
  revision: number;
  withdrawn_at_ms: number;
  reason: string;
};
export type Mutation = Upsert | Withdraw;
export type Snapshot = { type: "stream.snapshot.v1"; epoch: string; cursor: number; signals: Signal[] };
export type Change = { type: "stream.change.v1"; epoch: string; cursor: number; change: Mutation };
export type Frame = Snapshot | Change;
export type HistoryPage = { changes: Mutation[]; next: string | null };

export type Key = {
  key_id: string;
  name: string;
  scopes: Scope[];
  created_at: string;
  revoked_at?: string;
  last_used_at?: string;
};
export type IssuedKey = Key & { secret: string };

export type Binding = {
  state: "none" | "active" | "blocked";
  telegram_user_id: number | null;
  telegram_username: string | null;
  bound_at: string | null;
};
export type BindingLink = { link: string; expires_at: string };
export type MembershipState =
  | "link_requested" | "link_issued" | "member" | "removing" | "revoke_failed" | "removed";
export type Membership = {
  state: "none" | MembershipState;
  invite_link: string | null;
  link_expires_at: string | null;
  last_error: string | null;
};

export type Metric = "net_profit_quote" | "return_pct";
export type RuleInput = {
  preset_version: string;
  requested_quote: string;
  assets: string[];
  venues: string[];
  metric: Metric;
  threshold: string;
  rearm_below: string | null;
  min_interval_s: number;
  enabled: boolean;
};
export type Rule = RuleInput & { rule_id: string; rule_version: number; valid: boolean; reason: string | null };
export type RulePage = { rules: Rule[]; next: string | null };

export type DeliveryState =
  | "pending" | "sending" | "retry_wait" | "sent" | "unknown"
  | "failed" | "expired" | "superseded" | "revoked" | "suppressed";
export type Delivery = {
  delivery_id: number;
  rule_version: number;
  target: "bot" | "channel";
  state: DeliveryState;
  attempts: number;
  payload: {
    asset_id?: string;
    buy_venue?: string;
    sell_venue?: string;
    preset_version?: string;
    requested_quote?: string;
    quote_asset_id?: string;
    net_profit_quote?: string;
    return_on_purchase_cost_pct?: string;
  };
  sent_at: string | null;
  last_error: string | null;
  created_at: string;
  username?: string | null;
};
export type DeliveryPage = { deliveries: Delivery[]; next: string | null };

export type Invitation = {
  invitation_id: string;
  role: Role;
  grants: Grant[];
  created_at: string;
  expires_at: string;
  status: "active" | "consumed" | "revoked" | "expired";
};
export type IssuedInvitation = { invitation: string; expires_at: string };
export type User = {
  user_id: string;
  username: string;
  role: Role;
  grants: Grant[];
  created_at: string;
  disabled_at?: string;
};
export type Channel = {
  channel_chat_id: number | null;
  channel_title: string | null;
  rights_ok: boolean;
  rights_error: string | null;
  rights_checked_at: string | null;
  sender_state: "disabled" | "running" | "halted";
  sender_error: string | null;
  sender_checked_at: string | null;
};
export type Member = {
  membership_id: number;
  username: string;
  telegram_user_id: number;
  state: MembershipState;
  last_error: string | null;
  updated_at: string;
};
export type MemberPage = { members: Member[]; next: string | null };
