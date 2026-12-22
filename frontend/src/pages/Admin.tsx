import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { Navigate, NavLink, useParams } from "react-router";
import { api, poll } from "../api";
import { Deliveries } from "../deliveries";
import { RuleEditor } from "../rules";
import type {
  Channel, Grant, Invitation, IssuedInvitation, Me, MemberPage, MembershipState, Role, User
} from "../types";
import { ActionButton, Checkboxes, Confirm, ConfirmButton, ErrorNote, LoadMore, OneTimeSecret, Time } from "../ui";

const grants = ["api", "bot", "channel"] as const satisfies readonly Grant[];

const sections: Record<string, [label: string, page: () => React.JSX.Element]> = {
  invitations: ["Invitations", Invitations],
  users: ["Users", Users],
  rules: ["Shared rules", SharedRules],
  channel: ["Channel", ChannelPage],
  deliveries: ["Deliveries", () => <Deliveries path="/v1/admin/deliveries" admin />]
};

export function Admin({ me }: { me: Me }) {
  const { section = "" } = useParams();
  if (me.role !== "admin") return <p className="note">This page is for admins.</p>;
  if (!Object.hasOwn(sections, section)) return <Navigate to="/admin/invitations" replace />;
  const [label, Page] = sections[section];
  return (
    <section>
      <nav className="tabs">
        {Object.entries(sections).map(([path, [name]]) => <NavLink key={path} to={`/admin/${path}`}>{name}</NavLink>)}
      </nav>
      <h1>{label}</h1>
      <Page />
    </section>
  );
}

