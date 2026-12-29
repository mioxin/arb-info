import { writeFileSync } from "node:fs";
import path from "node:path";
import { expect, test } from "@playwright/test";
import { env, getJSON, record, signUp } from "./harness";

type Signal = { episode_id: string; revision: number };

// The scenarios of make qa-channels cover the page itself. This one shows that
// the page, the API and its stream work behind the ingress of a cluster.
test("a signal reaches the browser, and its stream lives on", async ({ browser }) => {
  const { page, context, username, password } = await signUp(browser, "member", "api");
  const refused: string[] = [];
  page.on("console", (message) => {
    if (message.text().includes("Content Security Policy")) refused.push(message.text());
  });
  const rows = page.locator('tbody[data-testid^="signal-"][data-state="active"]');
  await expect(page.getByTestId("stream-status")).toHaveAttribute("data-status", "live");
  await expect(rows).toHaveCount(4, { timeout: 60_000 });

  // One row shows the revision that REST has at the same time.
  const row = rows.first();
  await expect.poll(async () => {
    const { signals } = await getJSON<{ signals: Signal[] }>(page, "/v1/signals");
    const shown = [await row.getAttribute("data-testid"), await row.getAttribute("data-revision")].join("@");
    return signals.some((signal) => `signal-${signal.episode_id}@${signal.revision}` === shown);
  }, { intervals: [50], timeout: 30_000 }).toBe(true);

  // A stream that starts now outlives the limit of 60 s that Traefik sets for
  // reading a request. The page opens a new one after a loss, so count them.
  let opened = 0;
  let closed = 0;
  let received = 0;
  page.on("websocket", (socket) => {
    opened++;
    socket.on("close", () => closed++);
    socket.on("framereceived", () => { received = Date.now(); });
  });
  const document = await page.reload();
  const answers = { page: await document?.allHeaders(), api: (await page.request.get("/v1/clock")).headers() };
  for (const [name, headers] of Object.entries(answers)) {
    expect(headers, name).toMatchObject({
      "content-security-policy": expect.stringMatching(/default-src 'none';.*frame-ancestors 'none'/),
      "referrer-policy": "same-origin",
      "strict-transport-security": "max-age=2592000",
      "x-content-type-options": "nosniff",
    });
  }
  await expect(rows).toHaveCount(4);
  await page.waitForTimeout(80_000);
  expect({ opened, closed }).toEqual({ opened: 1, closed: 0 });
  expect(Date.now() - received, "ms since the last frame").toBeLessThan(10_000);
  expect(refused, "the page needs nothing that the policy refuses").toEqual([]);

  // For the later scenarios of run.sh: the login, a key and a saved view that
  // must outlive every upgrade. The file lies next to the secrets.
  const saved = await page.request.put("/v1/settings", { data: { preset_version: "fee-low", requested_quote: "500" } });
  expect(saved.status()).toBe(200);
  const key = await page.request.post("/v1/keys", { data: { name: "qa", scopes: ["read"] } });
  expect(key.status()).toBe(201);
  record("api-key", (await key.json() as { secret: string }).secret);
  writeFileSync(path.join(path.dirname(env("CHANNELS_SECRETS")), "member.json"), JSON.stringify({ username, password }), { mode: 0o600 });
  await context.close();
});
