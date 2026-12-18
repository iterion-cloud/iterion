import { defineConfig } from "@playwright/test";

// These scenarios enter live (synthetic) credentials. No snapshots, HTML,
// worker output, failure dumps or reuse of the auth-disabled Studio server.
process.env.PLAYWRIGHT_NO_COPY_PROMPT = "1";
delete process.env.DEBUG;
export default defineConfig({
  testDir: "./e2e/auth",
  globalSetup: "./e2e/auth/setup.ts",
  outputDir: "./test-results/auth",
  reporter: [["./e2e/auth/reporter.ts"]],
  workers: 1,
  retries: 0,
  forbidOnly: true,
  timeout: 60_000,
  use: {
    browserName: "chromium",
    serviceWorkers: "block",
    trace: "off",
    screenshot: "off",
    video: "off",
    actionTimeout: 8_000,
    navigationTimeout: 10_000,
  },
});
