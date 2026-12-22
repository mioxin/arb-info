import { useMutation, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { ApiError, api, reloadMe } from "../api";
import { ActionButton, ErrorNote } from "../ui";

export function Login() {
  const client = useQueryClient();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const login = useMutation({
    meta: { anonymous: true },
    gcTime: 0, // the password is not kept
    mutationFn: () => api("POST", "/v1/auth/login", { username, password }),
    onSuccess: () => reloadMe(client)
  });
  const submit = (event: FormEvent) => {
    event.preventDefault();
    login.mutate();
  };
  const wrong = login.error instanceof ApiError && login.error.status === 401;
  return (
    <form className="panel narrow" onSubmit={submit} data-testid="login">
      <h1>Log in</h1>
      <label>Username
        <input required autoComplete="username" value={username} onChange={(event) => setUsername(event.target.value)} />
      </label>
      <label>Password
        <input required type="password" autoComplete="current-password" value={password}
          onChange={(event) => setPassword(event.target.value)} />
      </label>
      {wrong
        ? <p className="note error" role="alert" data-testid="error">Wrong username or password.</p>
        : <ErrorNote error={login.error} />}
      <ActionButton type="submit" action={login}>Log in</ActionButton>
      <p className="muted">New accounts need an invitation link from an admin.</p>
    </form>
  );
}
