/**
 * listOfferPlans — the plan-tier picker of the voucher issue form reads
 * the plan packages of the committed commerce offer (BSS-108), the same
 * document the storefront sells from. The catalog service's plan list is
 * gone; this test holds the reader to the offer:
 *
 *   - it asks the catalyst-api's /api/v1/commerce/offer;
 *   - only `plan.*` packages enter the list (add-ons never become a tier);
 *   - the slug is the sku without `plan.` (what plan_tier and the
 *     Organization's plan field hold);
 *   - the offer's own order is kept and the published price is passed
 *     through untouched;
 *   - an unreadable offer is an error, never an empty list.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { listOfferPlans } from './commerce.api'

const OFFER = {
  currency: 'OMR',
  packages: [
    { sku: 'plan.m', name: 'Medium', price_month: '4.490' },
    { sku: 'addon.backup', name: 'Backup', price_month: '1.000' },
    { sku: 'plan.s', name: 'Small', price_month: '2.490' },
  ],
}

const urls: string[] = []
let status = 200

beforeEach(() => {
  urls.length = 0
  status = 200
  globalThis.fetch = ((input: RequestInfo | URL) => {
    const url = typeof input === 'string' ? input : input.toString()
    urls.push(url)
    return Promise.resolve({
      ok: status >= 200 && status < 300,
      status,
      text: () => Promise.resolve(JSON.stringify(OFFER)),
      json: () => Promise.resolve(OFFER),
    } as unknown as Response)
  }) as typeof fetch
})

afterEach(() => {
  vi.restoreAllMocks()
})

describe('listOfferPlans (BSS-108)', () => {
  it('reads the plan packages of the committed offer, in its order, add-ons excluded', async () => {
    const plans = await listOfferPlans()
    expect(urls).toHaveLength(1)
    expect(urls[0]).toMatch(/\/v1\/commerce\/offer$/)
    expect(plans).toEqual([
      { sku: 'plan.m', slug: 'm', name: 'Medium', price_month: '4.490', currency: 'OMR' },
      { sku: 'plan.s', slug: 's', name: 'Small', price_month: '2.490', currency: 'OMR' },
    ])
  })

  it('reports an unreadable offer as an error, never an empty list', async () => {
    status = 503
    await expect(listOfferPlans()).rejects.toThrow('load offer: HTTP 503')
  })
})
