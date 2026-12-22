import { spawn } from "node:child_process";
import path from "node:path";
import { expect, type Page, test } from "@playwright/test";
import {
  bind, confirm, env, fillRegistration, getJSON, invite, issueLink, login, newAccount, newName, newPassword, record,
  sendStart, signUp, texts
} from "./harness";

type Signal = { episode_id: string; revision: number; [field: string]: unknown };
type Row = { episode: string; revision: number; state: string; fields: [string, string][] };

const liveRows = (page: Page) => page.locator('tbody[data-testid^="signal-"][data-state="active"]');
const status = (page: Page) => page.getByTestId("stream-status");

// readRows reads every row in one step, so that they are of one moment.
const readRows = (page: Page) => page.locator('tbody[data-testid^="signal-"]').evaluateAll((bodies) =>
  bodies.map((body): Row => ({
    episode: body.getAttribute("data-testid")!.slice("signal-".length),
    revision: Number(body.getAttribute("data-revision")),
    state: body.getAttribute("data-state")!,
    fields: [...body.querySelectorAll("[data-field]")].map((field) => [field.getAttribute("data-field")!, field.textContent!])
  })));

const at = (signal: Signal, field: string) =>
  field.split(".").reduce<unknown>((value, key) => (value as Record<string, unknown>)[key], signal);

const field = (row: Row, name: string) => row.fields.find(([key]) => key === name)?.[1] ?? "";

// expectRowsEqualREST compares the open rows with GET /v1/signals digit for
// digit, once both show the same revisions.
async function expectRowsEqualREST(page: Page, preset: string, size: string) {
  let rows: Row[] = [];
  let signals: Signal[] = [];
  const versions = (list: [string, number][]) => list.map(([id, revision]) => `${id}@${revision}`).sort().join();
  await expect.poll(async () => {
    rows = await readRows(page);
    ({ signals } = await getJSON<{ signals: Signal[] }>(page,
      `/v1/signals?preset_version=${preset}&requested_quote=${size}`));
    return rows.length === 4 && rows.every((row) => row.fields.length > 10) &&
      versions(rows.map((row) => [row.episode, row.revision])) ===
      versions(signals.map((signal) => [signal.episode_id, signal.revision]));
  }, { message: "the table and REST show the same four revisions", intervals: [50], timeout: 30_000 }).toBe(true);
  for (const row of rows) {
    const signal = signals.find((item) => item.episode_id === row.episode)!;
    expect(signal.preset_version).toBe(preset);
    expect(row.fields).toEqual(row.fields.map(([name]) => [name, String(at(signal, name))]));
  }
}

test("1: an invitation registers one account and leaves no trace in the browser", async ({ page, context }) => {
  const invitation = invite("member", "api");
  const requested: string[] = [];
  page.on("request", (request) => requested.push(`${request.url()} ${request.headers().referer ?? ""}`));
  const username = newName("reader");
  const password = newPassword();
  await page.goto(`/#/register?invite=${invitation}`);
  await fillRegistration(page, username, password);
  await expect(page.getByTestId("registered")).toBeVisible();
  expect(page.url().includes(invitation), "the address still holds the invitation").toBe(false);
  await login(page, username, password);
  await expect(status(page)).toHaveAttribute("data-status", "live");

  const [cookie, ...others] = await context.cookies();
  expect(others).toHaveLength(0);
  expect({ name: cookie.name, secure: cookie.secure, httpOnly: cookie.httpOnly, path: cookie.path })
    .toEqual({ name: "__Host-arb_session", secure: true, httpOnly: true, path: "/" });
  expect(await page.evaluate(async () => ({
    local: localStorage.length, session: sessionStorage.length,
    databases: (await indexedDB.databases()).length, cookie: document.cookie
  }))).toEqual({ local: 0, session: 0, databases: 0, cookie: "" });
  expect(requested.length).toBeGreaterThan(5);
  expect(requested.some((line) => line.includes(invitation)), "a request URL holds the invitation").toBe(false);

  // Logging out ends the session on the server and clears the page.
  await expect(liveRows(page)).toHaveCount(4);
  await page.getByTestId("logout").click();
  await expect(page.getByTestId("login")).toBeVisible();
  await expect(page.getByTestId("signals-table")).toHaveCount(0);
  expect((await page.request.get("/v1/me")).status()).toBe(401);

  // The used invitation opens no second account.
  const second = newName("reader");
  await page.goto(`/#/register?invite=${invitation}`);
  await fillRegistration(page, second, newPassword());
  await expect(page.getByTestId("error")).toHaveText("Invitation is not usable.");
  await expect(page.getByTestId("register")).toBeVisible();
});

