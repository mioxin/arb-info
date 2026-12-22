import { execFileSync } from "node:child_process";
import { expect, type Page, test } from "@playwright/test";
import {
  bind, calls, confirm, control, env, getJSON, login, record, sendUpdate, signUp, texts
} from "./harness";

const rows = (page: Page, state: "active" | "stale") =>
  page.locator(`tbody[data-testid^="signal-"][data-state="${state}"]`);
const status = (page: Page) => page.getByTestId("stream-status");

async function saveRule(page: Page, threshold: string) {
  const form = page.getByTestId("rule-form");
  await form.getByTestId("rule-threshold").fill(threshold);
  await form.getByRole("button", { name: "Save rule" }).click();
  await expect(form).toHaveCount(0);
}

test("a skipped cursor starts again from a snapshot", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "api");
  let connections = 0;
  let dropped = 0;
  await page.routeWebSocket(/\/v1\/stream/, (socket) => {
    connections++;
    const server = socket.connectToServer();
    server.onMessage((message) => {
      if (!dropped && (JSON.parse(String(message)) as { type: string }).type === "stream.change.v1") {
        dropped++;
        return;
      }
      socket.send(message);
    });
  });
  await page.reload();
  await expect.poll(() => connections).toBe(2);
  expect(dropped).toBe(1);
  await expect(status(page)).toHaveAttribute("data-status", "live");
  await expect(rows(page, "active")).toHaveCount(4);
  await context.close();
});

test("rows are out of date while the connection is lost", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "api");
  await expect(rows(page, "active")).toHaveCount(4);
  await context.setOffline(true);
  await expect(status(page)).toHaveAttribute("data-status", "reconnecting");
  await expect(rows(page, "active")).toHaveCount(0);
  await expect(rows(page, "stale").first()).toContainText("Out of date");
  // Without the server the rows still expire.
  await expect(rows(page, "stale")).toHaveCount(0, { timeout: 8_000 });
  await context.setOffline(false);
  await expect(status(page)).toHaveAttribute("data-status", "live", { timeout: 35_000 });
  await expect(rows(page, "active")).toHaveCount(4);
  await context.close();
});

test("a connection that is open but silent is not shown as live", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "api");
  let dead = false;
  let connections = 0;
  await page.routeWebSocket(/\/v1\/stream/, (socket) => {
    connections++;
    if (dead) return; // accepted, but nothing ever arrives
    socket.connectToServer().onMessage((message) => { if (!dead) socket.send(message); });
  });
  let polls = 0;
  await page.route("**/v1/clock", (route) => {
    polls++;
    return route.abort("connectionfailed");
  });
  await page.reload();
  await expect(rows(page, "active")).toHaveCount(4);

  // The clock alone fails: the frames still prove the connection.
  await expect.poll(() => polls, { timeout: 40_000 }).toBeGreaterThanOrEqual(6);
  await expect(status(page)).toHaveAttribute("data-status", "live");
  expect(connections).toBe(1);

  // The clock works, and then the whole server goes silent.
  await page.unroute("**/v1/clock");
  await page.waitForResponse("**/v1/clock");
  await page.route("**/v1/clock", (route) => route.abort("connectionfailed"));
  dead = true;
  await expect(status(page)).toHaveAttribute("data-status", "reconnecting", { timeout: 20_000 });
  await expect(status(page)).toContainText("Connection lost.");
  await expect(rows(page, "active")).toHaveCount(0);

  dead = false;
  await page.unroute("**/v1/clock");
  await expect(status(page)).toHaveAttribute("data-status", "live", { timeout: 45_000 });
  await expect(rows(page, "active")).toHaveCount(4);
  await context.close();
});

test("a create whose answer is lost is explained and shown in the list", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "api,bot");
  // loseAnswer lets the server make the change and drops its answer.
  const loseAnswer = (path: string) => page.route(path, async (route) => {
    if (route.request().method() !== "POST") return route.fallback();
    const answer = await route.fetch();
    expect(answer.status()).toBe(201);
    const { secret } = await answer.json() as { secret?: string };
    if (secret) record("api-key", secret);
    await route.abort("connectionfailed");
  });
  await loseAnswer("**/v1/keys");
  await page.goto("/#/keys");
  await expect(page.getByText("No keys yet.")).toBeVisible();
  await page.getByTestId("key-name").fill("lost");
  await page.getByRole("button", { name: "Create key" }).click();
  await expect(page.getByTestId("error"))
    .toHaveText("The server did not confirm the change. A key may have been created: check the list before you try again.");
  await expect(page.getByTestId("key-lost")).toHaveAttribute("data-state", "active");

  await loseAnswer("**/v1/rules");
  await page.goto("/#/rules");
  await expect(page.getByText("No rules yet.")).toBeVisible();
  await page.getByTestId("rule-new").click();
  await page.getByTestId("rule-threshold").fill("1000000");
  await page.getByRole("button", { name: "Save rule" }).click();
  await expect(page.getByTestId("error")).toContainText("A rule may have been created");
  await expect(page.getByTestId("rule")).toHaveCount(1);
  await context.close();
});

