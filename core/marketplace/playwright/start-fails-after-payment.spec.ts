// start-fails-after-payment.spec.ts — the order is paid and the start of the
// Organization fails right after it: the checkout says in words that the
// payment is kept and what happens next, and nothing on it pays a second time.
//
// Hermetic: every /api/* call the page makes is answered here.

import { test, expect, type Page } from '@playwright/test'
import { stubOffer, stubPoolDomains } from './offer-stub'

const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) })

const CART = {
  apps: ['1'], addons: [], orgName: 'Demo Co', subdomain: 'demo-co', email: 'demo@example.com', tld: 'omani.homes',
  plan: 'm', planName: 'M', packageSku: 'plan.m',
}

/** A signed-in customer with credit; the start of the Organization answers `start`. */
async function checkoutWhoseStart(page: Page, start: { status: number; body: unknown }): Promise<{ paid: number }> {
  const seen = { paid: 0 }
  await page.addInitScript((cart) => {
    if (sessionStorage.getItem('stored')) return
    sessionStorage.setItem('stored', '1')
    localStorage.setItem('org-cart', JSON.stringify(cart))
    localStorage.setItem('org-token', 'mock-jwt-token')
    localStorage.setItem('org-refresh-token', 'mock-refresh-token')
  }, CART)
  // The test never leaves for a console that exists.
  await page.route((url) => url.hostname.startsWith('console.'), (route) => route.abort())
  await page.route('**/api/catalog/**', (route) => route.fulfill(json([])))
  await page.route('**/api/auth/me', (route) => route.fulfill(json({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo User' } })))
  await stubOffer(page)
  await stubPoolDomains(page)
  await page.route('**/api/tenant/check-slug/**', (route) => route.fulfill(json({ available: true })))
  await page.route('**/api/tenant/orgs', (route) =>
    route.request().method() === 'POST'
      ? route.fulfill(json({ id: 'tenant-1', slug: 'demo-co', name: 'Demo Co', status: 'pending_payment' }, 201))
      : route.fulfill(json([])),
  )
  await page.route('**/api/billing/balance', (route) => route.fulfill(json({ credit_baisa: 100000, entries: [] })))
  await page.route('**/api/billing/quote', (route) => route.fulfill(json({
    currency: 'OMR', price_source: 'offer', plan_id: 'm', package_sku: 'plan.m',
    plan_amount_baisa: 4490, topology: 'single-region', topology_amount_baisa: 0, lines: [],
    amount_baisa: 4490, amount_omr: 4.49,
  })))
  await page.route('**/api/billing/checkout', (route) => {
    if (route.request().postDataJSON()?.asks_only) return route.fulfill(json({ already_ordered: false }))
    seen.paid += 1
    return route.fulfill(json({ order_id: 'order-1', paid_by_credit: true }))
  })
  await page.route('**/api/provisioning/start', (route) => route.fulfill(json(start.body, start.status)))
  return seen
}

const purchaseButton = (page: Page) => page.getByRole('button', { name: /Pricing your order|Launch my Organization|Purchase ·/ })

for (const [name, start] of [
  ['answers 502', { status: 502, body: { error: 'dial tcp internal:8083' } }],
  ['finds another change running', { status: 503, body: { error: 'another change', code: 'organization-busy' } }],
] as const) {
  test(`the start ${name} after the payment: the page says that the payment is kept, and pays once`, async ({ page }) => {
    const seen = await checkoutWhoseStart(page, start)
    await page.goto('/checkout')
    await expect(purchaseButton(page)).toBeEnabled({ timeout: 10_000 })
    await purchaseButton(page).click()

    const said = page.getByRole('status').filter({ hasText: 'Your order is placed and your payment is kept' })
    await expect(said).toBeVisible()
    await expect(said).toContainText('it starts by itself')
    await expect(page.getByRole('heading', { name: 'Your order is placed and your payment is kept' })).toBeFocused()
    await expect(page.locator('body')).not.toContainText(/502|503|dial tcp|another change/)

    await expect(purchaseButton(page)).toHaveCount(0)
    await expect(page.getByRole('button', { name: 'Open my Organization' })).toBeEnabled()
    expect(seen.paid).toBe(1)

    // Coming back to the page orders nothing either: the cart went with the order.
    expect(await page.evaluate(() => localStorage.getItem('org-cart') ?? '')).not.toContain('demo-co')
    await page.reload()
    await expect(purchaseButton(page)).toBeDisabled({ timeout: 10_000 })
    expect(seen.paid).toBe(1)
  })
}
