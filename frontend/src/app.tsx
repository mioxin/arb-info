import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { createHashRouter, Navigate, NavLink, Outlet, useLocation, useOutletContext, useRouteError } from "react-router";
import { RouterProvider } from "react-router/dom";
import { ApiError, api, endSession, useMe } from "./api";
import { Admin } from "./pages/Admin";
import { History } from "./pages/History";
import { Keys } from "./pages/Keys";
import { Login } from "./pages/Login";
import { Register } from "./pages/Register";
import { Rules } from "./pages/Rules";
import { Signals } from "./pages/Signals";
import { Telegram } from "./pages/Telegram";
import type { Me } from "./types";
import { ActionButton, ErrorNote } from "./ui";

// Workspace is the session gate: without a session it shows the login form
// in place, so the address (an alert's link) survives the login.
function Workspace() {
  const me = useMe();
  const { state } = useLocation() as { state: { registered?: boolean } | null };
  if (me.data === undefined) {
    return (
      <main>
        <Brand />
        {me.error ? <ErrorNote error={me.error} onRetry={() => void me.refetch()} /> : <p className="muted">Loading…</p>}
      </main>
    );
  }
  if (me.data === null) {
    return (
      <main>
        <Brand />
        {state?.registered && <p className="note" data-testid="registered">Your account is ready. Log in to start.</p>}
        <Login />
      </main>
    );
  }
  // Another user is another workspace: nothing on the pages survives.
  return <Pages key={me.data.user_id} me={me.data} registered={state?.registered} />;
}

const Brand = () => <header><strong>ArbAnalytics</strong></header>;

function Pages({ me, registered }: { me: Me; registered?: boolean }) {
  const client = useQueryClient();
  // The page's address changes at once; the note about an account created
  // while this user is signed in stays until they leave.
  const [created] = useState(registered);
  const logout = useMutation({
    mutationFn: () => api("POST", "/v1/auth/logout"),
    onSuccess: () => endSession(client)
  });
  // A 401 has already ended the session through the mutation cache.
  const failed = logout.error instanceof ApiError && logout.error.status !== 401;
  return (
    <main>
      <header>
        <strong>ArbAnalytics</strong>
        <nav>
          <NavLink to="/signals">Signals</NavLink>
          <NavLink to="/history">History</NavLink>
          <NavLink to="/rules">Rules</NavLink>
          <NavLink to="/telegram">Telegram</NavLink>
          <NavLink to="/keys">API keys</NavLink>
          {me.role === "admin" && <NavLink to="/admin">Admin</NavLink>}
        </nav>
        <span>
          <span data-testid="username">{me.username}</span>{" "}
          <ActionButton action={logout} data-testid="logout" onClick={() => logout.mutate()}>Log out</ActionButton>
        </span>
      </header>
      {created && (
        <p className="note" data-testid="registered">
          The new account is ready. You are still logged in as {me.username}: log out to use it.
        </p>
      )}
      {failed && <ErrorNote error={logout.error} />}
      <Outlet context={me} />
    </main>
  );
}

const WithMe = ({ page: Page }: { page: (props: { me: Me }) => React.JSX.Element }) =>
  <Page me={useOutletContext<Me>()} />;

function Crash() {
  console.error(useRouteError());
  return (
    <main>
      <Brand />
      <p className="note error">This page failed. <button type="button" onClick={() => location.reload()}>Reload</button></p>
    </main>
  );
}

// Hash routing: the static server needs no fallback route, and an
// invitation in the fragment never reaches a server.
const router = createHashRouter([
  { path: "/register", element: <main><Brand /><Register /></main>, errorElement: <Crash /> },
  {
    path: "/",
    element: <Workspace />,
    errorElement: <Crash />,
    children: [
      { path: "signals/:episodeId?", element: <Signals /> },
      { path: "history", element: <History /> },
      { path: "rules", element: <WithMe page={Rules} /> },
      { path: "telegram", element: <WithMe page={Telegram} /> },
      { path: "keys", element: <WithMe page={Keys} /> },
      { path: "admin/:section?", element: <WithMe page={Admin} /> },
      { path: "*", element: <Navigate to="/signals" replace /> },
      { index: true, element: <Navigate to="/signals" replace /> }
    ]
  }
]);

export const App = () => <RouterProvider router={router} />;
