// SPDX-License-Identifier: Apache-2.0

import { defineConfig, devices } from '@playwright/test'

const port = 5180

// Browser e2e against a REAL Koinon install (old issue 50, plan items W1 and E1): the Vite dev
// server proxies to koinon-api on KOINON_API_URL, which runs with the reconciler, agentd,
// Postgres, Agent Substrate and the fake model server on kind. Nothing is mocked in the browser.
// It has no runner now: test/e2e/run.sh refuses SUITE=web until the Substrate leg of this suite
// exists (#TBD). The mocked specs in e2e/ keep running through playwright.config.ts.
if (!process.env.KOINON_API_URL) throw new Error('KOINON_API_URL is not set; this suite has no runner yet (#TBD)')

export default defineConfig({
  testDir: './e2e-real',
  outputDir: process.env.PLAYWRIGHT_OUTPUT_DIR ?? 'test-results',
  // The specs share one install, one at a time. The first sign-in changes the bootstrap password
  // (e2e-real/session.ts), so no retries.
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 15 * 60_000,
  expect: { timeout: 30_000 },
  forbidOnly: !!process.env.CI,
  reporter: process.env.CI ? 'github' : 'list',
  use: { baseURL: `http://localhost:${port}`, // Traces record fill() text (passwords, the fake app's key) and CI uploads test output.
    trace: process.env.CI ? 'off' : 'retain-on-failure', screenshot: 'only-on-failure' },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
  webServer: {
    command: `pnpm exec vite --port ${port} --strictPort`,
    url: `http://localhost:${port}`,
    reuseExistingServer: false,
    env: { KOINON_API_URL: process.env.KOINON_API_URL },
  },
})
