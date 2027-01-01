// checkout-refusal.spec.ts — a refused order is heard where it is said.
//
// Billing refuses an order whose price is not the one the page showed; the same
// number in another currency is another price. The customer's credit cannot pay
// an offer in another currency, so the page says that and asks for no second
// yes. The refusal appears in the one
// alert of the checkout page, which is in the page before anything is refused: a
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
