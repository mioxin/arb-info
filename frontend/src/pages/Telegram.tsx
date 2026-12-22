import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { api, poll } from "../api";
import { Deliveries } from "../deliveries";
import type { Binding, BindingLink, Me, Membership } from "../types";
import { ActionButton, ConfirmButton, ErrorNote, Time } from "../ui";

export function Telegram({ me }: { me: Me }) {
  return (
    <section>
      <h1>Telegram</h1>
      <Account me={me} />
      <PrivateChannel me={me} />
      <h2>Your alerts</h2>
      <Deliveries path="/v1/deliveries" />
    </section>
  );
}

// The contract's lifetime of a binding link. It is counted from the answer
// and not to expires_at, because the device's clock may be wrong.
const linkLifetime = 10 * 60_000;

function Account({ me }: { me: Me }) {
  const client = useQueryClient();
  // The link is a secret: it stays in this page's state until it is used,
  // expires or the page is left. replaces is the link time of the account
  // bound before, so a new binding is recognized.
  const [issued, setIssued] = useState<(BindingLink & { replaces: string | null }) | null>(null);
  const binding = useQuery({
    queryKey: ["binding"],
    queryFn: ({ signal }) => api<Binding>("GET", "/v1/telegram/binding", undefined, signal),
    refetchInterval: issued ? poll(2_000) : false
  });
  const issue = useMutation({
    gcTime: 0,
    mutationFn: () => api<BindingLink>("POST", "/v1/telegram/binding"),
    onSuccess: (link) => {
      setIssued({ ...link, replaces: binding.data?.bound_at ?? null });
      issue.reset();
    }
  });
  const unlink = useMutation({
    mutationFn: () => api("DELETE", "/v1/telegram/binding"),
    onSuccess: () => setIssued(null),
    // Unlinking also ends a pending link and the channel membership.
    onSettled: () => {
      void client.invalidateQueries({ queryKey: ["binding"] });
      void client.invalidateQueries({ queryKey: ["membership"] });
    }
  });
  const bound = binding.data;
  useEffect(() => {
    if (issued && bound?.state === "active" && bound.bound_at !== issued.replaces) setIssued(null);
  }, [issued, bound]);
  useEffect(() => {
    if (!issued) return;
    const timer = window.setTimeout(() => setIssued(null), linkLifetime);
    return () => window.clearTimeout(timer);
  }, [issued]);
  const allowed = me.grants.includes("bot");
  return (
    <div className="panel" data-testid="binding" data-state={bound?.state}>
      <h2>Your account</h2>
      <ErrorNote error={binding.error} onRetry={() => void binding.refetch()} />
      {bound?.state === "none" && <p>No Telegram account is linked.</p>}
      {bound && bound.state !== "none" && (
        <p>
          Linked to <strong data-testid="binding-identity">
            {bound.telegram_username ? `@${bound.telegram_username} ` : ""}(ID {bound.telegram_user_id})
          </strong> since <Time value={bound.bound_at} />.
        </p>
      )}
      {bound?.state === "blocked" && (
        <p className="note error">You blocked the bot, so alerts do not arrive. Open the bot in Telegram and press Start.</p>
      )}
      {issued && (
        <div className="note secret">
          <p>
            Open this link in the Telegram account that should receive alerts and press Start. It works once, until{" "}
            <Time value={issued.expires_at} />. Do not share it: whoever opens it first is linked to your account.
          </p>
          <p><a href={issued.link} target="_blank" rel="noreferrer" data-testid="binding-link">{issued.link}</a></p>
        </div>
      )}
      {!allowed && <p className="note">Your account has no bot access. Ask an admin for the bot grant to link Telegram.</p>}
      <ErrorNote error={issue.error ?? unlink.error} />
      <p>
        {allowed && (
          <ActionButton action={issue} data-testid="binding-issue" onClick={() => issue.mutate()}>
            {bound && bound.state !== "none" ? "Link another account" : "Link Telegram"}
          </ActionButton>
        )}{" "}
        {(issued || (bound && bound.state !== "none")) && (
          <ConfirmButton action={unlink} testid="binding-unlink" onConfirm={() => unlink.mutate()}>Unlink</ConfirmButton>
        )}
      </p>
    </div>
  );
}

const membershipText: Record<Membership["state"], string> = {
  none: "You have not asked to join the channel.",
  link_requested: "Your join link is being prepared.",
  link_issued: "Open the link from your linked Telegram account and send the join request. It is approved automatically.",
  member: "You are a member of the channel.",
  removing: "Your channel access has ended and is being removed.",
  revoke_failed: "Your channel access has ended. Its removal failed and is being retried.",
  removed: "You are no longer a member of the channel."
};

function PrivateChannel({ me }: { me: Me }) {
  const client = useQueryClient();
  const membership = useQuery({
    queryKey: ["membership"],
    queryFn: ({ signal }) => api<Membership>("GET", "/v1/telegram/channel/join", undefined, signal),
    refetchInterval: (query) =>
      ["link_requested", "link_issued", "removing", "revoke_failed"].includes(query.state.data?.state ?? "")
        ? poll(2_000)(query) : false
  });
  const join = useMutation({
    mutationFn: () => api<Membership>("POST", "/v1/telegram/channel/join"),
    onSuccess: (requested) => client.setQueryData(["membership"], requested),
    onSettled: () => { void client.invalidateQueries({ queryKey: ["membership"] }); }
  });
  const state = membership.data?.state;
  const allowed = me.grants.includes("channel");
  return (
    <div className="panel" data-testid="channel" data-state={state}>
      <h2>Private channel</h2>
      <ErrorNote error={membership.error} onRetry={() => void membership.refetch()} />
      {membership.data && <p>{membershipText[membership.data.state]}</p>}
      {membership.data?.invite_link && (
        <p>
          <a href={membership.data.invite_link} target="_blank" rel="noreferrer" data-testid="channel-link">
            Open the channel in Telegram
          </a> (until <Time value={membership.data.link_expires_at} />)
        </p>
      )}
      {membership.data?.last_error && <p className="note error">Last problem: {membership.data.last_error}</p>}
      {!allowed && <p className="note">Your account has no channel access. Ask an admin for the channel grant.</p>}
      <ErrorNote error={join.error} />
      {allowed && (state === "none" || state === "removed") && (
        <ActionButton action={join} data-testid="channel-join" onClick={() => join.mutate()}>Ask to join</ActionButton>
      )}
    </div>
  );
}