test("2: filters narrow the table and a preset change replaces it", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "api");
  await expect(liveRows(page)).toHaveCount(4);

  await page.getByTestId("filter-buy").selectOption("okx");
  await expect(liveRows(page)).toHaveCount(2);
  for (const row of await readRows(page)) {
    expect([field(row, "buy.venue"), field(row, "sell.venue")]).toContain("okx");
  }
  await page.getByTestId("filter-buy").selectOption("");
  await expect(liveRows(page)).toHaveCount(4);

  await page.getByTestId("filter-asset").selectOption("synthetic:ETH");
  await expect(liveRows(page)).toHaveCount(1);
  expect(field((await readRows(page))[0], "buy.base_asset_id")).toBe("synthetic:ETH");
  await page.getByTestId("filter-asset").selectOption("");

  // The ETH route returns about 4%, every BTC route less than 3.2%.
  await page.getByTestId("filter-return_on_purchase_cost_pct").fill("3.5");
  await expect(liveRows(page)).toHaveCount(1);
  await page.getByTestId("filter-return_on_purchase_cost_pct").fill("");
  await page.getByTestId("filter-net_profit_quote").fill("1000000");
  await expect(page.getByTestId("empty-state")).toHaveText("No active opportunity matches the filters.");
  await page.getByTestId("filter-net_profit_quote").fill("");
  await expect(liveRows(page)).toHaveCount(4);

  const openAll = async () => {
    for (const { episode } of await readRows(page)) {
      await page.getByTestId(`signal-${episode}`).getByRole("button", { name: "Details" }).click();
    }
  };
  await openAll();
  await expectRowsEqualREST(page, "fee-low", "100");
  const before = (await readRows(page)).map((row) => row.episode);
  const cheap = await page.getByTestId("fee-source").textContent();
  await page.screenshot({ path: path.join(env("CHANNELS_REPORT"), "signals-fee-low.png"), fullPage: true });

  const stream = page.waitForEvent("websocket", (socket) => socket.url().includes("preset_version=fee-high"));
  await page.getByTestId("preset").selectOption("fee-high");
  await stream;
  await expect(page.getByTestId("fee-source")).toContainText("flat 0.3% taker fee");
  expect(cheap).toContain("flat 0.05% taker fee");
  await expect(status(page)).toHaveAttribute("data-status", "live");
  await expect(liveRows(page)).toHaveCount(4);
  const after = (await readRows(page)).map((row) => row.episode);
  expect(after.filter((episode) => before.includes(episode)), "rows of the previous view").toEqual([]);
  await openAll();
  await expectRowsEqualREST(page, "fee-high", "100");

  const larger = page.waitForEvent("websocket", (socket) => socket.url().includes("requested_quote=500"));
  await page.getByTestId("size").selectOption("500");
  await larger;
  await expect(liveRows(page)).toHaveCount(4);
  await openAll();
  await expectRowsEqualREST(page, "fee-high", "500");

  // At this size some profits have one digit before the point and some have
  // two, so the order as text would differ from the order as numbers.
  const header = page.getByRole("columnheader", { name: "Net profit" });
  const profits = async () => (await readRows(page)).map((row) => Number(field(row, "net_profit_quote")));
  const ascending = (list: number[]) => list.length === 4 && list.every((value, i) => i === 0 || list[i - 1] < value);
  await header.getByRole("button").click();
  if (await header.getAttribute("aria-sort") !== "ascending") await header.getByRole("button").click();
  await expect(header).toHaveAttribute("aria-sort", "ascending");
  const sorted = await profits();
  expect(ascending(sorted), `ascending: ${sorted}`).toBe(true);
  expect(ascending([...sorted].map(String).sort().map(Number)), "the text order must differ").toBe(false);
  await header.getByRole("button").click();
  if (await header.getAttribute("aria-sort") !== "descending") await header.getByRole("button").click();
  await expect(header).toHaveAttribute("aria-sort", "descending");
  const reversed = await profits();
  expect(ascending(reversed.reverse()), `descending: ${reversed}`).toBe(true);

  // The choice is the account's, not the page's.
  await page.reload();
  await expect(page.getByTestId("preset")).toHaveValue("fee-high");
  await expect(page.getByTestId("size")).toHaveValue("500");
  await context.close();
});

