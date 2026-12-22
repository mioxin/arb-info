import {
  MutationCache, QueryCache, QueryClient, queryOptions, useQuery, useQueryClient
} from "@tanstack/react-query";
import type { Markets, Me, Preset, Settings } from "./types";

const requestTimeout = 15_000;

// ApiError is a request that did not succeed. status is 0 when no answer
// arrived; retryAt is when a Retry-After header allows the next attempt.
export class ApiError extends Error {
  readonly status: number;
  readonly retryAt: number | null;

  constructor(status: number, message: string, retryAt: number | null = null) {
    super(message);
    this.status = status;
    this.retryAt = retryAt;
  }
}

// noAnswer tells a server that cannot be reached or does not work from one
// that answered, be it with a refusal.
export const noAnswer = (error: unknown) =>
  error instanceof ApiError && (error.status === 0 || error.status >= 500);

// api calls the same-origin API with the session cookie. It never retries.
export async function api<T>(method: string, path: string, body?: unknown, signal?: AbortSignal,
  timeoutAfter = requestTimeout): Promise<T> {
  const timeout = AbortSignal.timeout(timeoutAfter);
  try {
    const response = await fetch(path, {
      method,
      cache: "no-store",
      headers: body === undefined ? undefined : { "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout
    });
    if (!response.ok) throw await refusal(response);
    return (response.status === 204 ? undefined : await response.json()) as T;
  } catch (error) {
    if (error instanceof ApiError || signal?.aborted) throw error;
    throw new ApiError(0, "");
  }
}

async function refusal(response: Response): Promise<ApiError> {
  const seconds = Number.parseInt(response.headers.get("Retry-After") ?? "", 10);
  const body = await response.json().catch(() => null) as { error?: unknown } | null;
  return new ApiError(
    response.status,
    typeof body?.error === "string" ? body.error : "",
    Number.isNaN(seconds) ? null : Date.now() + seconds * 1000
  );
}

// explain turns a failure into a sentence for the user. The API's own
// refusals (400, 404, 409, an unconfigured 503) name their reason.
export function explain(error: unknown): string {
  if (!(error instanceof ApiError)) return "Something went wrong. Reload the page and try again.";
  const reason = error.message && `${error.message[0].toUpperCase()}${error.message.slice(1)}.`;
  switch (error.status) {
    case 0: return "The server did not answer. Check your connection and try again.";
    case 401: return "Your session has ended. Log in again.";
    case 403: return "You do not have permission for this. An admin can grant it.";
    case 429: return "Too many requests.";
    case 503:
      return error.retryAt !== null || !reason ? "The service is temporarily unavailable." : reason;
  }
  if (error.status > 500) return "The service is temporarily unavailable.";
  return reason || `The server refused the request (${error.status}).`;
}

const transient = (error: unknown) =>
  error instanceof ApiError && (error.status === 0 || error.status === 429 || error.status > 500);

// A read waits this long at most for a Retry-After; a longer one is shown.
const maxRetryWait = 30_000;

export function retryDelay(failures: number, error: unknown): number {
  const backoff = Math.min(1000 * 2 ** failures, maxRetryWait);
  const wait = error instanceof ApiError && error.retryAt !== null ? error.retryAt - Date.now() : 0;
  return Math.max(backoff, wait);
}

// poll is a refetchInterval that never asks again before Retry-After.
export const poll = (interval: number) => (query: { state: { error: unknown } }) => {
  const { error } = query.state;
  return Math.max(interval, error instanceof ApiError && error.retryAt !== null ? error.retryAt - Date.now() : 0);
};

const meKey = ["me"];

// forgetUser drops everything cached for the user who was signed in.
function forgetUser(client: QueryClient) {
  client.removeQueries({ predicate: (query) => query.queryKey[0] !== meKey[0] });
  client.getMutationCache().clear();
}

// endSession returns to the login form; the pages unmount with their state.
export async function endSession(client: QueryClient) {
  await client.cancelQueries();
  client.setQueryData(meKey, null);
  forgetUser(client);
}

export function createQueryClient(): QueryClient {
  const onError = (error: unknown) => {
    if (error instanceof ApiError && error.status === 401) void endSession(client);
  };
  const client: QueryClient = new QueryClient({
    queryCache: new QueryCache({ onError }),
    mutationCache: new MutationCache({
      // A 401 of the login form means wrong credentials, not an ended session.
      onError: (error, _variables, _result, mutation) => {
        if (!mutation.meta?.anonymous) onError(error);
      }
    }),
    defaultOptions: {
      queries: {
        staleTime: 5_000,
        retry: (failures, error) =>
          failures < 3 && transient(error) && retryDelay(failures, error) <= maxRetryWait,
        retryDelay
      },
      // A change is sent once, now: never repeated, never queued offline.
      mutations: { retry: false, networkMode: "always" }
    }
  });
  return client;
}

// useMe reads the signed-in user, null without a session. The cookie is
// shared between tabs, so a focused tab checks who it belongs to now.
export function useMe() {
  const client = useQueryClient();
  return useQuery({
    queryKey: meKey,
    refetchOnWindowFocus: "always",
    queryFn: async ({ signal }) => {
      const me = await api<Me>("GET", "/v1/me", undefined, signal).catch((error: unknown) => {
        if (error instanceof ApiError && error.status === 401) return null;
        throw error;
      });
      const previous = client.getQueryData<Me | null>(meKey);
      if (previous && previous.user_id !== me?.user_id) forgetUser(client);
      return me;
    }
  });
}

// reloadMe reads the user after a login; it throws when that fails.
export const reloadMe = (client: QueryClient) =>
  client.refetchQueries({ queryKey: meKey }, { throwOnError: true });

export const settingsQuery = queryOptions({
  queryKey: ["settings"],
  queryFn: ({ signal }) => api<Settings>("GET", "/v1/settings", undefined, signal)
});
export const presetsQuery = queryOptions({
  queryKey: ["presets"],
  queryFn: ({ signal }) => api<Preset[]>("GET", "/v1/presets", undefined, signal)
});
export const marketsQuery = queryOptions({
  queryKey: ["markets"],
  queryFn: ({ signal }) => api<Markets>("GET", "/v1/markets", undefined, signal)
});
