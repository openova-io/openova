/**
 * website-order-limits.spec.ts — a customer orders the website: the form,
 * opened by its own link, shows the largest size of each setting, takes it,
 * and refuses the value above it; a refusal by the API is shown as the
 * sentence the API wrote. The form is drawn from the published Blueprint; the
 * API is a stand-in.
 */

import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'

import { expect, test, type Page, type Route } from '@playwright/test'
import { load } from 'js-yaml'

const DEPLOYMENT_ID = 'website-order'
const FORM = `/provision/${DEPLOYMENT_ID}/install/bp-wordpress-tenant`
const REPLICAS = '#root_wordpress_replicas'
const INSTANCES = '#root_database_cluster_instances'
const STORAGE = '#root_database_cluster_storageSize'
const API_SAYS = 'Copies of the website can be at most 8; you asked for 9.'

const website = {
  name: 'bp-wordpress-tenant',
  version: '1.0.0',
  card: { title: 'WordPress', summary: 'A website' },
  origin: 1,
  source: 'public',
}
const blueprint = load(
  readFileSync(fileURLToPath(new URL('../../../../../platform/wordpress-tenant/blueprint.yaml', import.meta.url)), 'utf8'),
)

const json = (status: number, body: unknown) => (route: Route) =>
  route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })

/** open answers the API and opens the form; the returned list fills with the orders sent. */
async function open(page: Page): Promise<Array<{ parameters: unknown }>> {
  const orders: Array<{ parameters: unknown }> = []
  await page.route(/\/api\/v1\/catalog(\?.*)?$/, json(200, { items: [website] }))
  await page.route(/\/api\/v1\/catalog\/bp-wordpress-tenant\/versions\/1\.0\.0$/, json(200, { ...website, raw: blueprint }))
  await page.route(/\/api\/v1\/sovereign\/self$/, json(200, { deploymentId: DEPLOYMENT_ID, sovereignFQDN: 'install.example' }))
  await page.route(/\/api\/v1\/whoami$/, json(200, { sub: 'test', email: 'test@example.com' }))
  await page.route(/\/api\/v1\/deployments\/[^/]+$/, json(200, { deploymentId: DEPLOYMENT_ID }))
  await page.route(
    /\/applications\/preview$/,
    json(400, { error: 'invalid-parameters', detail: API_SAYS, errors: ['#/wordpress/replicas: must be <= 8 but found 9'] }),
  )
  await page.route(/\/api\/v1\/sovereigns\/[^/]+\/applications$/, async (route) => {
    if (route.request().method() !== 'POST') return route.continue()
    orders.push(route.request().postDataJSON() as { parameters: unknown })
    await json(201, { name: 'web', namespace: 'acme', uid: 'x', status: { phase: 'Pending' } })(route)
  })
  await page.goto(FORM)
  await expect(page.locator(REPLICAS)).toBeVisible()
  return orders
}

const submit = (page: Page) => page.getByTestId('install-form-submit-btn').click()

test.describe('The order form of the website', () => {
  test('shows the limits before anyone types and nothing of the platform', async ({ page }) => {
    await open(page)
    await expect(page.locator(REPLICAS)).toHaveAccessibleDescription(/From 1 to 8\./)
    await expect(page.locator(INSTANCES)).toHaveAccessibleDescription(/From 1 to 5\./)
    await expect(page.locator(STORAGE)).toHaveAccessibleDescription(/From 10Gi to 250Gi for each copy/)
    await expect(page.getByText('From 1 to 8.')).toBeVisible()
    await expect(page.locator('[id^=root_] input, input[id^=root_]')).toHaveCount(3)
    await expect(page.getByLabel(/domain|email/i).and(page.locator('[id^=root_]'))).toHaveCount(0)
  })

  test('orders the defaults, and the largest values', async ({ page }) => {
    const orders = await open(page)
    await submit(page)
    await expect.poll(() => orders.length).toBe(1)
    expect(orders[0].parameters).toEqual({ wordpress: { replicas: 1 }, database: { cluster: { instances: 1, storageSize: '10Gi' } } })

    await page.goto(FORM)
    await page.locator(REPLICAS).fill('8')
    await page.locator(INSTANCES).fill('5')
    await page.locator(STORAGE).fill('250Gi')
    await submit(page)
    await expect.poll(() => orders.length).toBe(2)
    expect(orders[1].parameters).toEqual({ wordpress: { replicas: 8 }, database: { cluster: { instances: 5, storageSize: '250Gi' } } })
  })

  test('refuses one above the largest, then takes the corrected order', async ({ page }) => {
    const orders = await open(page)
    await page.locator(REPLICAS).fill('9')
    await page.locator(STORAGE).fill('251Gi')
    await submit(page)
    const refusal = page.getByRole('alert')
    await expect(refusal).toContainText('Copies of the website can be at most 8.')
    await expect(refusal).toContainText('Database storage does not take this value. From 10Gi to 250Gi')
    await expect(page.locator(REPLICAS)).toBeFocused()
    await expect(page.locator(REPLICAS)).toHaveAttribute('aria-invalid', 'true')
    expect(orders).toHaveLength(0)

    await page.locator(REPLICAS).fill('8')
    await page.locator(STORAGE).fill('250Gi')
    await submit(page)
    await expect.poll(() => orders.length).toBe(1)
    await expect(refusal).toHaveCount(0)
  })

  test('emptied fields order nothing for them, so the defaults of the website count', async ({ page }) => {
    const orders = await open(page)
    await page.locator(REPLICAS).fill('')
    await page.locator(STORAGE).fill('')
    await submit(page)
    await expect.poll(() => orders.length).toBe(1)
    expect(orders[0].parameters).toEqual({ wordpress: {}, database: { cluster: { instances: 1 } } })
  })

  test('shows the refusal of the API as the sentence it wrote', async ({ page }) => {
    await open(page)
    await page.locator(REPLICAS).fill('9')
    await page.getByTestId('install-form-preview-btn').click()
    await expect(page.getByTestId('install-page-error')).toHaveText(API_SAYS)
    await expect(page.getByTestId('install-page-error')).toHaveAttribute('role', 'alert')
  })
})
