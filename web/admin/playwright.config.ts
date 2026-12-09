import { defineConfig, devices } from '@playwright/test';

export default defineConfig({
  testDir: './e2e',
  outputDir: './test-results',
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 60_000,
  expect: { timeout: 15_000 },
  reporter: 'list',
  use: {
    baseURL: process.env.GOBY_ADMIN_URL ?? process.env.GOBY_SMOKE_BASE_URL ?? 'http://127.0.0.1:18081',
    headless: true,
    channel: process.env.GOBY_BROWSER_CHANNEL,
    screenshot: 'only-on-failure',
    // Authentication requests contain secrets, so do not capture network traces.
    trace: 'off',
    video: 'off',
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'], viewport: { width: 1440, height: 1000 } } }],
});
