// checkout-refusal.spec.ts — a refused order is heard where it is said.
//
// Billing refuses an order whose price is not the one the page showed; the same
// number in another currency is another price. The customer's credit cannot pay
// an offer in another currency, so the page says that and asks for no second
// yes. Credit and a voucher in the currency of the offer pay it. The refusal
// appears in the one alert of the checkout page, which is in the page before anything is refused: a
// screen reader announces a change inside an alert it knows, not surely an alert
// that arrives together with its text. The browser's own accessibility tree says
// here what a screen reader is given.
//
// Hermetic: every /api/* call the page makes is answered here.

import { test, expect, type Page } from '@playwright/test'
import { stubOffer, stubPoolDomains } from './offer-stub'

const REFUSAL =
  'This offer is priced in USD, but your credit is kept in OMR. Credit can only pay for an offer in its own currency, so this order cannot be paid from your credit. No order was placed and nothing was taken from your credit.'
const PAYS = /Launch my Organization|Purchase|Order one more/

const CART = {
  apps: ['1'], addons: [], orgName: 'Demo Co', subdomain: 'demo-co', email: 'demo@example.com', tld: 'omani.homes',
  plan: 'm', planName: 'M', packageSku: 'plan.m',
}

const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) })

const quoteIn = (currency: string) => ({
  currency, price_source: 'offer:7', offer_version: 7, plan_id: 'm', package_sku: 'plan.m', plan_amount_baisa: 4490,
  topology: 'single-region', topology_amount_baisa: 0, lines: [], amount_baisa: 4490, amount_omr: 5, overage_mode: 'capped',
})

