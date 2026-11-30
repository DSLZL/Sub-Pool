import { defineConfig } from "@playwright/test";

export default defineConfig({
  testDir: ".",
  testMatch: "capacity-page.spec.ts",
  workers: 1,
  timeout: 15 * 60_000,
  expect: { timeout: 12_000 },
  reporter: "list",
  outputDir: "browser-results",
  use: { browserName: "chromium", timezoneId: "UTC", actionTimeout: 12_000, navigationTimeout: 30_000 },
});
