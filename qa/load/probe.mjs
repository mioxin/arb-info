// The browser of a load run: one page of the workspace that reports the first
// animation frame showing each revision of a signal.
//
//   node probe.mjs URL < SESSION
//
// The first line of standard input is the session token; the probe ends when
// the input is closed. Each line of standard output is one JSON event:
//
//   {"event":"live","at_ms":…}                  the table follows the stream
//   {"event":"shown","episode":…,"revision":…,"at_ms":…}
//   {"event":"gone","episode":…,"at_ms":…}      removed, or marked out of date
//
// The times are the page's Date.now(), the clock of this machine.
import { createRequire } from "node:module";
import { createInterface } from "node:readline";

// The workspace tests of stage 10 already install Playwright.
const { chromium } = createRequire(new URL("../channels/browser/package.json", import.meta.url))("@playwright/test");

const url = process.argv[2];
const input = createInterface({ input: process.stdin });
const ended = new Promise((resolve) => input.once("close", resolve));
const token = await new Promise((resolve) => input.once("line", resolve));

const browser = await chromium.launch({
  executablePath: process.env.LOAD_CHROMIUM_PATH || undefined,
  // A page in the background would get no frames at the full rate.
  args: ["--disable-background-timer-throttling", "--disable-renderer-backgrounding"]
});
let closing = false;
void ended.then(() => { closing = true; return browser.close(); });
const context = await browser.newContext({ ignoreHTTPSErrors: true, viewport: { width: 1440, height: 900 } });
await context.addCookies([{ name: "__Host-arb_session", value: token, url, secure: true, httpOnly: true, sameSite: "Lax" }]);

const page = await context.newPage();
await page.addInitScript(() => {
  const events = [];
  const shown = new Map(); // revision by episode
  window.takeEvents = () => events.splice(0);
  let live = false;
  const frame = () => {
    const at_ms = Date.now();
    if (!live && document.querySelector('[data-testid="stream-status"][data-status="live"]')) {
      live = true;
      events.push({ event: "live", at_ms });
    }
    const missing = new Set(shown.keys());
    for (const row of document.querySelectorAll('tbody[data-testid^="signal-"][data-state="active"]')) {
      const episode = row.dataset.testid.slice("signal-".length);
      const revision = Number(row.dataset.revision);
      missing.delete(episode);
      if (shown.get(episode) !== revision) {
        shown.set(episode, revision);
        events.push({ event: "shown", episode, revision, at_ms });
      }
    }
    for (const episode of missing) {
      shown.delete(episode);
      events.push({ event: "gone", episode, at_ms });
    }
    requestAnimationFrame(frame);
  };
  requestAnimationFrame(frame);
});

try {
  await page.goto(url);
  for (;;) {
    for (const event of await page.evaluate(() => window.takeEvents())) console.log(JSON.stringify(event));
    await page.waitForTimeout(250);
  }
} catch (error) {
  if (!closing) {
    await browser.close();
    throw error;
  }
}
