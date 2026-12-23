import { expect, test } from "@playwright/test";

test("renders and withdraws the signal on desktop and mobile", async ({ browser, page }, testInfo) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  const mobile = await browser.newPage({ viewport: { width: 390, height: 844 } });
  try {
    // cutStream closes the page's socket for good: every later one goes to an
    // endpoint that refuses the upgrade, so no server message can arrive.
    type SliceWindow = { WebSocket: typeof WebSocket; __cutStream: () => void };
    const trackSocket = () => {
      const slice = window as unknown as SliceWindow;
      const OriginalWebSocket = window.WebSocket;
      let current: WebSocket | undefined;
      let cut = false;
      slice.WebSocket = function (url: string | URL) {
        current = new OriginalWebSocket(cut ? new URL("/v1/state", url) : url);
        return current;
      } as unknown as typeof WebSocket;
      slice.WebSocket.prototype = OriginalWebSocket.prototype;
      slice.__cutStream = () => {
        cut = true;
        current?.close();
      };
    };
    const cutStream = (target: typeof page) =>
      target.evaluate(() => (window as unknown as SliceWindow).__cutStream());
    await page.addInitScript(trackSocket);
    await mobile.addInitScript(trackSocket);
    // The first episode shows each of its two revisions for only 0.6 s, less
    // than a slow machine needs for a few steps. Every page therefore records
    // each row and each empty table it renders, and the test reads the record.
    type Row = { id: string; revision: string; text: string };
    type RecordingWindow = { __rows: Row[] };
    const recordRows = () => {
      const rows: Row[] = [];
      (window as unknown as RecordingWindow).__rows = rows;
      new MutationObserver(() => {
        for (const row of document.querySelectorAll<HTMLElement>('[data-testid^="signal-"], [data-testid="empty-state"]')) {
          rows.push({
            id: row.dataset.testid ?? "",
            revision: row.dataset.revision ?? "",
            text: row.textContent ?? ""
          });
        }
      }).observe(document, { attributes: true, characterData: true, childList: true, subtree: true });
    };
    await page.addInitScript(recordRows);
    await mobile.addInitScript(recordRows);
    const rendered = (target: typeof page, id: string, revision: string, ...texts: string[]) =>
      expect.poll(() => target.evaluate(
        ([wantId, wantRevision, ...wantTexts]) => (window as unknown as RecordingWindow).__rows.some((row) =>
          row.id === wantId && row.revision === wantRevision && wantTexts.every((text) => row.text.includes(text))),
        [id, revision, ...texts]
      ), { message: `${id} revision ${revision} shows ${texts.join(", ")}`, timeout: 90000 }).toBe(true);
    let releaseClock!: () => void;
    const hangingClock = new Promise<void>((resolve) => { releaseClock = resolve; });
    await page.route("**/v1/clock", async (route) => {
      await hangingClock;
      try {
        await route.abort();
      } catch {
        // The request may already have been handled when the route is replaced.
      }
    });
    await Promise.all([page.goto("/"), mobile.goto("/")]);
    // A page that connects after the start could miss the first revision.
    await Promise.all([page, mobile].map((target) =>
      expect(target.getByTestId("stream-status")).toHaveAttribute("data-status", "live", { timeout: 30000 })));
    await page.evaluate(async () => {
      const response = await fetch("/v1/start", { method: "POST" });
      if (!response.ok) throw new Error(`start status ${response.status}`);
    });

    const firstEpisode = "signal-binance-buy-bybit-sell-1020-1";
    for (const target of [page, mobile]) {
      await rendered(target, firstEpisode, "1", "synthetic:BTC", "binance", "bybit", "1.798 USDT", "1.7962038%");
      await rendered(target, firstEpisode, "2", "1.2972028%");
      await expect(target.getByTestId(firstEpisode)).toBeHidden({ timeout: 90000 });
    }

    const newEpisode = "signal-binance-buy-bybit-sell-1100-2";
    const newEpisodeCard = page.getByTestId(newEpisode);
    const newMobileEpisodeCard = mobile.getByTestId(newEpisode);
    await expect(newEpisodeCard).toBeVisible({ timeout: 90000 });
    await expect(newMobileEpisodeCard).toBeVisible({ timeout: 90000 });
    // Fees and the revision are in the expandable card. This episode stays for
    // 24 s, until it expires.
    await newEpisodeCard.getByRole("button", { name: "Details" }).click();
    await expect(newEpisodeCard).toContainText("synthetic:USDT");
    await expect(newEpisodeCard).toContainText("revision 1");
    // The first episode was withdrawn before the second one appeared, and
    // nothing else was shown.
    for (const target of [page, mobile]) {
      const ids = await target.evaluate(() => (window as unknown as RecordingWindow).__rows.map((row) => row.id));
      const between = ids.slice(ids.lastIndexOf(firstEpisode) + 1, ids.indexOf(newEpisode));
      expect(new Set(between)).toEqual(new Set(["empty-state"]));
      expect(new Set(ids)).toEqual(new Set(["empty-state", firstEpisode, newEpisode]));
    }
    releaseClock();
    await page.unroute("**/v1/clock");
    await page.route("**/v1/clock", (route) => route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ now_ms: 1100 })
    }));
    await mobile.screenshot({
      path: testInfo.outputPath("signal-mobile.png"),
      fullPage: true
    });
    await page.screenshot({
      path: testInfo.outputPath("signal-desktop.png"),
      fullPage: true
    });

    await mobile.route("**/v1/clock", (route) => route.abort());
    // The rows outlive the connection, marked out of date, and then expire by
    // the page's own clock.
    await Promise.all([cutStream(page), cutStream(mobile)]);
    await Promise.all([
      expect(newEpisodeCard).toHaveAttribute("data-state", "stale"),
      expect(newMobileEpisodeCard).toHaveAttribute("data-state", "stale")
    ]);
    await Promise.all([
      expect(newEpisodeCard).toBeHidden({ timeout: 60000 }),
      expect(newMobileEpisodeCard).toBeHidden({ timeout: 60000 })
    ]);
    await expect(page.getByTestId("empty-state")).toBeVisible();
    await expect(mobile.getByTestId("empty-state")).toBeVisible();
    await expect(page.getByTestId("stream-status")).toHaveAttribute("data-status", "reconnecting");
    await expect(mobile.getByTestId("stream-status")).toHaveAttribute("data-status", "reconnecting");
  } finally {
    await mobile.close();
  }
});
