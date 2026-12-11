// Isolated Playwright project for the Web Push / service-worker E2E.
// Kept under web/e2e so it does not share a package.json with the VitePress
// docs project or any other npm tree.
import { defineConfig, devices } from "@playwright/test";

const PORT = Number(process.env.WEB_E2E_PORT || 4173);
const baseURL = `http://127.0.0.1:${PORT}`;

export default defineConfig({
  testDir: "./tests",
  // The push tests share a browser-level CDP session and inspect one shared
  // service-worker scope, so run them serially for deterministic ordering.
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 1 : 0,
  timeout: 30_000,
  expect: { timeout: 10_000 },
  reporter: process.env.CI
    ? [["list"], ["html", { open: "never", outputFolder: "playwright-report" }]]
    : [["list"]],
  outputDir: "test-results",
  use: {
    baseURL,
    // Deterministic navigator.language for the service worker's notification
    // fallback copy (the worker has no localStorage).
    locale: "en-US",
    serviceWorkers: "allow",
    trace: "retain-on-failure",
    screenshot: "only-on-failure",
    video: "off",
  },
  projects: [
    {
      name: "chromium",
      // The full Chromium build (not the headless shell) supports the
      // Notifications permission and the ServiceWorker CDP domain.
      use: { ...devices["Desktop Chrome"], browserName: "chromium", channel: "chromium" },
    },
  ],
  webServer: {
    command: "node server.mjs",
    url: `${baseURL}/healthz`,
    reuseExistingServer: !process.env.CI,
    timeout: 30_000,
    env: { ...process.env, WEB_E2E_PORT: String(PORT) },
  },
});