test("3: a stopped venue's rows are withdrawn and return", async ({ browser }, info) => {
  const { page, context } = await signUp(browser, "member", "api");
  await expect(liveRows(page)).toHaveCount(4);
  const okx = Number(env("CHANNELS_OKX_PID"));
  const onOKX = async () => (await readRows(page)).filter((row) =>
    [field(row, "buy.venue"), field(row, "sell.venue")].includes("okx"));
  expect(await onOKX()).toHaveLength(2);
  process.kill(okx, "SIGSTOP");
  try {
    const stopped = Date.now();
    // The rows' own expiry, from the last revision before they go.
    const expiry = new Map<string, number>();
    // max_age_ms is 5 s; the engine's sweep and the delivery take the rest.
    await expect.poll(async () => {
      const { signals } = await getJSON<{ signals: Signal[] }>(page, "/v1/signals");
      for (const signal of signals) {
        if ([at(signal, "buy.venue"), at(signal, "sell.venue")].includes("okx")) {
          expiry.set(signal.episode_id, Number(signal.expires_at_ms));
        }
      }
      return onOKX();
    }, { intervals: [100], timeout: 7_000 }).toHaveLength(0);
    const { now_ms } = await getJSON<{ now_ms: number }>(page, "/v1/clock");
    info.annotations.push({ type: "withdrawn after ms", description: String(Date.now() - stopped) });
    // They went because they were too old, not because the venue stopped.
    expect(expiry.size).toBe(2);
    expect(now_ms).toBeGreaterThanOrEqual(Math.max(...expiry.values()));
    await expect(liveRows(page)).toHaveCount(2);
    await expect(status(page)).toHaveAttribute("data-status", "live");
    const { signals } = await getJSON<{ signals: Signal[] }>(page, "/v1/signals");
    expect(signals.map((signal) => signal.episode_id).sort())
      .toEqual((await readRows(page)).map((row) => row.episode).sort());
  } finally {
    process.kill(okx, "SIGCONT");
  }
  await expect(liveRows(page)).toHaveCount(4, { timeout: 30_000 });
  await context.close();
});

test("4: a key reads signals until it is revoked", async ({ browser }, info) => {
  const { page, context } = await signUp(browser, "member", "api");
  await page.goto("/#/keys");
  await page.getByTestId("key-name").fill("reader");
  await page.getByRole("button", { name: "Create key" }).click();
  const key = record("api-key", await page.getByTestId("key-secret").textContent() ?? "");
  const read = () => fetch(`${env("CHANNELS_API_URL")}/v1/signals`, { headers: { Authorization: `Bearer ${key}` } });
  const answer = await read();
  expect(answer.status).toBe(200);
  expect((await answer.json() as { signals: Signal[] }).signals).toHaveLength(4);

  // The key is shown once.
  await page.reload();
  const row = page.getByTestId("key-reader");
  await expect(row).toHaveAttribute("data-state", "active");
  await expect(page.getByTestId("key-secret")).toHaveCount(0);
  expect((await page.content()).includes(key), "the page still holds the key").toBe(false);

  const client = spawn(path.join(env("CHANNELS_BIN"), "wsclient"), ["-url", env("CHANNELS_API_URL")],
    { env: { ARB_API_KEY: key }, stdio: ["pipe", "pipe", "pipe"] });
  try {
    let output = "";
    client.stdout.on("data", (chunk) => { output += chunk; });
    client.stderr.on("data", (chunk) => { output += chunk; });
    await expect.poll(() => output).toContain("change cursor=");
    await confirm(page, "key-revoke", row);
    await expect(row).toHaveAttribute("data-state", "revoked");
    const revoked = Date.now();
    expect((await read()).status).toBe(401);
    await expect.poll(() => output, { intervals: [50], timeout: 5_000 }).toContain("closed code=4401");
    info.annotations.push({ type: "stream closed after ms", description: String(Date.now() - revoked) });
  } finally {
    client.kill();
  }
  await context.close();
});