test("the next user of the browser sees nothing of the previous one", async ({ browser }) => {
  const first = await signUp(browser, "member", "api,bot");
  const { page } = first;
  await page.goto("/#/keys");
  await page.getByTestId("key-name").fill("private");
  await page.getByRole("button", { name: "Create key" }).click();
  record("api-key", await page.getByTestId("key-secret").textContent() ?? "");
  await expect(page.getByTestId("key-private")).toBeVisible();
  await page.goto("/#/rules");
  await page.getByTestId("rule-new").click();
  await saveRule(page, "1000000");
  await expect(page.getByTestId("rule")).toHaveCount(1);

  // The second user has an account, made in a profile of their own.
  const second = await signUp(browser, "member", "api,bot");
  await second.context.close();
  await page.getByTestId("logout").click();
  await login(page, second.username, second.password);

  // The server's answers wait, so that only cached data could be shown.
  let release!: () => void;
  const released = new Promise<void>((resolve) => { release = resolve; });
  let asked = 0;
  for (const path of ["**/v1/rules", "**/v1/keys"]) {
    await page.route(path, async (route) => {
      asked++;
      await released;
      await route.continue();
    });
  }
  await page.goto("/#/keys");
  await expect(page.getByRole("heading", { name: "API keys" })).toBeVisible();
  await expect.poll(() => asked).toBeGreaterThanOrEqual(1);
  await expect(page.getByTestId("key-private")).toHaveCount(0);
  await expect(page.getByTestId("key-secret")).toHaveCount(0);
  await page.goto("/#/rules");
  await expect(page.getByRole("heading", { name: "Alert rules" })).toBeVisible();
  await expect(page.getByTestId("rule")).toHaveCount(0);
  release();
  await expect(page.getByText("No rules yet.")).toBeVisible();
  await page.goto("/#/keys");
  await expect(page.getByText("No keys yet.")).toBeVisible();
  await first.context.close();
});

test("rules send alerts and the log tells what became of each", async ({ browser }) => {
  const { page, context, username } = await signUp(browser, "member", "bot");
  const account = await bind(page);
  await page.goto("/#/rules");
  await expect(page.getByText("No rules yet.")).toBeVisible();

  // Telegram's answer to the first alert is lost.
  await control("fault", { method: "sendMessage", lost: true });
  await page.getByTestId("rule-new").click();
  await page.getByTestId("rule-form").getByLabel("synthetic:ETH").check();
  await saveRule(page, "0.01");
  await expect(page.getByTestId("rule")).toHaveAttribute("data-state", "valid");
  await page.goto("/#/telegram");
  const delivery = (state: string) => page.locator(`[data-testid="delivery"][data-state="${state}"]`);
  await expect(delivery("unknown")).toHaveCount(1);
  await expect(delivery("unknown")).toContainText("may or may not have arrived");

  // The edited rule sees a new crossing of the same route within its
  // interval, which must not alert.
  await page.goto("/#/rules");
  await page.getByTestId("rule").getByRole("button", { name: "Edit" }).click();
  await saveRule(page, "0.02");
  await expect(page.getByTestId("rule")).toContainText("≥ 0.02");

  // A new rule sends an alert, whose link opens the signal.
  await page.goto("/#/rules");
  await page.getByTestId("rule-new").click();
  await page.getByTestId("rule-form").getByLabel("synthetic:ETH").check();
  await saveRule(page, "0.03");
  await expect(page.getByTestId("rule")).toHaveCount(2);
  await page.goto("/#/telegram");
  await expect(delivery("sent")).toHaveCount(1);
  // The events that armed the new rule were matched with the edited one too.
  await expect(page.getByTestId("delivery")).toHaveCount(2);
  const link = (await texts(account)).at(-1)?.match(/https:\/\/\S+\/#\/signals\/[^\s"<]+/)?.[0] ?? "";
  expect(link.startsWith(`${env("CHANNELS_WEB_URL")}/#/signals/`), "the alert has a link to the signal").toBe(true);
  await page.goto(link);
  await expect(page.getByTestId(`signal-${link.split("/").at(-1)}`).getByText("Buy on binance")).toBeVisible();

  // A rule whose preset is gone is marked, and can be deleted.
  const [docker, ...compose] = env("CHANNELS_COMPOSE").split(" ");
  execFileSync(docker, [...compose, "exec", "-T", "postgres", "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", "arb",
    "-d", "arb", "-c", `UPDATE arb.notify_rules SET preset_version = 'retired' WHERE threshold = 0.03 AND owner_user_id =
      (SELECT user_id FROM arb.users WHERE username = '${username}')`], { stdio: "pipe" });
  await page.goto("/#/rules");
  await page.reload();
  const invalid = page.locator('[data-testid="rule"][data-state="invalid"]');
  await expect(invalid).toHaveCount(1);
  await confirm(page, "rule-delete", invalid);
  await expect(page.getByTestId("rule")).toHaveCount(1);
  await confirm(page, "rule-delete", page.getByTestId("rule"));
  await expect(page.getByText("No rules yet.")).toBeVisible();
  await context.close();
});

test("history filters by asset and pages back", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "api");
  // Small pages, so that a short run has more than one.
  await page.route("**/v1/history?*", (route) => route.continue({ url: `${route.request().url()}&limit=2` }));
  await page.goto("/#/history");
  const table = page.getByTestId("history-table");
  await expect(table.locator("tbody tr").first()).toBeVisible();
  await page.getByTestId("history-asset").selectOption("synthetic:ETH");
  const assets = table.locator('[data-kind="upsert"] [data-field="asset"]');
  await expect.poll(async () => [...new Set(await assets.allTextContents())]).toEqual(["synthetic:ETH"]);
  await expect(table.locator("tbody tr")).toHaveCount(2);
  const first = await table.locator("tbody tr").allTextContents();
  await page.getByTestId("load-more").click();
  await expect(table.locator("tbody tr")).toHaveCount(4);
  const both = await table.locator("tbody tr").allTextContents();
  expect(both.slice(0, 2)).toEqual(first);
  await context.close();
});

