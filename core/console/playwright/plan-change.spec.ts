import { readFileSync } from 'node:fs'

import { test, expect, type Page } from '@playwright/test'

/**
 * The owner of an Organization orders another plan in the Organization
 * console, against its built pages and the published offer, which is the
 * storefront's fixture of it; the services are stubbed.
 *
 * Held here: the order names the Organization that is open and no second one
 * is made; the plan on the page changes only after the order is settled, and
 * until then the page takes no second order; a refused order that is sent again
 * carries the same key; only the applications that come or go are named, and
 * one goes only after its owner confirmed it.
 */
const published = JSON.parse(readFileSync(new URL('../../marketplace/fixtures/public-packages.json', import.meta.url), 'utf8'))
const ORG_ID = 'org-0001'

// Billing's own answer also holds what each package grants: here each grants
// twice what the one before it does.
const offer = {
  ...published,
  currency_decimals: 3,
  packages: published.packages.map((p: object, i: number) => ({ ...p, shape: { vcpu: 2 ** i, memory_gb: 2 ** (i + 1), disk_gb: 25 * 2 ** i } })),
}
const catalog = [
  { id: 'app-1', slug: 'wordpress', name: 'WordPress', kind: 'business', dependencies: [] },
  { id: 'app-2', slug: 'nextcloud', name: 'Nextcloud', kind: 'business', dependencies: [] },
  { id: 'app-3', slug: 'postgres', name: 'PostgreSQL', kind: 'service', dependencies: [] },
]

interface Services {
  org: Record<string, any>
  /** Every checkout request: its key and its body. */
  checkouts: { key: string; body: Record<string, any> }[]
  /** Any request that would make an Organization. */
  created: string[]
  answer: { status: number; body: Record<string, unknown> }
  /** What the offer costs more than the published one, in baisa. */
  dearer: number
  /** The next checkout is taken and its answer gets lost. */
  loseAnswer: boolean
  /** What the settlement does to the Organization's record. */
  settle(): void
}

async function openBilling(page: Page, query = '', has = 's'): Promise<Services> {
  const services: Services = {
    org: {
      id: ORG_ID, name: 'Acme', slug: 'acme', status: 'active', created_at: '2026-12-01T00:00:00Z',
      plan_id: has, package_sku: `plan.${has}`, apps: ['app-1', 'app-3'], addons: ['addon.backup'], topology: 'single-region',
      overage_mode: 'capped', order_id: 'order-0',
    },
    checkouts: [],
    created: [],
    answer: { status: 200, body: { order_id: 'order-1', paid_by_credit: true } },
    loseAnswer: false,
    dearer: 0,
    settle() {
      const { body } = this.checkouts[this.checkouts.length - 1]
      const id = (slug: string) => catalog.find(a => a.slug === slug)!.id
      const gone = body.change.remove_apps.map(id)
      this.org = {
        ...this.org, order_id: 'order-1', plan_id: body.plan_id, package_sku: body.package_sku, addons: body.addons,
        apps: [...new Set([...this.org.apps, ...body.apps.map(id)])].filter(a => !gone.includes(a)),
      }
    },
  }
  await page.addInitScript(org => {
    localStorage.setItem('org-token', 'signed-in-user')
    localStorage.setItem('org-active-org', org)
  }, ORG_ID)
  await page.route('**/nova/api/**', async route => {
    const request = route.request()
    const path = new URL(request.url()).pathname.replace('/nova/api', '')
    const json = (body: unknown, status = 200) => route.fulfill({ status, json: body })
    if (request.method() === 'POST' && ['/organizations', '/tenant/orgs'].includes(path)) services.created.push(path)
    switch (path) {
      case '/auth/me': return json({ user: { id: 'u1', email: 'owner@example.com', name: 'Owner' } })
      case '/organizations': return json([services.org])
      case `/organizations/${ORG_ID}`: return json(services.org)
      // The state stream: each connection starts with a ready frame.
      case `/stream/organizations/${ORG_ID}`:
        return route.fulfill({ contentType: 'text/event-stream', body: 'retry: 200\ndata: {"type":"ready"}\n\n' })
      case '/catalog/apps': return json(catalog)
      case '/billing/offer': return json(offer)
      case '/billing/balance': return json({ credit_baisa: 50000, entries: [] })
      case '/billing/quote': return json({ amount_baisa: amountOf(request.postDataJSON()) + services.dearer, currency: 'OMR', offer_version: 7 })
      case '/billing/checkout':
        services.checkouts.push({ key: request.headers()['idempotency-key'] ?? '', body: request.postDataJSON() })
        if (services.loseAnswer) return route.abort()
        return json(services.answer.body, services.answer.status)
      default: return json({})
    }
  })
  await page.goto(`/nova/billing${query}`)
  await expect(page.getByRole('heading', { name: 'Change the plan of Acme' })).toBeVisible()
  return services
}