/** The page is priced in OMR, or in "opened"; when an order arrives the offer is in USD. */
async function mockBackend(page: Page, opened = 'OMR'): Promise<Record<string, unknown>[]> {
  const orders: Record<string, unknown>[] = []
  await stubOffer(page)
  await stubPoolDomains(page)
  await page.route('**/api/auth/me', (route) =>
    route.fulfill(json({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo User' } })))
  await page.route('**/api/tenant/check-slug/**', (route) => route.fulfill(json({ available: true })))
  await page.route('**/api/tenant/orgs', (route) =>
    route.request().method() === 'POST'
      ? route.fulfill(json({ id: 'tenant-1', slug: 'demo-co', name: 'Demo Co', status: 'pending_payment', parent_domain: 'omani.homes' }, 201))
      : route.fulfill(json([])))
  await page.route('**/api/billing/balance', (route) => route.fulfill(json({ credit_baisa: 100000, entries: [] })))
  await page.route('**/api/billing/quote', (route) => route.fulfill(json(quoteIn(opened))))
  await page.route('**/api/billing/checkout', (route) => {
    const body = route.request().postDataJSON()
    if (body.asks_only) return route.fulfill(json({ already_ordered: false }))
    orders.push(body)
    return route.fulfill(json({ error: 'the total of this order changed; nothing was paid', code: 'total-changed', quote: quoteIn('USD') }, 409))
  })
  await page.addInitScript((cart) => {
    localStorage.setItem('org-token', 'mock-jwt-token')
    localStorage.setItem('org-refresh-token', 'mock-refresh-token')
    localStorage.setItem('org-cart', JSON.stringify(cart))
  }, CART)
  return orders
}

/** The alerts as the browser hands them to a screen reader: how each is announced, and its text. */
async function announced(page: Page): Promise<{ id: number; live: unknown; atomic: unknown; text: string }[]> {
  const cdp = await page.context().newCDPSession(page)
  const { nodes } = await cdp.send('Accessibility.getFullAXTree')
  await cdp.detach()
  const byId = new Map(nodes.map((n) => [n.nodeId, n]))
  const textOf = (id: string): string => {
    const n = byId.get(id)
    if (n?.role?.value === 'StaticText') return String(n.name?.value ?? '')
    return (n?.childIds ?? []).map(textOf).join('')
  }
  return nodes.filter((n) => n.role?.value === 'alert' && !n.ignored).map((n) => {
    const property = (name: string) => n.properties?.find((p) => p.name === name)?.value.value
    return { id: n.backendDOMNodeId ?? 0, live: property('live'), atomic: property('atomic'), text: textOf(n.nodeId) }
  })
}

test('the same number in another currency: the refusal is announced in the alert that stood in the page, and nothing is ordered', async ({ page }) => {
  const orders = await mockBackend(page)
  await page.goto('/checkout')
  const button = page.getByRole('button', { name: /Launch my Organization/ })
  await expect(button).toBeEnabled({ timeout: 10_000 })

  const before = await announced(page)
  expect(before).toEqual([{ id: expect.any(Number), live: 'assertive', atomic: true, text: '' }])

  await button.click()
  await expect(page.getByRole('alert')).toHaveText(REFUSAL)
  expect(await announced(page)).toEqual([{ ...before[0], text: REFUSAL }])

  expect(orders.map((o) => [o.expected_total_baisa, o.expected_currency, o.expected_offer_version])).toEqual([[4490, 'OMR', 7]])
  await expect(page.getByTestId('checkout-total')).toHaveText('USD 4.490')
  await expect(page.getByRole('button', { name: PAYS })).toHaveCount(0)
})

test('opened with an offer in another currency: the alert stands in the page before it says so, and no button pays', async ({ page }) => {
  const orders = await mockBackend(page, 'USD')
  let answerBalance = () => {}
  const held = new Promise<void>((resolve) => { answerBalance = resolve })
  await page.route('**/api/billing/balance', async (route) => {
    await held
    await route.fulfill(json({ credit_baisa: 100000, entries: [] }))
  })
  await page.goto('/checkout')
  await expect(page.getByTestId('checkout-total')).toHaveText('USD 4.490', { timeout: 10_000 })
  const before = await announced(page)
  expect(before).toEqual([{ id: expect.any(Number), live: 'assertive', atomic: true, text: '' }])

  answerBalance()
  await expect(page.getByRole('alert')).toHaveText(REFUSAL)
  expect(await announced(page)).toEqual([{ ...before[0], text: REFUSAL }])
  await expect(page.getByRole('button', { name: PAYS })).toHaveCount(0)
  expect(orders).toEqual([])
})

test('opened with an offer in another currency: a voucher in that currency pays it, one in the other does not', async ({ page }) => {
  const orders = await mockBackend(page, 'USD')
  await page.route('**/api/billing/vouchers/redeem-preview', (route) => {
    const { code } = route.request().postDataJSON()
    return route.fulfill(json({ code, credit_omr: 5, currency: code === 'DOLLARS' ? 'USD' : 'OMR', description: '', active: true, accepting_redemptions: true }))
  })
  await page.route('**/api/billing/checkout', (route) => {
    const body = route.request().postDataJSON()
    if (body.asks_only) return route.fulfill(json({ already_ordered: false }))
    orders.push(body)
    return route.fulfill(json({ paid_by_credit: true, order_id: 'order-1' }))
  })
  await page.goto('/checkout')
  await expect(page.getByTestId('checkout-other-credit')).toHaveText(/Credit in OMR, not for this offer\s*OMR 100\.000/, { timeout: 10_000 })
  await expect(page.getByText('Due now')).toHaveCount(0)

  const field = page.getByPlaceholder('e.g. OPENOVA-DEV-2026')
  await field.fill('RIALS')
  await expect(page.getByTestId('checkout-voucher-needed')).toHaveText(
    'This offer is priced in USD, but this voucher gives credit in OMR. Credit can only pay for an offer in its own currency. A voucher worth at least USD 4.490 is needed for this order: enter its code in place of this one.')
  await expect(page.getByRole('button', { name: PAYS })).toHaveCount(0)
  expect(orders).toEqual([])

  await field.fill('DOLLARS')
  await expect(page.getByRole('alert')).toHaveText('')
  await expect(page.getByText('Credit available').locator('..')).toContainText(/USD.*5\.000/)
  await page.getByRole('button', { name: /Launch my Organization/ }).click()
  await expect.poll(() => orders.map((o) => [o.promo_code, o.expected_currency, o.expected_total_baisa])).toEqual([['DOLLARS', 'USD', 4490]])
})

test('credit in two currencies: the offer is paid from the one in its own, and only that is counted as due', async ({ page }) => {
  const orders = await mockBackend(page, 'USD')
  await page.route('**/api/billing/balance', (route) => route.fulfill(json({
    credit_baisa: 100000, entries: [], credits: [{ currency: 'OMR', credit_baisa: 100000 }, { currency: 'USD', credit_baisa: 1000 }] })))
  await page.goto('/checkout')
  await expect(page.getByTestId('checkout-voucher-needed')).toHaveText(
    'Your credit does not cover this order. A voucher for the missing USD 3.490 is needed: enter its code in the voucher field above.', { timeout: 10_000 })
  await expect(page.getByText('Still missing')).toBeVisible()
  await expect(page.getByRole('button', { name: PAYS })).toBeDisabled()
  expect(orders).toEqual([])
})

test('a refusal at the sign-in is announced in an alert that stood in the page', async ({ page }) => {
  await mockBackend(page)
  await page.addInitScript(() => { localStorage.removeItem('org-token'); localStorage.removeItem('org-refresh-token') })
  await page.route('**/api/auth/magic-link', (route) => route.fulfill(json({ message: 'sent', expires_in_sec: 600 })))
  await page.route('**/api/auth/verify', (route) => route.fulfill(json({ error: 'invalid or expired code' }, 401)))
  await page.goto('/checkout')
  await page.getByRole('button', { name: /code/i }).first().click()
  const pin = page.getByTestId('checkout-pin').locator('input')
  await expect(pin.first()).toBeVisible({ timeout: 10_000 })
  const before = await announced(page)
  expect(before).toEqual([{ id: expect.any(Number), live: 'assertive', atomic: true, text: '' }])

  await pin.first().focus()
  await page.keyboard.type('123456')
  await expect(page.getByRole('alert')).not.toHaveText('')
  const after = await announced(page)
  expect(after).toHaveLength(1)
  expect(after[0].id).toBe(before[0].id)
  expect(after[0].text).toBe((await page.getByTestId('checkout-signin-error').textContent())?.trim())
})
