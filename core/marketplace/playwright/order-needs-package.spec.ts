// order-needs-package.spec.ts — no storefront path sends an order without an
// offer package.
//
// Billing refuses a cart whose plan is not a plan of the offer unless it names
// the package (`package_sku`). The storefront therefore never sends one: the
// cart is settled against the one offer document (GET /api/billing/offer) on
// every step that prices or sends it, and once more at the moment of ordering.
// A cart without a package is re-priced to the package its plan stands for, or
// emptied with a plain sentence; it is never sent.
//
// The paths walked here: the plan step when the offer cannot be read (there is
// no other plan list to fall back on), a deep link past the plan step, the back
// button, a cart stored before the storefront read the offer, and a cart
// changed in another tab after the checkout page loaded. Every order request —
// the quote, the Organization create and the checkout — is recorded, and each
// must name the package.
//
// Hermetic: every /api/* call the steps make is answered here.

import { test, expect, type Page, type Request } from '@playwright/test'
import { failOffer, recordCatalogReads, stubOffer, stubPoolDomains } from './offer-stub'

const NO_PACKAGE = 'No package is chosen. Please choose a package before you order.'
const RESET = 'Your earlier selection is no longer offered. Please choose a package again.'
const PRICES_UNAVAILABLE = 'Prices are unavailable. Please try again shortly.'
const CHANGED = 'Your order changed since it was priced. Check the new total, then press Purchase again.'

const ORDER_PATHS = ['/api/billing/quote', '/api/tenant/orgs', '/api/billing/checkout']

type Sent = { path: string; body: Record<string, unknown> }

/** Every POST to a pricing or order endpoint, with its body. */
function recordOrders(page: Page): Sent[] {
  const sent: Sent[] = []
  page.on('request', (req) => {
    if (req.method() !== 'POST') return
    const path = new URL(req.url()).pathname
    if (!ORDER_PATHS.includes(path)) return
    sent.push({ path, body: (req.postDataJSON() ?? {}) as Record<string, unknown> })
  })
  return sent
}

/** The order requests that name no package (must always be empty). */
function withoutPackage(sent: Sent[]): Sent[] {
  return sent.filter((s) => typeof s.body.package_sku !== 'string' || s.body.package_sku === '')
}

/** The Organization create and checkout requests (the order itself), without
 *  the question before them whether this purchase was ordered already. */
function orders(sent: Sent[]): Sent[] {
  return sent.filter((s) => s.path !== '/api/billing/quote' && !s.body.asks_only)
}

const isOrder = (req: Request) =>
  new URL(req.url()).pathname === '/api/billing/checkout' && !req.postDataJSON()?.asks_only

const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) })

