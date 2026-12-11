import { expect, test } from "@playwright/test";

test("renders and withdraws the signal on desktop and mobile", async ({ browser, page }, testInfo) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  const mobile = await browser.newPage({ viewport: { width: 390, height: 844 } });
  try {
    await Promise.all([page.goto("/"), mobile.goto("/")]);

    const desktopCard = page.locator('[data-testid^="signal-"]');
    const mobileCard = mobile.locator('[data-testid^="signal-"]');
    await Promise.all([
      expect(desktopCard).toBeVisible({ timeout: 45000 }),
      expect(mobileCard).toBeVisible({ timeout: 45000 })
    ]);

    await expect(desktopCard).toContainText("binance");
    await expect(desktopCard).toContainText("bybit");
    await expect(desktopCard).toContainText("1.798 USDT");
    await expect(desktopCard).toContainText("1.7962038%");
    await expect(desktopCard).toContainText("synthetic:BTC");
    await expect(desktopCard).toContainText("synthetic:USDT");
    await expect(mobileCard).toContainText("1.798 USDT");
    await mobile.screenshot({
      path: testInfo.outputPath("signal-mobile.png"),
      fullPage: true
    });
    await page.screenshot({
      path: testInfo.outputPath("signal-desktop.png"),
      fullPage: true
    });

    await Promise.all([
      expect(desktopCard).toBeHidden({ timeout: 15000 }),
      expect(mobileCard).toBeHidden({ timeout: 15000 })
    ]);
    await expect(page.getByTestId("empty-state")).toBeVisible();
    await expect(mobile.getByTestId("empty-state")).toBeVisible();
  } finally {
    await mobile.close();
  }
});
