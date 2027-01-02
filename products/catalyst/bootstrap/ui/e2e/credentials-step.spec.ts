/**
 * The credentials step of the wizard for a server its owner gives, as the
 * person at the screen meets it when the try does not work. No backend: every
 * call of the page is answered here.
 */
import { expect, test, type Page } from '@playwright/test'

const PROFILE = {
  displayName: 'Your own server',
  credentials: {
    source: 'user',
    fields: [
      { key: 'server_address', label: 'Address', secret: false, required: true },
      { key: 'server_key', label: 'Private key', secret: true, required: true },
    ],
  },
  regions: [],
  compute: { flavors: [], defaults: {} },
  storage: { defaultClass: '' },
  capabilities: { multiRegion: false, multiCloudRegion: false },
}

/** Opens the step and tries a server; the API answers with status and body. */
async function trying(page: Page, status: number, body: object) {
  // The router mounts the wizard in the catalyst-zero mode only, and the check
  // starts the dev server in the sovereign mode.
  await page.route(/\/src\/shared\/constants\/env\.ts/, async (route) => {
    const response = await route.fetch()
    const text = (await response.text()).replace(/("VITE_CATALYST_MODE":\s*)"sovereign"/, '$1"catalyst-zero"')
    await route.fulfill({ response, body: text })
  })
  await page.route(/\/api\/v1\//, (route) => {
    const { pathname } = new URL(route.request().url())
    if (pathname.endsWith('/credentials/validate')) return route.fulfill({ status, json: body })
    if (pathname.endsWith('/providers/given-server')) return route.fulfill({ json: PROFILE })
    return route.fulfill({ json: { items: [], providers: [] } })
  })
  await page.addInitScript(() =>
    localStorage.setItem(
      'openova-catalyst-wizard',
      JSON.stringify({ state: { currentStep: 7, provider: 'given-server', installation: '' }, version: 1 }),
    ),
  )
  await page.goto('/wizard')
  await page.getByTestId('credential-server_address').fill('192.0.2.10:22')
  await page.getByTestId('credential-server_key').fill('an example')
  await page.getByTestId('credentials-validate').click()
  return page.getByTestId('credentials-section').getByRole('alert')
}

test('a role that may not try a server reads so where it tried', async ({ page }) => {
  const card = await trying(page, 403, { error: 'read-only-session', detail: 'a viewer may read; this change needs a higher role' })
  await expect(card).toContainText('Your role may not try this server')
  await expect(card).toContainText('only a person who may create an installation can try them')
  await expect(page.getByTestId('credentials-sign-in')).toHaveText('Sign in as another person')
})

test('a server that does not answer reads as one sentence', async ({ page }) => {
  const message = 'the server does not answer: check that it is switched on'
  const card = await trying(page, 503, { valid: false, message })
  await expect(card.getByText(message)).toHaveCount(1)
  await expect(card).not.toContainText('transient')
})