test("5: only the intended Telegram account is linked", async ({ browser }) => {
  const alice = await signUp(browser, "member", "bot");
  const bob = await signUp(browser, "member", "bot");
  const [aliceAccount, bobAccount, stranger] = [newAccount(), newAccount(), newAccount()];
  const binding = (page: Page) => getJSON<{ state: string; telegram_user_id: number | null }>(page, "/v1/telegram/binding");
  const refused = expect.stringContaining("This link is invalid, expired or already used");
  for (const { page } of [alice, bob]) {
    await page.goto("/#/telegram");
    await expect(page.getByTestId("binding")).toHaveAttribute("data-state", "none");
  }
  const token = await issueLink(alice.page);

  // Updates are handled in order: once the made-up token is answered, the
  // group message before it has been handled too, and has changed nothing.
  await sendStart(aliceAccount, token, { id: -5001, type: "group", title: "QA group" });
  await sendStart(stranger, `arbt_${"A".repeat(43)}`);
  await expect.poll(() => texts(stranger)).toEqual([refused]);
  expect((await binding(alice.page)).state).toBe("none");
  expect(await texts(-5001)).toEqual([]);

  await sendStart(aliceAccount, token);
  await expect(alice.page.getByTestId("binding")).toHaveAttribute("data-state", "active");
  await expect(alice.page.getByTestId("binding-identity")).toHaveText(`@qa_${aliceAccount} (ID ${aliceAccount})`);
  await expect(alice.page.getByTestId("binding-link")).toHaveCount(0);

  // A replayed token links nobody else.
  await sendStart(bobAccount, token);
  await expect.poll(() => texts(bobAccount)).toEqual([refused]);
  expect((await binding(alice.page)).telegram_user_id).toBe(aliceAccount);

  // An account linked to one user cannot be taken over by another.
  await sendStart(aliceAccount, await issueLink(bob.page));
  await expect.poll(() => texts(aliceAccount)).toContainEqual(expect.stringContaining("already linked to another"));
  expect((await binding(bob.page)).state).toBe("none");
  expect((await binding(alice.page)).telegram_user_id).toBe(aliceAccount);

  await sendStart(bobAccount, await issueLink(bob.page));
  await expect(bob.page.getByTestId("binding-identity")).toContainText(String(bobAccount));

  await confirm(alice.page, "binding-unlink");
  await expect(alice.page.getByTestId("binding")).toHaveAttribute("data-state", "none");
  await alice.context.close();
  await bob.context.close();
});

test("the limit on binding links is explained", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "bot");
  await page.goto("/#/telegram");
  for (let i = 0; i < 5; i++) await issueLink(page);
  await page.getByTestId("binding-issue").click();
  await expect(page.getByTestId("error")).toHaveText(/^Too many requests\. Try again in \d+ s\.$/);
  await expect(page.getByTestId("binding-issue")).toBeDisabled();
  await context.close();
});

test("a second link replaces the linked account", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "bot");
  const first = await bind(page);
  const second = await bind(page);
  expect(second).not.toBe(first);
  await expect(page.getByTestId("binding-identity")).not.toContainText(String(first));
  await context.close();
});
