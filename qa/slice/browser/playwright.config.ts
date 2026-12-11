import { defineConfig } from "@playwright/test";
import path from "node:path";

export default defineConfig({
  testDir: ".",
  outputDir: path.resolve("../../../build/qa-slice/playwright"),
  timeout: 180000,
  reporter: [["line"], ["json", { outputFile: path.resolve("../../../build/qa-slice/playwright/report.json") }]],
  use: {
    baseURL: process.env.SLICE_BASE_URL ?? "http://127.0.0.1:8901",
    headless: true,
    screenshot: "only-on-failure",
    trace: "retain-on-failure",
    launchOptions: {
      executablePath: process.env.SLICE_CHROMIUM_PATH || undefined
    }
  }
});