test("an admin manages access and the channel", async ({ browser }) => {
  const channel = -1009000000001;
  const admin = await signUp(browser, "admin", "api,bot,channel");
  const { page } = admin;

  // Invitations: one revoked, one used.
  const createInvitation = async (...grants: string[]) => {
    for (const grant of ["api", "bot", "channel"]) {
      await page.getByLabel(grant, { exact: true }).setChecked(grants.includes(grant));
    }
    await page.getByRole("button", { name: "Create invitation" }).click();
    const link = await page.getByTestId("invitation-link").textContent() ?? "";
    const invitation = record("invitation", link.split("invite=")[1]);
    expect(link.startsWith(`${env("CHANNELS_WEB_URL")}/#/register?invite=`)).toBe(true);
    await page.getByTestId("invitation-link-dismiss").click();
    await expect(page.getByTestId("invitation-link")).toHaveCount(0);
    return invitation;
  };
  await page.goto("/#/admin/invitations");
  const active = page.locator('[data-testid="invitation"][data-state="active"]');
  const initially = await active.count();
  await createInvitation("api");
  await expect(active).toHaveCount(initially + 1);
  const newest = page.getByTestId("invitation").first();
  const revokedID = await newest.getAttribute("data-id");
  await confirm(page, "invitation-revoke", newest);
  await expect(page.locator(`[data-testid="invitation"][data-id="${revokedID}"]`)).toHaveAttribute("data-state", "revoked");
  const invitation = await createInvitation("bot");
  const usedID = await active.first().getAttribute("data-id");
  const member = await signUp(browser, "member", "", invitation);
  await page.reload();
  await expect(page.locator(`[data-testid="invitation"][data-id="${usedID}"]`)).toHaveAttribute("data-state", "consumed");

  // Without the channel grant there is no way to join; the grant adds it.
  const account = await bind(member.page);
  await expect(member.page.getByTestId("channel")).toHaveAttribute("data-state", "none");
  await expect(member.page.getByTestId("channel-join")).toHaveCount(0);
  await page.goto("/#/admin/users");
  const user = page.getByTestId(`user-${member.username}`);
  await user.getByLabel("channel").click();
  await expect(user.getByLabel("channel")).toBeChecked();
  // Removing a grant takes a second step, which can be cancelled.
  await user.getByLabel("bot").click();
  await user.getByRole("button", { name: "Cancel" }).click();
  await expect(user.getByTestId("grant-remove-confirm")).toHaveCount(0);
  await expect(user.getByLabel("bot")).toBeChecked();
  await user.getByLabel("api").click();
  await expect(user.getByLabel("api")).toBeChecked();
  await user.getByLabel("api").click();
  await expect(user.getByTestId("grant-remove-confirm")).toHaveText("Confirm: Remove api");
  type Grants = { username: string; grants: string[] }[];
  const granted = async () => (await getJSON<Grants>(page, "/v1/admin/users"))
    .find((item) => item.username === member.username)?.grants.toSorted();
  expect(await granted(), "nothing is removed before the confirmation").toEqual(["api", "bot", "channel"]);
  await user.getByTestId("grant-remove-confirm").click();
  await expect(user.getByLabel("api")).not.toBeChecked();
  expect(await granted()).toEqual(["bot", "channel"]);
  await member.page.reload();

  // The bot lacks a right: the admin sees which, and a join is refused.
  await control("rights", {
    status: "administrator", can_post_messages: false, can_invite_users: true, can_restrict_members: true
  });
  await page.goto("/#/admin/channel");
  await expect(page.getByTestId("sender")).toHaveAttribute("data-state", "running");
  await page.getByTestId("channel-id").fill(String(channel));
  await page.getByRole("button", { name: "Set channel" }).click();
  await expect(page.getByTestId("channel-rights")).toHaveAttribute("data-state", "error");
  await member.page.getByTestId("channel-join").click();
  await expect(member.page.getByTestId("channel").getByTestId("error")).toBeVisible();
  expect(await calls("createChatInviteLink", channel)).toHaveLength(0);

  await control("rights", {
    status: "administrator", can_post_messages: true, can_invite_users: true, can_restrict_members: true
  });
  // Setting the channel again checks the rights now, not at the next minute.
  await confirm(page, "channel-clear");
  await expect(page.getByText("No channel is configured.")).toBeVisible();
  await page.getByTestId("channel-id").fill(String(channel));
  await page.getByRole("button", { name: "Set channel" }).click();
  await expect(page.getByTestId("channel-rights")).toHaveAttribute("data-state", "ok");

  await member.page.getByTestId("channel-join").click();
  await expect(member.page.getByTestId("channel-link")).toBeVisible();
  const invite_link = await member.page.getByTestId("channel-link").getAttribute("href");
  await sendUpdate({
    chat_join_request: {
      chat: { id: channel, type: "channel", title: "QA" }, user_chat_id: account, date: Math.floor(Date.now() / 1000),
      from: { id: account, is_bot: false, first_name: "QA" },
      invite_link: { invite_link, creator: { id: 1, is_bot: true, first_name: "QA" }, creates_join_request: true,
        is_primary: false, is_revoked: false }
    }
  });
  await expect(member.page.getByTestId("channel")).toHaveAttribute("data-state", "member");
  const membership = page.getByTestId(`member-${member.username}`);
  await expect(membership).toHaveAttribute("data-state", "member");

  // The channel cannot change while it has a member.
  await page.getByTestId("channel-id").fill(String(channel - 1));
  await page.getByRole("button", { name: "Set channel" }).click();
  await expect(page.getByTestId("error")).toBeVisible();
  expect((await getJSON<{ channel_chat_id: number }>(page, "/v1/admin/telegram/channel")).channel_chat_id).toBe(channel);

  // Unlinking the account ends the membership.
  await page.goto("/#/admin/users");
  await confirm(page, "user-unlink", user);
  await expect.poll(() => calls("banChatMember", channel)).toHaveLength(1);
  await page.goto("/#/admin/channel");
  await expect(membership).toHaveAttribute("data-state", "removed");

  // A disabled user is back at the login form within five seconds.
  await member.page.goto("/#/signals");
  await expect(rows(member.page, "active")).toHaveCount(4);
  await page.goto("/#/admin/users");
  await confirm(page, "user-disable", user);
  await expect(user).toHaveAttribute("data-state", "disabled");
  await expect(member.page.getByTestId("login")).toBeVisible({ timeout: 5_000 });
  await expect(member.page.getByTestId("signals-table")).toHaveCount(0);

  await page.goto("/#/admin/channel");
  await confirm(page, "channel-clear");
  await expect(page.getByText("No channel is configured.")).toBeVisible();
  await member.context.close();
  await admin.context.close();
});

test("a member has no admin pages", async ({ browser }) => {
  const { page, context } = await signUp(browser, "member", "api");
  await expect(page.getByRole("link", { name: "Admin" })).toHaveCount(0);
  await page.goto("/#/admin/users");
  await expect(page.getByText("This page is for admins.")).toBeVisible();
  expect((await page.request.get("/v1/admin/users")).status()).toBe(403);
  await context.close();
});
