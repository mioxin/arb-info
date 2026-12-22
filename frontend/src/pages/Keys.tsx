import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { api } from "../api";
import type { IssuedKey, Key, Me, Scope } from "../types";
import { ActionButton, Checkboxes, ConfirmButton, ErrorNote, OneTimeSecret, Time } from "../ui";

export function Keys({ me }: { me: Me }) {
  const client = useQueryClient();
  const keys = useQuery({
    queryKey: ["keys"],
    queryFn: ({ signal }) => api<Key[]>("GET", "/v1/keys", undefined, signal)
  });
  const reload = () => { void client.invalidateQueries({ queryKey: ["keys"] }); };
  // The secret stays in this page's state only: it is shown once and is
  // gone when the page is left or the note is dismissed.
  const [issued, setIssued] = useState<IssuedKey | null>(null);
  const [name, setName] = useState("");
  const [scopes, setScopes] = useState<Scope[]>(["read"]);
  const issue = useMutation({
    gcTime: 0,
    mutationFn: (path: string) => api<IssuedKey>("POST", path, path === "/v1/keys" ? { name, scopes } : undefined),
    onSuccess: (key, path) => {
      setIssued(key);
      if (path === "/v1/keys") setName("");
      issue.reset();
    },
    onSettled: reload
  });
  const revoke = useMutation({
    mutationFn: (id: string) => api("DELETE", `/v1/keys/${id}`),
    onSettled: reload
  });
  const submit = (event: FormEvent) => {
    event.preventDefault();
    issue.mutate("/v1/keys");
  };
  const allowed = me.grants.includes("api");
  return (
    <section>
      <h1>API keys</h1>
      <p className="description">
        A key lets a program read signals and, with the settings scope, manage your view and alert rules.
      </p>
      {issued && (
        <OneTimeSecret value={issued.secret} testid="key-secret" onDismiss={() => setIssued(null)}>
          Copy the key “{issued.name}” now. It is not shown again.
        </OneTimeSecret>
      )}
      {allowed ? (
        <form className="panel controls" onSubmit={submit}>
          <label>Name
            <input required value={name} data-testid="key-name"
              onChange={(event) => {
                // The API counts bytes, not letters.
                const bytes = new TextEncoder().encode(event.target.value).length;
                event.target.setCustomValidity(bytes > 64 ? "This name is too long. Shorten it." : "");
                setName(event.target.value);
              }} />
          </label>
          <Checkboxes legend="Scopes" options={["read", "settings"] as const} value={scopes} onChange={setScopes} />
          <ActionButton type="submit" action={issue} disabled={scopes.length === 0}>Create key</ActionButton>
        </form>
      ) : <p className="note">Your account has no API access. Ask an admin for the api grant to create keys.</p>}
      <ErrorNote error={issue.error} mayExist="A key" />
      <ErrorNote error={revoke.error} />
      <ErrorNote error={keys.error} onRetry={() => void keys.refetch()} />
      {keys.data?.length === 0 && <p className="empty">No keys yet.</p>}
      {keys.data && keys.data.length > 0 && (
        <div className="scroll">
          <table>
            <thead><tr><th>Name</th><th>Scopes</th><th>Created</th><th>Last used</th><th>Status</th><th /></tr></thead>
            <tbody>
              {keys.data.map((key) => (
                <tr key={key.key_id} data-testid={`key-${key.name}`} data-state={key.revoked_at ? "revoked" : "active"}>
                  <td>{key.name}</td>
                  <td>{key.scopes.join(", ")}</td>
                  <td><Time value={key.created_at} /></td>
                  <td><Time value={key.last_used_at} /></td>
                  <td>{key.revoked_at ? <>Revoked <Time value={key.revoked_at} /></> : "Active"}</td>
                  <td>
                    {!key.revoked_at && (
                      <>
                        {allowed && (
                          <ConfirmButton action={issue} testid="key-rotate"
                            onConfirm={() => issue.mutate(`/v1/keys/${key.key_id}/rotate`)}>Replace</ConfirmButton>
                        )}{" "}
                        <ConfirmButton action={revoke} testid="key-revoke"
                          onConfirm={() => revoke.mutate(key.key_id)}>Revoke</ConfirmButton>
                      </>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}
