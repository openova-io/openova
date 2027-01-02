// order-story.spec.ts — what became of an order, in plain words.
//
// A customer reads which application of his cart was left out and why, at the
// order and at the start; he reads how much of a paid order went back, why and
// when, also after a reload; and when his order cannot be placed because the
// catalog does not answer or the cart is too large, the sentence says that and
// nothing about a key he never saw.
//
// Hermetic: every /api/* call the page makes is answered here.

import { test, expect, type Page } from '@playwright/test'
import { stubOffer, stubPoolDomains } from './offer-stub'

const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) })

const LAUNCH = `/launching/?host=${encodeURIComponent('https://console.demo-co.omani.homes')}&token=handed&tenant=t-1`
const APP = { tagline: '', description: '', category: 'cms', icon: 'A', color: '#000000', logo: '', free: true, features: [], website: '', license: 'MIT', deployable: true }
const WORDPRESS = { ...APP, id: '1', name: 'WordPress', slug: 'wordpress' }
const GHOST = { ...APP, id: '2', name: 'Ghost', slug: 'ghost' }

type Refusal = { status: number; error: string; code?: string }

/** A signed-in customer with credit whose Organization or payment may be refused. */
async function shop(page: Page, cart: object, refused: { organization?: Refusal; payment?: Refusal } = {}) {
  const shop = { catalog: [WORDPRESS, GHOST], ordered: [] as string[][], keys: [] as string[] }
  const answer = ({ status, ...body }: Refusal) => json(body, status)
  await page.addInitScript((stored) => {
    if (localStorage.getItem('org-token')) return
    localStorage.setItem('org-token', 'mock-jwt-token')
    localStorage.setItem('org-refresh-token', 'mock-refresh-token')
    localStorage.setItem('org-cart', JSON.stringify(stored))
  }, { addons: [], orgName: 'Demo Co', subdomain: 'demo-co', email: 'demo@example.com', tld: 'omani.homes', plan: 'm', planName: 'M', packageSku: 'plan.m', ...cart })
  await page.route((url) => url.hostname.startsWith('console.'), (route) => route.abort())
  await page.route('**/api/catalog/**', (route) => route.fulfill(json(route.request().url().includes('/apps') ? shop.catalog : [])))
  await stubOffer(page)
  await stubPoolDomains(page)
  await page.route('**/api/auth/me', (route) => route.fulfill(json({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo User' } })))
  await page.route('**/api/tenant/check-slug/**', (route) => route.fulfill(json({ available: true }))) // naming-guard: alias
  await page.route('**/api/tenant/orgs', (route) => { // naming-guard: alias
    if (route.request().method() !== 'POST') return route.fulfill(json([]))
    if (refused.organization) return route.fulfill(answer(refused.organization))
    shop.ordered.push(route.request().postDataJSON().apps)
    return route.fulfill(json({ id: 't-1', slug: 'demo-co', name: 'Demo Co', status: 'pending_payment', parent_domain: 'omani.homes' }, 201))
  })
  await page.route('**/api/billing/balance', (route) => route.fulfill(json({ credit_baisa: 100000, entries: [] })))
  await page.route('**/api/billing/quote', (route) => route.fulfill(json({
    currency: 'OMR', price_source: 'offer', plan_id: 'm', package_sku: 'plan.m',
    plan_amount_baisa: 4490, topology: 'single-region', topology_amount_baisa: 0, lines: [],
    amount_baisa: 4490, amount_omr: 4.49,
  })))
  await page.route('**/api/billing/checkout', (route) => {
    if (route.request().postDataJSON()?.asks_only) return route.fulfill(json({ already_ordered: false }))
    shop.keys.push(route.request().headers()['idempotency-key'])
    if (refused.payment) return route.fulfill(answer(refused.payment))
    return route.fulfill(json({ order_id: 'order-1', paid_by_credit: true }))
  })
  await page.route('**/api/provisioning/start', (route) => route.fulfill(json({ error: 'not now' }, 502)))
  return shop
}

const purchase = (page: Page) => page.getByRole('button', { name: /Launch my Organization/ })

/** The launch page of an order; the answers may change while it is open. */
async function launch(page: Page) {
  const launch = {
    record: null as null | { status: string; steps: object[] },
    back: null as null | object,
    ready: false,
    left: [] as string[],
  }
  await page.route((url) => url.hostname.startsWith('console.'), (route) => {
    launch.left.push(route.request().url())
    return route.fulfill({ status: 200, contentType: 'text/html', body: 'the console' })
  })
  await page.route('**/api/**', (route) => {
    const path = new URL(route.request().url()).pathname
    if (path.endsWith('/provisioning/console-ready')) return route.fulfill(json({ ready: launch.ready }))
    if (path.endsWith('/provisioning/tenant/t-1')) return route.fulfill(launch.record ? json(launch.record) : json({ error: 'not found' }, 404))
    if (path.endsWith('/billing/tenants/t-1/paid-back')) return route.fulfill(launch.back ? json(launch.back) : json({ error: 'no order was paid back' }, 404))
    return route.fulfill(json({}, 401))
  })
  return launch
}

test('at the order: an application the catalog no longer offers is named on each page, and is not ordered', async ({ page }) => {
  const s = await shop(page, { apps: [] })
  await page.goto('/apps')
  for (const name of ['WordPress', 'Ghost']) await page.locator('.app-card', { hasText: name }).getByRole('button').click()

  s.catalog = [WORDPRESS]
  const said = 'Ghost is no longer offered and was taken out of your order.'
  for (const path of ['/checkout', '/review', '/apps', '/checkout']) {
    await page.goto(path)
    await expect(page.getByTestId('cart-left-out')).toHaveText(said, { timeout: 10_000 })
  }
  await purchase(page).click()
  await expect(page.getByRole('heading', { name: 'Your order is placed and your payment is kept' })).toBeVisible()
  expect(s.ordered).toEqual([['1']])
})

test('at the start: the page names the application that was left out and why, and waits until that is read', async ({ page }) => {
  const why = 'Ghost is no longer offered, so it was not installed. The rest of your order goes on without it; ordering again does not change this.'
  const l = await launch(page)
  l.ready = true
  l.record = {
    status: 'completed',
    steps: [
      { name: 'Creating Organization', status: 'completed' },
      { name: 'Deploying WordPress', status: 'completed', message: 'ok' },
      { name: 'Deploying Ghost', status: 'completed', message: why, left_out: true },
    ],
  }
  await page.goto(LAUNCH)
  await expect(page.getByTestId('stage-left-out')).toHaveText(why)
  await expect(page.getByRole('heading', { name: 'Your console is ready' })).toBeVisible()
  await expect(page.getByTestId('launching-announcement')).toContainText(why)
  await expect(page.locator('[data-status="left-out"]')).toHaveCount(1)
  expect(l.left).toEqual([])
  await page.getByRole('button', { name: 'Open your console' }).click()
  await expect(page.getByText('the console')).toBeVisible()
})

test('paid back: the page shows the amount, the reason and the time, also after a reload without a record', async ({ page }) => {
  const l = await launch(page)
  l.record = { status: 'failed', steps: [{ name: 'Creating Organization', status: 'failed', message: 'it did not start' }] }
  await page.goto(LAUNCH)
  await expect(page.getByTestId('launching-failed-next')).toContainText('Your order stays on record')

  const back = { order_id: 'order-1', reason: 'The setup failed twice', paid_at: null as string | null, amount_micro_omr: 0, currency: 'OMR' }
  l.back = back
  await page.getByRole('button', { name: 'Check again' }).click()
  const story = page.getByTestId('launching-paid-back')
  await expect(story).toContainText('on its way back to your credit')

  l.record = null
  l.back = { ...back, paid_at: '2026-12-07T10:05:00Z', amount_micro_omr: 4_490_000 }
  await page.reload()
  await expect(page.getByRole('heading', { name: 'Your order was paid back' })).toBeVisible()
  await expect(story).toContainText('OMR 4.490 went back to your credit on 7 December 2026')
  await expect(story).toContainText('Reason: The setup failed twice.')
  await expect(page.locator('body')).not.toContainText('do not order or pay again')
  await expect(page.getByRole('link', { name: 'Order again' })).toBeVisible()
})

for (const [name, refused, says] of [
  ['the catalog does not answer when the Organization is made',
    { organization: { status: 502, error: 'The applications cannot be checked right now. Please try again.' } },
    'The applications cannot be checked right now. Please try again.'],
  ['the catalog does not answer at the payment',
    { payment: { status: 503, code: 'order-unchecked', error: 'The list of applications cannot be read just now, so your order was not placed. Nothing was charged. Please try again in a moment.' } },
    'The list of applications cannot be read just now, so your order was not placed. Nothing was charged. Please try again in a moment.'],
  ['the cart is too large',
    { organization: { status: 422, error: 'At most 256 applications can be chosen for one Organization. Nothing was charged now.' } },
    'At most 256 applications can be chosen for one Organization. Nothing was charged now.'],
] as const) {
  test(`${name}: the sentence says that and nothing about a key, and the order can be placed again`, async ({ page }) => {
    const s = await shop(page, { apps: ['1'] }, refused)
    await page.goto('/checkout')
    await expect(purchase(page)).toBeEnabled({ timeout: 10_000 })
    await purchase(page).click()
    await expect(page.getByTestId('checkout-error')).toHaveText(says)
    await expect(page.locator('body')).not.toContainText(/\bkey\b/i)
    await expect(page.getByText('its answer did not arrive')).toHaveCount(0)
    await expect(purchase(page)).toBeEnabled()
    await purchase(page).click()
    if ('payment' in refused) await expect.poll(() => new Set(s.keys).size).toBe(2)
  })
}