async function mockBackend(page: Page): Promise<void> {
  await page.route('**/api/catalog/apps**', (route) =>
    route.fulfill(json([
      { id: '1', name: 'WordPress', slug: 'wordpress', tagline: 'Website & blog platform', description: 'Blogs and sites.', category: 'cms', icon: 'W', color: '#21759b', free: true, features: [], website: 'https://wordpress.org', license: 'GPL-2.0', system: false, kind: 'business', deployable: true, dependencies: [] },
    ])),
  )
  await page.route('**/api/catalog/industries', (route) => route.fulfill(json([])))
  await page.route('**/api/catalog/regions**', (route) => route.fulfill(json([])))
  await page.route('**/api/auth/me', (route) =>
    route.fulfill(json({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo User' } })),
  )
  await stubPoolDomains(page)
  await page.route('**/api/tenant/check-slug/**', (route) => route.fulfill(json({ available: true })))
  await page.route('**/api/tenant/orgs', (route) =>
    route.request().method() === 'POST'
      ? route.fulfill(json({ id: 'tenant-1', slug: 'demo-co', name: 'Demo Co', status: 'active' }, 201))
      : route.fulfill(json([])),
  )
  // Billing settles an order from credit only, so the customer holds enough
  // credit for the order: with less, Purchase stays disabled.
  await page.route('**/api/billing/balance', (route) => route.fulfill(json({ credit_baisa: 100000, entries: [] })))
  // The server's quote for whatever package the request names.
  await page.route('**/api/billing/quote', (route) => {
    const req = route.request().postDataJSON() as { package_sku?: string; plan_id?: string }
    route.fulfill(json({
      currency: 'OMR', price_source: 'offer', plan_id: req.plan_id, package_sku: req.package_sku,
      plan_amount_baisa: 4490, topology: 'single-region', topology_amount_baisa: 0, lines: [],
      amount_baisa: 4490, amount_omr: 4.49,
    }))
  })
  await page.route('**/api/billing/checkout', (route) =>
    route.fulfill(json({ order_id: 'order-1', paid_by_credit: true })),
  )
  // The walk ends at the order: provisioning answers an error, so the page
  // stays on /checkout instead of leaving for the console.
  await page.route('**/api/provisioning/start', (route) => route.fulfill(json({ error: 'stopped by the test' }, 500)))
}

const BASE_CART = {
  apps: ['1'],
  addons: [],
  orgName: 'Demo Co',
  subdomain: 'demo-co',
  email: 'demo@example.com',
  tld: 'omani.homes',
}
const CART_M = { ...BASE_CART, plan: 'm', planName: 'M', packageSku: 'plan.m' }

/**
 * Store `cart` before the first page of the test loads, once: a later
 * navigation (the back button, a link) keeps what the steps wrote.
 */
async function storeCartOnce(page: Page, cart: Record<string, unknown>): Promise<void> {
  await page.addInitScript((value) => {
    if (sessionStorage.getItem('cart-stored')) return
    localStorage.setItem('org-cart', JSON.stringify(value))
    sessionStorage.setItem('cart-stored', '1')
  }, cart)
}

async function signIn(page: Page): Promise<void> {
  await page.addInitScript(() => {
    localStorage.setItem('org-token', 'mock-jwt-token')
    localStorage.setItem('org-refresh-token', 'mock-refresh-token')
  })
}

async function storedCart(page: Page): Promise<Record<string, unknown> | null> {
  return page.evaluate(() => {
    const raw = localStorage.getItem('org-cart')
    return raw ? JSON.parse(raw) : null
  })
}

const purchaseButton = (page: Page) =>
  page.getByRole('button', { name: /Pricing your order|Launch my Organization|Purchase ·/ })

for (const [name, cannotRead] of [
  ['answers 503', (page: Page) => stubOffer(page, 503, { error: 'offer_unavailable' })],
  ['fails on the network', failOffer],
] as const) {
  test(`/plans when the offer ${name}: the sentence, no plan of any kind, a disabled continue, no catalog price list`, async ({ page }) => {
    const catalogReads = recordCatalogReads(page)
    const sent = recordOrders(page)
    await mockBackend(page)
    await cannotRead(page)
    await page.goto('/plans')
    await expect(page.getByTestId('packages-unavailable').locator('.pk-sub')).toHaveText(PRICES_UNAVAILABLE, { timeout: 10_000 })
    await expect(page.getByTestId('packages-unavailable-continue')).toBeDisabled()
    await expect(page.locator('[data-testid^="package-choose-"], .ld-card, [data-testid="packages-none"]')).toHaveCount(0)
    expect(await storedCart(page)).toBeNull()
    expect(catalogReads).toEqual([])
    expect(sent).toEqual([])
  })
}

test('a deep link past the plan step: /addons, /review and /checkout say a package must be chosen, and nothing is ordered', async ({ page }) => {
  const sent = recordOrders(page)
  await mockBackend(page)
  await stubOffer(page)
  await signIn(page)
  await storeCartOnce(page, BASE_CART)

  await page.goto('/addons')
  await expect(page.getByTestId('addons-notice')).toHaveText(NO_PACKAGE, { timeout: 10_000 })

  await page.goto('/review')
  await expect(page.getByTestId('review-plan-notice')).toHaveText(NO_PACKAGE, { timeout: 10_000 })

  await page.goto('/checkout')
  await expect(page.getByTestId('checkout-plan-notice')).toHaveText(NO_PACKAGE, { timeout: 10_000 })
  await expect(purchaseButton(page)).toBeDisabled()
  expect((await storedCart(page))?.packageSku ?? null).toBeNull()
  expect(sent).toEqual([])
})

test('the back button: the package chosen on /plans is still chosen and in the cart, and the order sends it', async ({ page }) => {
  const sent = recordOrders(page)
  await mockBackend(page)
  await stubOffer(page)
  await signIn(page)
  await storeCartOnce(page, BASE_CART)

  // L, not the recommended M: coming back must show the customer's own choice.
  await page.goto('/plans')
  await expect(page.getByTestId('package-col-plan.m')).toHaveAttribute('data-selected', 'true', { timeout: 10_000 })
  await page.getByTestId('package-choose-plan.l').click()
  await page.waitForURL('**/apps')
  await page.goBack()
  await page.waitForURL('**/plans')
  await expect(page.getByTestId('package-col-plan.l')).toHaveAttribute('data-selected', 'true', { timeout: 10_000 })
  await expect(page.getByTestId('package-col-plan.m')).toHaveAttribute('data-selected', 'false')
  expect(await storedCart(page)).toMatchObject({ plan: 'l', planName: 'L', packageSku: 'plan.l' })

  await page.goForward()
  await page.waitForURL('**/apps')
  await page.goto('/checkout')
  await expect(purchaseButton(page)).toBeEnabled({ timeout: 10_000 })
  await Promise.all([page.waitForRequest(isOrder), purchaseButton(page).click()])

  expect(withoutPackage(sent)).toEqual([])
  expect(orders(sent).map((s) => [s.path, s.body.package_sku, s.body.plan_id])).toEqual([
    ['/api/tenant/orgs', 'plan.l', 'l'],
    ['/api/billing/checkout', 'plan.l', 'l'],
  ])
})

test('a cart stored before the upgrade (plan m, no package) is re-priced to plan.m and every request names it', async ({ page }) => {
  const sent = recordOrders(page)
  await mockBackend(page)
  await stubOffer(page)
  await signIn(page)
  await storeCartOnce(page, { ...BASE_CART, plan: 'm', planName: 'Medium' })

  await page.goto('/checkout')
  await expect(purchaseButton(page)).toBeEnabled({ timeout: 10_000 })
  await expect(page.getByTestId('checkout-plan-notice')).toHaveCount(0)
  expect(await storedCart(page)).toMatchObject({ plan: 'm', planName: 'M', packageSku: 'plan.m' })
  await Promise.all([page.waitForRequest(isOrder), purchaseButton(page).click()])

  // The quote is asked again whenever the cart is written, so the number of
  // quotes is not fixed; each one names plan.m.
  expect(sent.filter((s) => s.path === '/api/billing/quote').length).toBeGreaterThanOrEqual(1)
  expect(withoutPackage(sent)).toEqual([])
  expect(sent.filter((s) => s.body.package_sku !== 'plan.m' || s.body.plan_id !== 'm')).toEqual([])
  expect(orders(sent).map((s) => [s.path, s.body.package_sku, s.body.plan_id])).toEqual([
    ['/api/tenant/orgs', 'plan.m', 'm'],
    ['/api/billing/checkout', 'plan.m', 'm'],
  ])
})

for (const [step, notice] of [
  ['/addons', 'addons-notice'],
  ['/review', 'review-plan-notice'],
  ['/checkout', 'checkout-plan-notice'],
] as const) {
  test(`${step}: a cart stored before the upgrade with a plan the offer does not sell is emptied with a plain sentence and never sent`, async ({ page }) => {
    const sent = recordOrders(page)
    await mockBackend(page)
    await stubOffer(page)
    await signIn(page)
    await storeCartOnce(page, { ...BASE_CART, plan: 'flexi', planName: 'Flexi', addons: ['backup'] })

    await page.goto(step)
    await expect(page.getByTestId(notice)).toHaveText(RESET, { timeout: 10_000 })
    if (step === '/checkout') await expect(purchaseButton(page)).toBeDisabled()
    expect(await storedCart(page)).toBeNull()
    expect(sent).toEqual([])
  })
}

test('a cart changed in another tab after /checkout loaded is settled again at the click, and never sent without a package', async ({ page }) => {
  const sent = recordOrders(page)
  await mockBackend(page)
  await stubOffer(page)
  await signIn(page)
  await storeCartOnce(page, { ...BASE_CART, plan: 'm', planName: 'M', packageSku: 'plan.m' })

  await page.goto('/checkout')
  await expect(purchaseButton(page)).toBeEnabled({ timeout: 10_000 })
  // Another tab, still running the storefront from before the upgrade, stores
  // a cart whose plan the offer does not sell.
  await page.evaluate((cart) => localStorage.setItem('org-cart', JSON.stringify(cart)), { ...BASE_CART, plan: 'flexi', planName: 'Flexi' })
  await purchaseButton(page).click()

  await expect(page.getByTestId('checkout-plan-notice')).toHaveText(RESET)
  await expect(purchaseButton(page)).toBeDisabled()
  expect(withoutPackage(sent)).toEqual([])
  expect(orders(sent)).toEqual([])
})

test('a cart changed in another tab to another package the offer sells is priced again and not ordered at that click', async ({ page }) => {
  const sent = recordOrders(page)
  await mockBackend(page)
  await stubOffer(page)
  await signIn(page)
  await storeCartOnce(page, CART_M)

  await page.goto('/checkout')
  await expect(purchaseButton(page)).toBeEnabled({ timeout: 10_000 })
  await page.evaluate((cart) => localStorage.setItem('org-cart', JSON.stringify(cart)), { ...BASE_CART, plan: 'xl', planName: 'XL', packageSku: 'plan.xl' })
  await purchaseButton(page).click()

  await expect(page.getByTestId('checkout-error')).toHaveText(CHANGED)
  await expect.poll(() => sent.at(-1)?.body.package_sku).toBe('plan.xl')
  expect(orders(sent)).toEqual([])
})

for (const [step, notice] of [
  ['/review', 'review-plan-notice'],
  ['/checkout', 'checkout-plan-notice'],
] as const) {
  test(`${step} when the offer cannot be read: a stamped cart is not priced or ordered`, async ({ page }) => {
    const sent = recordOrders(page)
    await mockBackend(page)
    await stubOffer(page, 503, { error: 'offer_unavailable' })
    await signIn(page)
    await storeCartOnce(page, CART_M)

    await page.goto(step)
    await expect(page.getByTestId(notice)).toHaveText(PRICES_UNAVAILABLE, { timeout: 10_000 })
    if (step === '/checkout') await expect(purchaseButton(page)).toBeDisabled()
    expect(sent).toEqual([])
  })
}

for (const [step, notice] of [
  ['/addons', 'addons-notice'],
  ['/review', 'review-plan-notice'],
] as const) {
  test(`${step}: a cart stored before the upgrade (plan m, no package) is re-priced to plan.m on load`, async ({ page }) => {
    const sent = recordOrders(page)
    await mockBackend(page)
    await stubOffer(page)
    await signIn(page)
    await storeCartOnce(page, { ...BASE_CART, plan: 'm', planName: 'Medium' })

    await page.goto(step)
    await expect.poll(() => storedCart(page), { timeout: 10_000 }).toMatchObject({ plan: 'm', planName: 'M', packageSku: 'plan.m' })
    await expect(page.getByTestId(notice)).toHaveCount(0)
    if (step === '/review') await expect.poll(() => sent.length).toBeGreaterThan(0)
    expect(sent.filter((s) => s.body.package_sku !== 'plan.m' || s.body.plan_id !== 'm')).toEqual([])
  })
}
