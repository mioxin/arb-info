import { useMutation } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router";
import { api } from "../api";
import { ActionButton, ErrorNote } from "../ui";

// Register reads the invitation from the URL fragment
// (#/register?invite=...), which browsers never send to a server. The token
// goes only into the registration request.
export function Register() {
  const [params] = useSearchParams();
  const invitation = params.get("invite") ?? "";
  const navigate = useNavigate();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [repeated, setRepeated] = useState("");
  const register = useMutation({
    meta: { anonymous: true },
    gcTime: 0,
    mutationFn: () => api("POST", "/v1/auth/register", { invitation, username, password }),
    // Replacing the entry drops the used token from the address and history.
    onSuccess: () => navigate("/", { replace: true, state: { registered: true } })
  });
  const submit = (event: FormEvent) => {
    event.preventDefault();
    register.mutate();
  };
  const mismatch = repeated !== "" && password !== repeated;
  if (!invitation) {
    return (
      <div className="panel narrow">
        <h1>Create an account</h1>
        <p className="note error" data-testid="error">
          This link has no invitation. Ask an admin for a complete invitation link.
        </p>
        <Link to="/">Log in</Link>
      </div>
    );
  }
  return (
    <form className="panel narrow" onSubmit={submit} data-testid="register">
      <h1>Create an account</h1>
      <label>Username
        <input required autoComplete="username" pattern="[a-zA-Z0-9._\-]{3,32}"
          title="3 to 32 letters, digits, dots, underscores or hyphens"
          value={username} onChange={(event) => setUsername(event.target.value)} />
      </label>
      <label>Password (at least 12 characters)
        <input required type="password" autoComplete="new-password" minLength={12} maxLength={128}
          value={password} onChange={(event) => setPassword(event.target.value)} />
      </label>
      <label>Repeat the password
        <input required type="password" autoComplete="new-password" value={repeated}
          onChange={(event) => setRepeated(event.target.value)} />
      </label>
      {mismatch && <p className="note error">The passwords differ.</p>}
      <ErrorNote error={register.error} />
      <ActionButton type="submit" action={register} disabled={mismatch}>Create account</ActionButton>
      <p className="muted">Already registered? <Link to="/">Log in</Link></p>
    </form>
  );
}
