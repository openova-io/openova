// Playwright config of the Organization console.
//
// The specs open the BUILT page (`npm run build` first): a fault that only the
// production compile shows does not show in the dev server. Playwright starts
// `astro preview` itself. No API server is needed: each spec answers every
// call of the page itself (page.route).

import { defineConfig, devices } from '@playwright/test'

const PREVIEW_URL = 'http://localhost:4322'

export default defineConfig({
  testDir: './playwright',
  timeout: 30_000,
  expect: { timeout: 5_000 },
  workers: 1,
  reporter: [['list']],
  use: {
    baseURL: PREVIEW_URL,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
  webServer: {
    command: 'npm run preview -- --port 4322',
    url: `${PREVIEW_URL}/nova/domains`,
    timeout: 60_000,
    reuseExistingServer: false,
  },
})
