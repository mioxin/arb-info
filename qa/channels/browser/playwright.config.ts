import path from "node:path";
import { defineConfig } from "@playwright/test";
import { env } from "./harness";

// Pages show invitations, keys and binding links, so nothing records them:
// no trace, video or automatic screenshot. The page description Playwright
// writes about a failure goes to the private directory that run.sh deletes.
export default defineConfig({
  testDir: ".",
  outputDir: path.join(path.dirname(env("CHANNELS_SECRETS")), "playwright"),
  workers: 1,
  retries: 0,
  forbidOnly: true,
  timeout: 120_000,
  expect: { timeout: 15_000 },
  reporter: [["list"], ["json", { outputFile: path.join(env("CHANNELS_REPORT"), "browser-report.json") }]],
  use: {
    baseURL: env("CHANNELS_WEB_URL"),
    // Traefik serves its generated certificate.
    ignoreHTTPSErrors: true,
    headless: true,
    screenshot: "off",
    trace: "off",
    video: "off",
    viewport: { width: 1440, height: 900 },
    launchOptions: { executablePath: process.env.CHANNELS_CHROMIUM_PATH || undefined }
  }
});
