// Opt-in Playwright project that drives the real PWA in Chromium against a real
// Hub (`hub.PublicURL` from tests/e2e/webui) and PostgreSQL. No Hub RPC, auth,
// SSE, or static asset is mocked; the only fixture is the seeded database row.
//
// The suite is started by `go test ./tests/e2e/webui`, which owns the Hub and DB
// lifecycle and passes HUB_URL / OWNER_* / WORKSPACE_ID / TAG_* in the
// environment. It is intentionally isolated from web/e2e (Web Push, mocked
// routes) so neither project shares a package.json or browser profile.
import { defineConfig, devices } from "@playwright/test";

const baseURL = process.env.HUB_URL;
if (!baseURL) {
  throw new Error("HUB_URL is required; run this suite via tests/e2e/webui");
}

const artifacts = process.env.WEB_UI_E2E_ARTIFACTS;
const outputDir = artifacts ? `${artifacts}/test-results` : "test-results";
const reportDir = artifacts ? `${artifacts}/playwright-report` : "playwright-report";

export default defineConfig({
  testDir: "./tests",
  // These tests share one Hub workspace (tasks, tags, a single pending
  // approval), so run them serially. Stateful approval resolution makes retries
  // unsafe: a retry would see the approval already resolved.
  fullyParallel: false,
  workers: 1,
  retries: 0,
  forbidOnly: !!process.env.CI,
  timeout: 45_000,
  expect: { timeout: 15_000 },
  reporter: [["list"], ["html", { open: "never", outputFolder: reportDir }]],
  outputDir,
  use: {
    baseURL,
    trace: "retain-on-failure",
    screenshot: "only-on-failure",
    video: "off",
  },
  projects: [
    {
      name: "chromium",
      use: { ...devices["Desktop Chrome"], browserName: "chromium" },
    },
  ],
});
