/**
 * close-record.spec.ts: the wipe of an installation whose cloud account nothing
 * tells any more is refused. The console shows the whole sentence, the step
 * first and inside the page, and the step closes the record.
 */

import { expect, test } from '@playwright/test'
import { profileOf } from '../src/test/fixtures/providers-routes.fixture'

const ID = '0a1b2c3d4e5f6a7b'
const FQDN = 't90.omani.works'
const STEP = `Look in the installation's own account; once nothing of it stands there, close the record alone: "Delete record only" in the console, or DELETE /api/v1/deployments/${ID} with the header X-Confirm-Sovereign-FQDN set to the installation's domain.`
const SENTENCE =
  `Should no access fit: ${STEP} It gives the name back and removes nothing at the cloud. ` +
  'Why: the access to the cloud "pack-a" is not that of the account the installation was made in: ' +
  "none of the installation's objects is in the project this token opens, and it is not the token the installation was made with. " +
  "Nothing was removed and the installation's record stays; send the access to its own account and ask for the wipe again"

test('the refused wipe shows its whole sentence, and its step closes the record', async ({ page }) => {
  const closings: string[] = []
  await page.route('**/api/v1/**', (route) => {
    const { pathname } = new URL(route.request().url())
    const json = (status: number, body: unknown) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
    if (pathname.endsWith('/whoami')) return json(200, { email: 'admin@example.com', sub: 'u', tier: 'owner' })
    if (pathname.endsWith('/providers/pack-a')) return json(200, profileOf())
    if (pathname.endsWith(`/deployments/${ID}/wipe`)) return json(400, { error: 'invalid-field', field: 'credentials.api_token', message: SENTENCE })
    if (pathname.endsWith(`/deployments/${ID}`) && route.request().method() === 'DELETE') {
      closings.push(route.request().headers()['x-confirm-sovereign-fqdn'] ?? '')
      return json(200, { deploymentId: ID, storeDeleted: true, pdmReleased: true, mode: 'record-only', note: 'the record was closed without a wipe: nothing was removed at the cloud, and its name can be used again' })
    }
    if (pathname.endsWith(`/deployments/${ID}`)) {
      return json(200, { id: ID, status: 'ready', sovereignFQDN: FQDN, provider: 'pack-a', installation: 'site-1', adoptedAt: '2026-12-01T00:00:00Z', result: { sovereignFQDN: FQDN } })
    }
    if (pathname.endsWith(`/deployments/${ID}/events`)) {
      return json(200, { events: [], state: { id: ID, status: 'ready', sovereignFQDN: FQDN, result: { sovereignFQDN: FQDN } }, done: true })
    }
    return json(404, { error: 'not found' })
  })

  await page.goto(`decommission/${ID}`)
  await page.getByTestId('decommission-acknowledge').check()
  await page.getByTestId('decommission-confirm-text').fill(FQDN)
  await page.getByTestId('decommission-credential-api_token').fill('a'.repeat(64))
  await page.getByTestId('decommission-submit').click()

  const error = page.getByTestId('decommission-error')
  await expect(error).toHaveText(`HTTP 400: ${SENTENCE}`)
  // Whole also for the eye: the text wraps and nothing of it is cut off.
  expect(await error.evaluate((el) => el.scrollWidth <= el.clientWidth && el.scrollHeight <= el.clientHeight)).toBe(true)

  await page.getByTestId('decommission-error-close-record').click()
  await expect(page.getByTestId('decommission-error-close-answer')).toContainText('nothing was removed at the cloud')
  await expect(page.getByTestId('decommission-error-close-record')).toHaveCount(0)
  expect(closings).toEqual([FQDN])
})
