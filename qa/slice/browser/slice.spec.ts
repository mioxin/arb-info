import { expect, test } from "@playwright/test";

test("renders and withdraws the signal on desktop and mobile", async ({ browser, page }, testInfo) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  const mobile = await browser.newPage({ viewport: { width: 390, height: 844 } });
  try {
    const trackSocket = () => {
      const OriginalWebSocket = window.WebSocket;
      (window as unknown as { WebSocket: typeof WebSocket }).WebSocket = function (...args: ConstructorParameters<typeof WebSocket>) {
        const socket = new OriginalWebSocket(...args);
        (window as unknown as { __sliceSocket?: WebSocket }).__sliceSocket = socket;
        return socket;
      } as unknown as typeof WebSocket;
      (window as unknown as { WebSocket: typeof WebSocket }).WebSocket.prototype = OriginalWebSocket.prototype;
    };
    await page.addInitScript(trackSocket);
    await mobile.addInitScript(trackSocket);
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
    await page.evaluate(async () => {
      const response = await fetch("/v1/start", { method: "POST" });
      if (!response.ok) throw new Error(`start status ${response.status}`);
    });

    const desktopCard = page.locator('[data-testid^="signal-"]');
    const mobileCard = mobile.locator('[data-testid^="signal-"]');
    const firstEpisodeCard = page.locator('[data-testid="signal-binance-buy-bybit-sell-1020-1"]');
    const firstMobileEpisodeCard = mobile.locator('[data-testid="signal-binance-buy-bybit-sell-1020-1"]');
    await Promise.all([
      expect(desktopCard).toBeVisible({ timeout: 90000 }),
      expect(mobileCard).toBeVisible({ timeout: 90000 })
    ]);
    await expect(firstEpisodeCard).toBeVisible();
    await expect(firstMobileEpisodeCard).toBeVisible();

    await expect(desktopCard).toContainText("binance");
    await expect(desktopCard).toContainText("bybit");
    await expect(desktopCard).toContainText("1.798 USDT");
    await expect(desktopCard).toContainText("1.7962038%");
    await expect(desktopCard).toContainText("synthetic:BTC");
    await expect(desktopCard).toContainText("synthetic:USDT");
    await expect(mobileCard).toContainText("1.798 USDT");
    await expect(firstEpisodeCard).toContainText("1.2972028%", { timeout: 90000 });
    await expect(firstMobileEpisodeCard).toContainText("1.2972028%", { timeout: 90000 });
    await expect(firstEpisodeCard).toContainText("revision 2");
    await page.screenshot({
      path: testInfo.outputPath("signal-recomputed.png"),
      fullPage: true
    });
    await expect(firstEpisodeCard).toBeHidden({ timeout: 90000 });
    await expect(firstMobileEpisodeCard).toBeHidden({ timeout: 90000 });
    await expect(page.getByTestId("empty-state")).toBeVisible();
    await expect(mobile.getByTestId("empty-state")).toBeVisible();
    await page.screenshot({
      path: testInfo.outputPath("signal-withdrawn.png"),
      fullPage: true
    });
    const newEpisodeCard = page.locator('[data-testid="signal-binance-buy-bybit-sell-1100-2"]');
    const newMobileEpisodeCard = mobile.locator('[data-testid="signal-binance-buy-bybit-sell-1100-2"]');
    await expect(newEpisodeCard).toBeVisible({ timeout: 90000 });
    await expect(newMobileEpisodeCard).toBeVisible({ timeout: 90000 });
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
    await page.evaluate(() => (window as unknown as { __sliceSocket?: WebSocket }).__sliceSocket?.close());
    await mobile.evaluate(() => (window as unknown as { __sliceSocket?: WebSocket }).__sliceSocket?.close());
    await Promise.all([
      expect(newEpisodeCard).toBeHidden({ timeout: 60000 }),
      expect(newMobileEpisodeCard).toBeHidden({ timeout: 60000 })
    ]);
    await expect(page.getByTestId("empty-state")).toBeVisible();
    await expect(mobile.getByTestId("empty-state")).toBeVisible();
  } finally {
    await mobile.close();
  }
});