function Invitations() {
  const client = useQueryClient();
  const invitations = useQuery({
    queryKey: ["invitations"],
    queryFn: ({ signal }) => api<Invitation[]>("GET", "/v1/admin/invitations", undefined, signal)
  });
  const reload = () => { void client.invalidateQueries({ queryKey: ["invitations"] }); };
  const [role, setRole] = useState<Role>("member");
  const [chosen, setChosen] = useState<Grant[]>([]);
  const [days, setDays] = useState("1");
  const [issued, setIssued] = useState<IssuedInvitation | null>(null);
  const create = useMutation({
    gcTime: 0,
    mutationFn: () => api<IssuedInvitation>("POST", "/v1/admin/invitations",
      { role, grants: chosen, ttl_seconds: Number(days) * 86_400 }),
    onSuccess: (invitation) => {
      setIssued(invitation);
      create.reset();
    },
    onSettled: reload
  });
  const revoke = useMutation({
    mutationFn: (id: string) => api("DELETE", `/v1/admin/invitations/${id}`),
    onSettled: reload
  });
  const submit = (event: FormEvent) => {
    event.preventDefault();
    create.mutate();
  };
  return (
    <>
      {issued && (
        <OneTimeSecret testid="invitation-link" onDismiss={() => setIssued(null)}
          value={`${location.origin}${location.pathname}#/register?invite=${issued.invitation}`}>
          Send this link to the new user. It works once and is not shown again.
        </OneTimeSecret>
      )}
      <form className="panel controls" onSubmit={submit}>
        <label>Role
          <select value={role} data-testid="invitation-role" onChange={(event) => setRole(event.target.value as Role)}>
            <option>member</option>
            <option>admin</option>
          </select>
        </label>
        <Checkboxes legend="Grants" options={grants} value={chosen} onChange={setChosen} />
        <label>Valid for
          <select value={days} onChange={(event) => setDays(event.target.value)}>
            <option value="1">1 day</option>
            <option value="7">7 days</option>
          </select>
        </label>
        <ActionButton type="submit" action={create}>Create invitation</ActionButton>
      </form>
      <ErrorNote error={create.error} mayExist="An invitation" />
      <ErrorNote error={revoke.error} />
      <ErrorNote error={invitations.error} onRetry={() => void invitations.refetch()} />
      {invitations.data?.length === 0 && <p className="empty">No invitations.</p>}
      {invitations.data && invitations.data.length > 0 && (
        <div className="scroll">
          <table>
            <thead><tr><th>Created</th><th>Role</th><th>Grants</th><th>Expires</th><th>Status</th><th /></tr></thead>
            <tbody>
              {invitations.data.map((invitation) => (
                <tr key={invitation.invitation_id} data-testid="invitation" data-id={invitation.invitation_id}
                  data-state={invitation.status}>
                  <td><Time value={invitation.created_at} /></td>
                  <td>{invitation.role}</td>
                  <td>{invitation.grants.join(", ") || "none"}</td>
                  <td><Time value={invitation.expires_at} /></td>
                  <td>{invitation.status}</td>
                  <td>
                    {invitation.status === "active" && (
                      <ConfirmButton action={revoke} testid="invitation-revoke"
                        onConfirm={() => revoke.mutate(invitation.invitation_id)}>Revoke</ConfirmButton>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

function Users() {
  const client = useQueryClient();
  const users = useQuery({
    queryKey: ["users"],
    queryFn: ({ signal }) => api<User[]>("GET", "/v1/admin/users", undefined, signal)
  });
  const change = useMutation({
    mutationFn: ({ method, path }: { method: string; path: string }) => api(method, `/v1/admin/users/${path}`),
    onSettled: () => { void client.invalidateQueries({ queryKey: ["users"] }); }
  });
  // Adding a grant back does not restore the keys or the membership that
  // its removal ended, so a removal is confirmed.
  const [removing, setRemoving] = useState<{ user: string; grant: Grant } | null>(null);
  return (
    <>
      <p className="description">
        Removing the api grant also revokes the user's API keys. Unlinking Telegram ends personal alerts and channel
        access.
      </p>
      <ErrorNote error={change.error} />
      <ErrorNote error={users.error} onRetry={() => void users.refetch()} />
      {users.data && (
        <div className="scroll">
          <table>
            <thead><tr><th>User</th><th>Role</th><th>Grants</th><th>Created</th><th>Status</th><th /></tr></thead>
            <tbody>
              {users.data.map((user) => (
                <tr key={user.user_id} data-testid={`user-${user.username}`} data-state={user.disabled_at ? "disabled" : "active"}>
                  <td>{user.username}</td>
                  <td>{user.role}</td>
                  <td>
                    {grants.map((grant) => (
                      <label key={grant} className="check">
                        <input type="checkbox" checked={user.grants.includes(grant)}
                          disabled={change.isPending || !!user.disabled_at}
                          onChange={(event) => {
                            if (event.target.checked) change.mutate({ method: "PUT", path: `${user.user_id}/grants/${grant}` });
                            else setRemoving({ user: user.user_id, grant });
                          }} />
                        {grant}
                      </label>
                    ))}
                    {removing?.user === user.user_id && (
                      <Confirm action={change} testid="grant-remove" onCancel={() => setRemoving(null)}
                        onConfirm={() => {
                          setRemoving(null);
                          change.mutate({ method: "DELETE", path: `${user.user_id}/grants/${removing.grant}` });
                        }}>Remove {removing.grant}</Confirm>
                    )}
                  </td>
                  <td><Time value={user.created_at} /></td>
                  <td>{user.disabled_at ? <>Disabled <Time value={user.disabled_at} /></> : "Active"}</td>
                  <td>
                    <ConfirmButton action={change} testid="user-unlink"
                      onConfirm={() => change.mutate({ method: "DELETE", path: `${user.user_id}/telegram` })}>
                      Unlink Telegram
                    </ConfirmButton>{" "}
                    {!user.disabled_at && (
                      <ConfirmButton action={change} testid="user-disable"
                        onConfirm={() => change.mutate({ method: "POST", path: `${user.user_id}/disable` })}>
                        Disable
                      </ConfirmButton>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

function SharedRules() {
  return (
    <>
      <p className="description">Alerts of these rules go to the private channel.</p>
      <RuleEditor path="/v1/admin/rules" canWrite />
    </>
  );
}

const senderText: Record<Channel["sender_state"], string> = {
  running: "The bot is running.",
  disabled: "The bot is not configured: nothing is sent.",
  halted: "Telegram rejected the bot token: nothing is sent until it works again."
};

function ChannelPage() {
  const client = useQueryClient();
  const channel = useQuery({
    queryKey: ["channel"],
    queryFn: ({ signal }) => api<Channel>("GET", "/v1/admin/telegram/channel", undefined, signal),
    refetchInterval: poll(3_000)
  });
  const [chatId, setChatId] = useState("");
  const set = useMutation({
    mutationFn: (channel_chat_id: number | null) =>
      api<Channel>("PUT", "/v1/admin/telegram/channel", { channel_chat_id }),
    onSuccess: (changed) => {
      setChatId("");
      client.setQueryData(["channel"], changed);
    },
    onSettled: () => { void client.invalidateQueries({ queryKey: ["channel"] }); }
  });
  const submit = (event: FormEvent) => {
    event.preventDefault();
    set.mutate(Number(chatId));
  };
  const current = channel.data;
  return (
    <>
      <ErrorNote error={channel.error} onRetry={() => void channel.refetch()} />
      {current && (
        <div className="panel">
          <p data-testid="sender" data-state={current.sender_state}
            className={current.sender_state === "running" ? "" : "bad"}>
            {senderText[current.sender_state]}{current.sender_error && ` Reason: ${current.sender_error}`}{" "}
            <small>Checked: <Time value={current.sender_checked_at} /></small>
          </p>
          {current.channel_chat_id === null ? <p>No channel is configured.</p> : (
            <>
              <p>Channel <strong>{current.channel_title ?? "(title not read yet)"}</strong>, chat ID {current.channel_chat_id}.</p>
              <p data-testid="channel-rights" className={current.rights_error ? "bad" : ""}
                data-state={current.rights_checked_at === null ? "unchecked" : current.rights_ok ? "ok" : "error"}>
                {current.rights_checked_at === null
                  ? "The bot's rights are being checked. Until they are confirmed, nobody can join and channel alerts wait."
                  : current.rights_ok ? "The bot has every right it needs."
                    : `Channel alerts are stopped: ${current.rights_error ?? "the bot lacks rights"}.`}
              </p>
            </>
          )}
          <form className="controls" onSubmit={submit}>
            <label>Channel chat ID
              <input required pattern="-[1-9][0-9]{0,15}" title="The channel's negative chat ID, such as -1001234567890"
                value={chatId} data-testid="channel-id" onChange={(event) => setChatId(event.target.value.trim())} />
            </label>
            <ActionButton type="submit" action={set}>Set channel</ActionButton>
            {current.channel_chat_id !== null && (
              <ConfirmButton action={set} testid="channel-clear" onConfirm={() => set.mutate(null)}>Clear</ConfirmButton>
            )}
          </form>
          <ErrorNote error={set.error} />
        </div>
      )}
      <h2>Members</h2>
      <Members />
    </>
  );
}

const memberText: Record<MembershipState, string> = {
  link_requested: "Link requested",
  link_issued: "Link issued",
  member: "Member",
  removing: "Being removed",
  revoke_failed: "Removal failed, being retried",
  removed: "Removed"
};

function Members() {
  const members = useInfiniteQuery({
    queryKey: ["members"],
    queryFn: ({ pageParam, signal }) => api<MemberPage>("GET",
      `/v1/admin/telegram/members${pageParam ? `?after=${encodeURIComponent(pageParam)}` : ""}`, undefined, signal),
    initialPageParam: null as string | null,
    getNextPageParam: (page) => page.next,
    refetchInterval: poll(5_000)
  });
  const list = members.data?.pages.flatMap((page) => page.members) ?? [];
  return (
    <>
      <ErrorNote error={members.error} onRetry={() => void members.refetch()} />
      {members.isSuccess && list.length === 0 && <p className="empty">Nobody has asked to join.</p>}
      {list.length > 0 && (
        <div className="scroll">
          <table>
            <thead><tr><th>User</th><th>Telegram ID</th><th>State</th><th>Changed</th></tr></thead>
            <tbody>
              {list.map((member) => (
                <tr key={member.membership_id} data-testid={`member-${member.username}`} data-state={member.state}
                  className={member.state === "revoke_failed" ? "alarm" : ""}>
                  <td>{member.username}</td>
                  <td>{member.telegram_user_id}</td>
                  <td>{memberText[member.state]}{member.last_error && <small>{member.last_error}</small>}</td>
                  <td><Time value={member.updated_at} /></td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      <LoadMore list={members} />
    </>
  );
}