/** The price billing answers, from the same published offer. */
function amountOf(order: Record<string, any>): number {
  const baisa = (amount: string) => Math.round(Number(amount) * 1000)
  const cells = offer.features.map((f: any) => f.cells[order.package_sku])
  return baisa(offer.packages.find((p: any) => p.sku === order.package_sku).price_month)
    + order.addons.reduce((sum: number, sku: string) => sum + baisa(cells.find((c: any) => c?.addon_sku === sku).price_month), 0)
}

const orderButton = (page: Page) => page.getByRole('button', { name: 'Order and pay from balance' })
const plan = (page: Page, sku: string) => page.locator(`input[name="plan"][value="${sku}"]`)
const currentLabel = (page: Page) => page.locator('label', { hasText: '(current)' }).locator('input')

test.describe('An owner changes the plan of an Organization that exists', () => {
  test('the order names the Organization, and its plan changes only once the order is settled', async ({ page }) => {
    const services = await openBilling(page)
    await expect(orderButton(page)).toBeDisabled()

    await plan(page, 'plan.m').check()
    await orderButton(page).click()

    await expect(page.getByText('Your order is paid.')).toBeVisible()
    expect(services.checkouts).toHaveLength(1)
    expect(services.checkouts[0].key).not.toBe('')
    expect(services.checkouts[0].body).toEqual({
      tenant_id: ORG_ID, plan_id: 'm', package_sku: 'plan.m', apps: [], addons: ['addon.backup'],
      topology: 'single-region', overage_mode: 'capped', change: { remove_apps: [] },
      expected_total_baisa: amountOf({ package_sku: 'plan.m', addons: ['addon.backup'] }), expected_currency: 'OMR', expected_offer_version: 7,
    })
    // Paid and not settled: the Organization still has its former plan.
    await expect(currentLabel(page)).toHaveValue('plan.s')

    services.settle()
    await expect(page.getByText('Your order is settled.')).toBeVisible()
    await expect(currentLabel(page)).toHaveValue('plan.m')
    await expect(orderButton(page)).toBeDisabled()
    expect(services.created).toEqual([])
  })

  test('an order the balance does not cover changes nothing, and its repeat is the same order', async ({ page }) => {
    const services = await openBilling(page)
    services.answer = { status: 402, body: { error: 'insufficient-credit', missing_micro: 4500000 } }
    await plan(page, 'plan.m').check()
    await orderButton(page).click()
    await expect(page.getByText('Your credit balance is OMR 4.500 short.')).toBeVisible()
    await expect(currentLabel(page)).toHaveValue('plan.s')

    services.answer = { status: 200, body: { order_id: 'order-1', paid_by_credit: true } }
    await orderButton(page).click()
    await expect(page.getByText('Your order is paid.')).toBeVisible()
    expect(services.checkouts).toHaveLength(2)
    expect(services.checkouts[1].key).toBe(services.checkouts[0].key)
  })

  test('fewer add-ons and applications are named, and a removal is confirmed first', async ({ page }) => {
    const services = await openBilling(page)
    await page.getByLabel('Backup').uncheck()
    await page.getByLabel('WordPress').uncheck()
    await expect(page.getByText('PostgreSQL')).toHaveCount(0)
    await expect(orderButton(page)).toBeDisabled()

    await page.getByLabel('Remove WordPress and delete the data.').check()
    await orderButton(page).click()
    await expect(page.getByText('Your order is paid.')).toBeVisible()
    expect(services.checkouts[0].body).toMatchObject({
      package_sku: 'plan.s', apps: [], addons: [], change: { remove_apps: ['wordpress'] },
    })
  })

  test('the upgrade link of an application arrives with the plan and the application chosen', async ({ page }) => {
    const services = await openBilling(page, '?plan=l&app=nextcloud')
    await expect(plan(page, 'plan.l')).toBeChecked()
    await expect(page.getByText('Nextcloud is installed with this order.')).toBeVisible()
    await orderButton(page).click()
    await expect(page.getByText('Your order is paid.')).toBeVisible()
    expect(services.checkouts[0].body).toMatchObject({ package_sku: 'plan.l', apps: ['nextcloud'] })
  })

  test('only the present plan and larger ones are offered', async ({ page }) => {
    const services = await openBilling(page, '?plan=s', 'm')
    await expect(plan(page, 'plan.s')).toHaveCount(0)
    await expect(currentLabel(page)).toHaveValue('plan.m')
    await expect(currentLabel(page)).toBeChecked()
    await expect(plan(page, 'plan.l')).toBeVisible()
    expect(services.checkouts).toHaveLength(0)
  })

  test('a price that changed meanwhile is shown before it is paid', async ({ page }) => {
    const services = await openBilling(page)
    await plan(page, 'plan.m').check()
    await expect(orderButton(page)).toBeEnabled()
    services.dearer = 1000
    services.answer = { status: 409, body: { code: 'total-changed', error: 'the total of this order changed; nothing was paid' } }
    await orderButton(page).click()
    await expect(page.getByText('The price changed since this page read it.')).toBeVisible()
    services.answer = { status: 200, body: { order_id: 'order-1', paid_by_credit: true } }
    await expect(orderButton(page)).toBeEnabled()
    await orderButton(page).click()
    await expect(page.getByText('Your order is paid.')).toBeVisible()
    const [first, second] = services.checkouts.map(c => c.body.expected_total_baisa)
    expect(second).toBe(first + 1000)
  })

  test('an order that is not settled in time still holds the next one back', async ({ page }) => {
    await page.clock.install()
    const services = await openBilling(page)
    await plan(page, 'plan.m').check()
    await orderButton(page).click()
    await expect(page.getByText('Your order is paid.')).toBeVisible()

    await page.clock.runFor(121_000)
    await expect(page.getByText('Your order is paid and not settled yet.')).toBeVisible()
    await expect(currentLabel(page)).toHaveValue('plan.s')
    await expect(plan(page, 'plan.l')).toBeDisabled()
    await expect(orderButton(page)).toBeDisabled()
    expect(services.checkouts).toHaveLength(1)
  })

  test('after a lost answer the page asks to look first and sends no second order', async ({ page }) => {
    const services = await openBilling(page)
    services.loseAnswer = true
    await plan(page, 'plan.m').check()
    await orderButton(page).click()
    await expect(page.getByText('The answer did not arrive, so your order may be paid.')).toBeVisible()
    await expect(orderButton(page)).toBeDisabled()
    await expect(page.getByText('not paid twice')).toHaveCount(0)

    // The order had arrived and was settled: the page read again shows its plan.
    services.settle()
    await page.reload()
    await expect(currentLabel(page)).toHaveValue('plan.m')
    await expect(orderButton(page)).toBeDisabled()
    expect(services.checkouts).toHaveLength(1)
  })

  test('a paid change that is not in force is named, also after a reload', async ({ page }) => {
    const services = await openBilling(page)
    await expect(page.getByText('not in force yet')).toHaveCount(0)

    services.org = { ...services.org, pending_order: { order_id: 'order-1', package_sku: 'plan.m', ordered_at: '2026-12-31T10:00:00Z' } }
    await page.reload()
    const since = await page.evaluate(() => new Date('2026-12-31T10:00:00Z').toLocaleString())
    const name = offer.packages.find((p: any) => p.sku === 'plan.m').name
    await expect(page.getByText(`Your change to plan ${name}, ordered on ${since}, is paid and not in force yet.`)).toBeVisible()
    await expect(currentLabel(page)).toHaveValue('plan.s')

    services.org = { ...services.org, pending_order: { order_id: 'order-1', package_sku: 'plan.s' } }
    await page.reload()
    await expect(page.getByText('Your change of your add-ons or applications is paid and not in force yet.')).toBeVisible()

    delete services.org.pending_order
    await page.reload()
    await expect(currentLabel(page)).toHaveValue('plan.s')
    await expect(page.getByText('not in force yet')).toHaveCount(0)
  })

  test('a service\'s refusal is shown in its own words', async ({ page }) => {
    const services = await openBilling(page)
    services.answer = { status: 409, body: { error: 'app-changing', message: 'An application is being installed.' } }
    await plan(page, 'plan.m').check()
    await orderButton(page).click()
    await expect(page.getByText('An application is being installed.')).toBeVisible()
    await expect(currentLabel(page)).toHaveValue('plan.s')
  })
})
