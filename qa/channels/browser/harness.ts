import { execFileSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import { appendFileSync } from "node:fs";
import path from "node:path";
import { type Browser, type BrowserContext, expect, type Page } from "@playwright/test";

export function env(name: string): string {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is not set; run make qa-channels`);
  return value;
}

type Secret = "password" | "invitation" | "session" | "api-key" | "binding-token";

// record adds a value to the leak scan of run.sh. Call it as soon as the
// value is known.
export function record(kind: Secret, value: string): string {
  if (!value) throw new Error(`empty ${kind}`);
  appendFileSync(env("CHANNELS_SECRETS"), `${kind} ${value}\n`);
  return value;
}

// invite creates an invitation with the operator's command.
export function invite(role: "admin" | "member", grants: string): string {
  const output = execFileSync(path.join(env("CHANNELS_BIN"), "accessctl"), ["invite", "-role", role, "-grants", grants],
    { encoding: "utf8" });
  return record("invitation", output.trim().split("\n")[1]);
}

let created = 0;
export const newName = (prefix: string) => `${prefix}-${Date.now().toString(36)}${created++}`;
export const newPassword = () => record("password", randomBytes(12).toString("hex"));

export async function fillRegistration(page: Page, username: string, password: string) {
  const form = page.getByTestId("register");
  await form.getByLabel("Username").fill(username);
  await form.getByLabel("Password (at least").fill(password);
  await form.getByLabel("Repeat the password").fill(password);
  await form.getByRole("button", { name: "Create account" }).click();
}

export async function login(page: Page, username: string, password: string) {
  const form = page.getByTestId("login");
  await form.getByLabel("Username").fill(username);
  await form.getByLabel("Password").fill(password);
  await form.getByRole("button", { name: "Log in" }).click();
  await expect(page.getByTestId("username")).toHaveText(username);
  const session = (await page.context().cookies()).find((cookie) => cookie.name === "__Host-arb_session");
  record("session", session?.value ?? "");
}

export type Session = { context: BrowserContext; page: Page; username: string; password: string };

// signUp registers and logs in a new user in a browser profile of their own.
export async function signUp(browser: Browser, role: "admin" | "member", grants: string,
  invitation = invite(role, grants)): Promise<Session> {
  const context = await browser.newContext();
  const page = await context.newPage();
  const username = newName(role);
  const password = newPassword();
  await page.goto(`/#/register?invite=${invitation}`);
  await fillRegistration(page, username, password);
  await login(page, username, password);
  return { context, page, username, password };
}

export async function getJSON<T>(page: Page, url: string): Promise<T> {
  const response = await page.request.get(url);
  expect(response.status(), url).toBe(200);
  return await response.json() as T;
}

// Telegram double.

export async function control(name: string, body: unknown) {
  const response = await fetch(`${env("CHANNELS_TELEGRAM_URL")}/control/${name}`,
    { method: "POST", body: JSON.stringify(body) });
  expect(response.status, `control/${name}`).toBe(204);
}

type Call = { method: string; chat_id?: number; user_id?: number; text?: string };

export async function calls(method: string, chat: number): Promise<Call[]> {
  const response = await fetch(`${env("CHANNELS_TELEGRAM_URL")}/control/calls`);
  return (await response.json() as Call[]).filter((call) => call.method === method && call.chat_id === chat);
}

export const texts = async (chat: number) => (await calls("sendMessage", chat)).map((call) => call.text ?? "");

let update = Date.now();
export const sendUpdate = (content: object) => control("update", { update_id: update++, ...content });

let account = 7_000_000 + Math.floor(Math.random() * 1_000_000);
export const newAccount = () => ++account;

export const sendStart = (from: number, token: string, chat: object = { id: from, type: "private" }) => sendUpdate({
  message: {
    message_id: update, date: Math.floor(Date.now() / 1000), chat, text: `/start ${token}`,
    from: { id: from, is_bot: false, first_name: "QA", username: `qa_${from}` },
    entities: [{ type: "bot_command", offset: 0, length: 6 }]
  }
});

// issueLink presses the link button and returns the token of the deep link.
export async function issueLink(page: Page): Promise<string> {
  const shown = page.getByTestId("binding-link");
  const previous = await shown.count() ? await shown.getAttribute("href") : null;
  await page.getByTestId("binding-issue").click();
  await expect(shown).toBeVisible();
  if (previous) await expect(shown).not.toHaveAttribute("href", previous);
  const link = new URL(await shown.getAttribute("href") ?? "");
  const token = record("binding-token", link.searchParams.get("start") ?? "");
  expect(link.origin + link.pathname).toBe("https://t.me/qa_bot");
  return token;
}

// bind links a new Telegram account through the interface and returns its ID.
export async function bind(page: Page): Promise<number> {
  const id = newAccount();
  await page.goto("/#/telegram");
  await sendStart(id, await issueLink(page));
  await expect(page.getByTestId("binding-identity")).toContainText(String(id));
  await expect.poll(() => texts(id)).toContainEqual(expect.stringContaining("Linked to ArbAnalytics user"));
  return id;
}

export const confirm = async (page: Page, testid: string, within = page.locator("body")) => {
  await within.getByTestId(testid).click();
  await within.getByTestId(`${testid}-confirm`).click();
};
