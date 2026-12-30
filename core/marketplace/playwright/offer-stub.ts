// offer-stub.ts — the storefront's one price read, stubbed for the browser tests.
//
// The storefront reads every price from ONE same-origin document,
// GET /api/billing/offer (packages.ts::loadPublicPackages). The specs serve the
// contract fixture there instead of seeding a host into the page. Icons are
// the one place a page names the chargeback host: a relative icon path
// resolves against https://chargeback.<sovereign-fqdn>, derived from the
// marketplace.<sovereign-fqdn> the page is served on — so the icon tests load
// the page under that name (atMarketplaceHost) and the preview answers it.
//
// The catalog endpoints the storefront still reads are the app catalog, the
// industries and the regions. recordCatalogReads keeps every other
// /api/catalog/ request a page makes, so a spec can assert that no step reads
// a catalog price list.
//
// This file is a helper, not a spec: playwright.config.ts matches *.spec.ts.

import type { Page } from '@playwright/test'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'

// The package is `"type": "module"`, so the helper runs as ESM: no __dirname.
const HERE = fileURLToPath(new URL('.', import.meta.url))

/** A fixture document from core/marketplace/fixtures. */
export function readFixture(name: string): any {
  return JSON.parse(readFileSync(join(HERE, '..', 'fixtures', name), 'utf8'))
}

/** The contract fixture: S/M/L/XL with Backup and a dedicated IP address. */
export const FIXTURE = readFixture('public-packages.json')

/** The one path the storefront reads prices from. */
export const OFFER_ROUTE = '**/api/billing/offer'

/** A Sovereign's marketplace host, and the chargeback host derived from it. */
export const MARKETPLACE_ORIGIN = 'https://marketplace.t99.omani.works'
export const ICON_ORIGIN = 'https://chargeback.t99.omani.works'

const PREVIEW = process.env.MARKETPLACE_BASE_URL || 'http://localhost:4321'

/** Serve `body` with `status` as the offer. */
export async function stubOffer(page: Page, status = 200, body: unknown = FIXTURE): Promise<void> {
  await page.route(OFFER_ROUTE, (route) =>
    route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) }),
  )
}

/** The offer request fails on the network. */
export async function failOffer(page: Page): Promise<void> {
  await page.route(OFFER_ROUTE, (route) => route.abort('failed'))
}

/**
 * Answer every request to MARKETPLACE_ORIGIN from the preview server, so a
 * page loaded as https://marketplace.t99.omani.works/... runs the real build.
 * Register it BEFORE stubOffer: the route registered last wins, so the offer
 * stub still answers the offer request.
 */
export async function atMarketplaceHost(page: Page): Promise<void> {
  await page.route(`${MARKETPLACE_ORIGIN}/**`, async (route) => {
    const u = new URL(route.request().url())
    const response = await route.fetch({ url: PREVIEW + u.pathname + u.search })
    await route.fulfill({ response })
  })
}

const CATALOG_READS_ALLOWED = ['/api/catalog/apps', '/api/catalog/industries', '/api/catalog/regions']

/** Every /api/catalog/ path the page requests other than apps, industries and regions. */
export function recordCatalogReads(page: Page): string[] {
  const seen: string[] = []
  page.on('request', (req) => {
    const path = new URL(req.url()).pathname
    if (!path.startsWith('/api/catalog/')) return
    if (CATALOG_READS_ALLOWED.some((p) => path === p || path.startsWith(p + '/'))) return
    seen.push(path)
  })
  return seen
}

/** The domains the stand-in installation serves (/order-domains.json). */
export async function stubPoolDomains(page: Page, domains: string[] = ['omani.homes']): Promise<void> {
  await page.route('**/order-domains.json', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ domains }) }),
  )
}
