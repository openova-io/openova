// Marketplace — the BSS package document feeding the six-step wizard (#6971).
//
// Renders the REAL pages against `npm run build && npm run preview` with the
// offer the storefront reads from its own origin (GET /api/billing/offer)
// served by page.route() (offer-stub.ts), in the same hermetic shape as
// customer-journey.spec.ts.
//
//   step 1 /plans   — the comparison table, no checkboxes; choosing continues
//                     to Stack with the package sku and its tail in the cart
//   step 3 /addons  — the chosen package's optional features are the add-ons
//                     (M: Backup 1.500), included ones read-only (XL: Backup),
//                     ticking writes the BSS SKU; no catalog add-on exists
//   /review         — the add-on line shows as any add-on; a plan change prunes
//   /checkout       — the add-on line, the total, and both POST bodies
//   unavailable     — the offer answers 404, 503, a body with no package, or
//                     the request fails: /plans says prices are unavailable,
//                     with no plan cards and no way on; /addons says the same
//                     and offers nothing to tick
//
// READ-ONLY against clusters: no kubectl, no chart bumps, no Pod ops.

import { test, expect, type Page } from '@playwright/test'
import { FIXTURE, failOffer, recordCatalogReads, stubOffer, stubPoolDomains } from './offer-stub'

const APPS = [
  { id: '1', name: 'WordPress', slug: 'wordpress', tagline: 'Website & blog platform', description: 'Blogs and sites.', category: 'cms', icon: 'W', color: '#21759b', free: true, features: [], website: '', license: 'GPL-2.0', system: false, kind: 'business', deployable: true, dependencies: [] },
]

async function mockPackages(page: Page, status = 200, body: unknown = FIXTURE): Promise<void> {
  await stubOffer(page, status, body)
}

// The storefront's other reads: the app catalog, the industries, the slug.
async function mockCatalog(page: Page): Promise<void> {
  await page.route('**/api/catalog/apps**', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(APPS) }),
  )
  await page.route('**/api/catalog/industries', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: '[]' }),
  )
  await stubPoolDomains(page)
  await page.route('**/api/tenant/check-slug/**', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ available: true }) }),
  )
}

// #6971 — the /review and /checkout totals are the SERVER's: both pages POST
// the checkout body's pricing fields to /billing/quote and render the lines
// and total it answers with, summing nothing themselves. This stand-in prices
// the request the way billing does from the same document mockPackages
// serves (plan from the package, `addon.*` from its cells — 0 and redundant
// when the package includes it — and two ids of the old catalog, so a page
// that still sent one would show its line) so the assertions below are about
// what the pages RENDER from a quote, not about a hand-typed total. `capture`
// receives every body the pages sent.
const QUOTE_PLAN_BAISA: Record<string, number> = { 'plan.s': 5000, 'plan.m': 9000, 'plan.l': 15000, 'plan.xl': 30000 }
const QUOTE_ADDON_BAISA: Record<string, { name: string; amount: number; includedOn?: string[] }> = {
  'addon.backup': { name: 'Backup', amount: 1500, includedOn: ['plan.xl'] },
  'addon.dedicated-ip': { name: 'Dedicated IP address', amount: 2000 },
  ips: { name: 'Intrusion Prevention', amount: 3000 },
  waf: { name: 'Web Application Firewall', amount: 2000 },
}
async function mockQuote(page: Page, capture?: (body: any) => void): Promise<void> {
  await page.route('**/api/billing/quote', (route) => {
    const body = JSON.parse(route.request().postData() || '{}')
    capture?.(body)
    const pkg: string = body.package_sku || ''
    const planAmount = QUOTE_PLAN_BAISA[pkg] ?? 9000
    const lines = (body.addons || []).flatMap((sku: string) => {
      const a = QUOTE_ADDON_BAISA[sku]
      if (!a) return []
      const redundant = Boolean(a.includedOn?.includes(pkg))
      return [{ sku, name: a.name, amount_baisa: redundant ? 0 : a.amount, ...(redundant ? { redundant: true } : {}) }]
    })
    const topologyAmount = body.topology === 'active-hot-standby' ? 5000 : 0
    const total = planAmount + topologyAmount + lines.reduce((s: number, l: any) => s + l.amount_baisa, 0)
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        currency: 'OMR',
        price_source: pkg ? 'bss:OpenOva plans@2026-09-11' : 'catalog',
        package_sku: pkg || undefined,
        plan_id: body.plan_id,
        plan_amount_baisa: planAmount,
        topology: body.topology || 'single-region',
        topology_amount_baisa: topologyAmount,
        lines,
        amount_baisa: total,
        amount_omr: Math.ceil(total / 1000),
      }),
    })
  })
}

async function seedCart(page: Page, overrides: Record<string, unknown>): Promise<void> {
  const cart = {
    plan: 'm',
    planName: 'M',
    apps: ['1'],
    addons: [],
    orgName: 'Demo Co',
    subdomain: 'demo-co',
    email: 'demo@example.com',
    tld: 'omani.homes',
    agents: [],
    appConfigs: {},
    packageSku: 'plan.m',
    ...overrides,
  }
  // Init scripts run on EVERY navigation; seed once per tab so a step that
  // navigates (Choose → /apps) is not re-seeded with the starting cart.
  await page.addInitScript((value) => {
    try {
      if (sessionStorage.getItem('pw-cart-seeded')) return
      localStorage.setItem('org-cart', JSON.stringify(value))
      sessionStorage.setItem('pw-cart-seeded', '1')
    } catch (_) {}
  }, cart)
}

async function readCart(page: Page): Promise<any> {
  return page.evaluate(() => JSON.parse(localStorage.getItem('org-cart') || 'null'))
}

// ────────────────────────────────────────────────────────────────────────
// Step 1 — /plans
// ────────────────────────────────────────────────────────────────────────

test.describe('step 1: package comparison table (/plans, #6971)', () => {
  test.beforeEach(async ({ page }) => {
    await mockCatalog(page)
  })

  test('renders S/M/L/XL with prices, included quantities, the three cell states and the up-sell hint — and no checkboxes', async ({ page }) => {
    await mockPackages(page)
    await page.goto('/plans')

    const table = page.getByTestId('package-table')
    await expect(table).toBeVisible({ timeout: 10_000 })

    // Columns, in the server's order, with price + includes.
    const headers = page.locator('thead th.pk-col')
    await expect(headers).toHaveCount(4)
    await expect(headers.nth(0)).toContainText('S')
    await expect(headers.nth(0)).toContainText('9.000')
    await expect(headers.nth(0)).toContainText('1 vCPU')
    await expect(headers.nth(0)).toContainText('2 GB RAM')
    await expect(headers.nth(0)).toContainText('25 GB storage')
    await expect(headers.nth(0)).toContainText('50 Mbps')
    await expect(headers.nth(3)).toContainText('XL')
    await expect(headers.nth(3)).toContainText('72.000')

    // One row per feature.
    await expect(page.locator('tbody tr')).toHaveCount(15)

    // Included → ✓; Optional → muted "add-on" + price + hint; Not offered → —.
    const backupXL = page.getByTestId('package-cell-backup-plan.xl')
    await expect(backupXL).toHaveAttribute('data-state', 'included')
    await expect(backupXL).toContainText('✓')
    await expect(backupXL.locator('.pk-hint')).toHaveCount(0)

    const backupS = page.getByTestId('package-cell-backup-plan.s')
    await expect(backupS).toHaveAttribute('data-state', 'optional')
    await expect(backupS.locator('.pk-addon-tag')).toHaveText('add-on')
    await expect(backupS).toContainText('+ 1.500 OMR')
    await expect(backupS.locator('.pk-hint')).toHaveText('Included from XL')

    const ipS = page.getByTestId('package-cell-dedicated-ip-plan.s')
    await expect(ipS).toHaveAttribute('data-state', 'not_offered')
    await expect(ipS).toHaveText('—')

    // Quantity feature shows the included amount with its unit.
    await expect(page.getByTestId('package-cell-bandwidth-plan.l')).toHaveText('250 Mbps')

    // Nothing to tick on step 1 — add-ons are picked on step 3.
    await expect(table.getByRole('checkbox')).toHaveCount(0)

    // Default recommendation is the middle package, M, and it is pre-selected
    // the way the legacy deck pre-selects the popular plan.
    await expect(page.getByTestId('package-col-plan.m')).toHaveAttribute('data-recommended', 'true')
    await expect(page.getByTestId('package-col-plan.s')).toHaveAttribute('data-recommended', 'false')
    await expect(page.locator('.pk-hat')).toHaveText(/Recommended/i)
    await expect(page.getByTestId('package-col-plan.m')).toHaveAttribute('data-selected', 'true')
    const cart = await readCart(page)
    expect(cart.plan).toBe('m')
    expect(cart.planName).toBe('M')
    expect(cart.packageSku).toBe('plan.m')

    // No legacy deck underneath the table.
    await expect(page.locator('.pcard')).toHaveCount(0)
  })

  test('?recommended=plan.l moves the highlight', async ({ page }) => {
    await mockPackages(page)
    await page.goto('/plans?recommended=plan.l')
    await expect(page.getByTestId('package-table')).toBeVisible({ timeout: 10_000 })
    await expect(page.getByTestId('package-col-plan.l')).toHaveAttribute('data-recommended', 'true')
    await expect(page.getByTestId('package-col-plan.m')).toHaveAttribute('data-recommended', 'false')
  })

  test('choosing a package stamps the plan id and the sku of that package and continues to Stack', async ({ page }) => {
    await mockPackages(page)
    // A BSS add-on picked earlier for M that XL includes as standard.
    await seedCart(page, { plan: 'm', packageSku: 'plan.m', addons: ['ips', 'addon.backup'] })
    await page.goto('/plans')
    await expect(page.getByTestId('package-table')).toBeVisible({ timeout: 10_000 })
    await expect(page.getByTestId('package-col-plan.m')).toHaveAttribute('data-selected', 'true')

    await page.getByTestId('package-choose-plan.xl').click()
    await page.waitForURL(/\/apps/, { timeout: 10_000 })
    const cart = await readCart(page)
    expect(cart.plan).toBe('xl')
    expect(cart.planName).toBe('XL')
    expect(cart.packageSku).toBe('plan.xl')
    // The BSS add-on XL includes is dropped; a catalog id is not part of the
    // journey once there is a document (its price is not in the price book).
    expect(cart.addons).toEqual([])
  })

  // There is no built-in deck. When the offer cannot be read, or holds no
  // package, the step says prices are unavailable and offers no plan: a
  // storefront never sells from a list the offer does not hold.
  for (const [label, answer, logged] of [
    ['answers 404', (page: Page) => mockPackages(page, 404, { error: 'no offer is published yet' }), /\/api\/billing\/offer answered 404\./],
    ['answers 503', (page: Page) => mockPackages(page, 503, { error: 'down' }), /\/api\/billing\/offer answered 503\./],
    ['holds no package', (page: Page) => mockPackages(page, 200, { currency: 'OMR', price_book: 'OpenOva plans', packages: [], features: [] }), /answered an offer with no valid package\./],
    ['is not the offer', (page: Page) => mockPackages(page, 200, { error: 'not here' }), /answered a body that is not the offer\./],
    ['request fails at the network layer', (page: Page) => failOffer(page), /\/api\/billing\/offer unreachable \(/],
  ] as const) {
    test(`says prices are unavailable, with no plan cards and the continue control disabled, and logs once, when the offer ${label}`, async ({ page }) => {
      const warnings: string[] = []
      page.on('console', (m) => {
        if (m.type() === 'warning' && m.text().includes('[packages]')) warnings.push(m.text())
      })
      const catalogReads = recordCatalogReads(page)
      await answer(page)
      await page.goto('/plans')

      const notice = page.getByTestId('packages-unavailable')
      await expect(notice).toBeVisible({ timeout: 10_000 })
      await expect(notice.locator('.pk-sub')).toHaveText('Prices are unavailable. Please try again shortly.')
      await expect(page.locator('.pcard')).toHaveCount(0)
      await expect(page.getByTestId('package-table')).toHaveCount(0)
      await expect(page.getByTestId('package-ladder')).toHaveCount(0)
      await expect(page.getByTestId('packages-unavailable-continue')).toBeDisabled()
      await expect(page.getByRole('link', { name: /Continue to Stack/ })).toHaveCount(0)
      expect(warnings, 'one warning, not zero and not one per retry').toHaveLength(1)
      expect(warnings[0]).toMatch(logged)
      expect(catalogReads, 'no catalog price list is read in its place').toEqual([])
    })
  }

  test('the offer is read from the page\'s own origin, and nothing else is asked for a price', async ({ page }) => {
    const priceReads: string[] = []
    page.on('request', (req) => {
      const u = new URL(req.url())
      if (u.pathname.startsWith('/api/billing/') || u.hostname.startsWith('chargeback.')) priceReads.push(req.url())
    })
    const catalogReads = recordCatalogReads(page)
    await mockPackages(page)
    await page.goto('/plans')
    await expect(page.getByTestId('package-table')).toBeVisible({ timeout: 10_000 })
    expect(priceReads).toEqual([new URL('/api/billing/offer', page.url()).href])
    expect(catalogReads).toEqual([])
  })

  // The founder rule after PR #6972 (the fallback deck once rendered as a bare
  // list because its stylesheet was missing from the PRODUCTION bundle): a
  // fallback is proven by its COMPUTED layout against `astro build` + `astro
  // preview`, never by text or by the dev server, which injects every
  // stylesheet regardless. #7909 — the fallback is now the plain notice.
  test('the prices-unavailable notice keeps its stylesheet in the production build — centred heading, fixed continue bar, no deck', async ({ page }, testInfo) => {
    await mockPackages(page, 404, { error: 'no offer is published yet' })
    const response = await page.goto('/plans')

    // The server sends the loading notice, never a plan list of its own.
    const html = await response!.text()
    expect(html).toContain('Pick a package')
    expect(html).toContain('data-testid="packages-loading"')
    expect(html).not.toContain('Pick a plan')

    const notice = page.getByTestId('packages-unavailable')
    await expect(notice).toBeVisible({ timeout: 10_000 })
    // Browser defaults would be a left-aligned, normal-weight heading and a
    // static bar in the flow.
    await expect(notice.locator('.pk-title')).toHaveCSS('text-align', 'center')
    await expect(notice.locator('.pk-title')).toHaveCSS('font-weight', '700')
    await expect(notice.locator('.pk-sub')).toHaveCSS('text-align', 'center')
    await expect(notice).not.toHaveCSS('max-width', 'none')
    await expect(page.locator('.float-nav')).toHaveCSS('position', 'fixed')
    await expect(page.locator('.pcard')).toHaveCount(0)

    await page.screenshot({ path: testInfo.outputPath('plans-prices-unavailable.png'), fullPage: false })
  })

  test('the table path is styled too: the comparison table lays out as a table with the recommended hat', async ({ page }, testInfo) => {
    await mockPackages(page)
    await page.goto('/plans')
    const table = page.getByTestId('package-table')
    await expect(table).toBeVisible({ timeout: 10_000 })
    await expect(table).toHaveCSS('border-collapse', 'separate')
    await expect(table).toHaveCSS('table-layout', 'fixed')
    await expect(page.locator('.pk-hat')).toHaveCSS('display', 'block')
    await expect(page.locator('thead th.pk-col').first()).not.toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
    await expect(page.locator('.float-nav')).toHaveCSS('position', 'fixed')
    await page.screenshot({ path: testInfo.outputPath('plans-package-table.png'), fullPage: false })
  })
})

// ────────────────────────────────────────────────────────────────────────
// Step 3 — /addons
// ────────────────────────────────────────────────────────────────────────

test.describe('step 3: add-ons are the chosen package\'s optional features (/addons, #6971)', () => {
  test.beforeEach(async ({ page }) => {
    await mockCatalog(page)
  })

  test('for M: Backup is a 1.500 add-on with the hint, included features are read-only, catalog twins are hidden', async ({ page }) => {
    await mockPackages(page)
    await seedCart(page, { plan: 'm', planName: 'M', packageSku: 'plan.m' })
    await page.goto('/addons')

    // Included in your package — read-only, no price, no toggle.
    const included = page.getByTestId('addons-included')
    await expect(included).toBeVisible({ timeout: 10_000 })
    await expect(included.getByRole('heading', { name: /Included in your package/i })).toBeVisible()
    await expect(included).toContainText('M · INCLUDED')
    await expect(included.getByTestId('addons-included-ssl')).toContainText('Unlimited free SSL')
    await expect(included.getByTestId('addons-included-ssl')).toContainText('Included')
    await expect(included.getByRole('button')).toHaveCount(0)
    // Backup is optional on M, so it is NOT in the included group.
    await expect(included.getByTestId('addons-included-backup')).toHaveCount(0)

    // Optional extras — BSS add-ons.
    const backup = page.getByTestId('addon-tile-addon.backup')
    await expect(backup).toBeVisible()
    await expect(backup).toContainText('Backup')
    await expect(backup).toContainText('+OMR 1.500')
    await expect(backup).toContainText('Included from XL')
    await expect(page.getByTestId('addon-tile-addon.dedicated-ip')).toContainText('+OMR 2.000')

    // With the document no catalog add-on is offered — only the BSS add-ons
    // carry a price. The twins (Daily Backup, Custom Domain, WAF) and the one
    // with no twin (IPS) are all absent.
    await expect(page.getByTestId('addon-tile-daily-backup')).toHaveCount(0)
    await expect(page.getByTestId('addon-tile-custom-domain')).toHaveCount(0)
    await expect(page.getByTestId('addon-tile-waf')).toHaveCount(0)
    await expect(page.getByTestId('addon-tile-ips')).toHaveCount(0)
    await expect(page.locator('[data-testid^="addon-tile-"]:not([data-testid^="addon-tile-addon."])')).toHaveCount(0)

    // Ticking writes the BSS SKU into the cart's one add-on list.
    await backup.click()
    await expect(backup).toHaveClass(/checked/)
    expect((await readCart(page)).addons).toEqual(['addon.backup'])
  })

  test('for XL: Backup is in the included group and not an add-on; Dedicated IP is still optional', async ({ page }) => {
    await mockPackages(page)
    await seedCart(page, { plan: 'xl', planName: 'XL', packageSku: 'plan.xl' })
    await page.goto('/addons')
    const included = page.getByTestId('addons-included')
    await expect(included).toBeVisible({ timeout: 10_000 })
    await expect(included).toContainText('XL · INCLUDED')
    await expect(included.getByTestId('addons-included-backup')).toContainText('Backup')
    await expect(page.getByTestId('addon-tile-addon.backup')).toHaveCount(0)
    await expect(page.getByTestId('addon-tile-addon.dedicated-ip')).toBeVisible()
  })

  test('for S: a not-offered feature (Dedicated IP) appears nowhere', async ({ page }) => {
    await mockPackages(page)
    await seedCart(page, { plan: 's', planName: 'S', packageSku: 'plan.s' })
    await page.goto('/addons')
    await expect(page.getByTestId('addons-included')).toBeVisible({ timeout: 10_000 })
    await expect(page.getByTestId('addon-tile-addon.dedicated-ip')).toHaveCount(0)
    await expect(page.getByTestId('addons-included-dedicated-ip')).toHaveCount(0)
    await expect(page.getByTestId('addon-tile-addon.backup')).toBeVisible()
  })

  test('with the offer down the step says prices are unavailable and offers no add-on, from no other list', async ({ page }) => {
    const catalogReads = recordCatalogReads(page)
    await mockPackages(page, 503, { error: 'down' })
    await seedCart(page, { plan: 'm', planName: 'M', packageSku: 'plan.m' })
    await page.goto('/addons')
    await expect(page.getByTestId('addons-notice')).toHaveText('Prices are unavailable. Please try again shortly.', { timeout: 10_000 })
    await expect(page.locator('[data-testid^="addon-tile-"]')).toHaveCount(0)
    await expect(page.getByTestId('addons-included')).toHaveCount(0)
    expect(catalogReads).toEqual([])
  })
})

// ────────────────────────────────────────────────────────────────────────
// Review + Checkout
// ────────────────────────────────────────────────────────────────────────

test.describe('review and checkout carry the package and its add-ons (#6971)', () => {
  test.beforeEach(async ({ page }) => {
    await mockCatalog(page)
    await page.route('**/api/auth/me', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo User' } }) }),
    )
    // Billing settles an order from credit only, so the customer holds enough
    // credit for the order: with less, Purchase stays disabled.
    await page.route('**/api/billing/balance', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ credit_baisa: 100000, entries: [] }) }),
    )
    await page.addInitScript(() => {
      try {
        localStorage.setItem('org-token', 'mock-jwt-token')
        localStorage.setItem('org-refresh-token', 'mock-refresh-token')
      } catch (_) {}
    })
  })

  test('/review lists the BSS add-on like any add-on and a plan change to XL prunes it', async ({ page }) => {
    const quotes: any[] = []
    await mockQuote(page, (b) => quotes.push(b))
    await mockPackages(page)
    await page.route('**/api/tenant/orgs', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: '[]' }),
    )
    // A catalog id (IPS) left in the cart from before the document existed:
    // it is not in the price book, so the page drops it on load and the
    // quote is re-asked without it.
    await seedCart(page, { plan: 'm', planName: 'M', packageSku: 'plan.m', addons: ['ips', 'addon.backup'] })
    await page.goto('/review')

    const side = page.locator('.side-card')
    await expect(side).toBeVisible({ timeout: 10_000 })
    await expect(side).toContainText('Backup')
    await expect(side).toContainText('+OMR 1.500')
    // 9.000 (plan M) + 1.500 (Backup); nothing for the catalog id.
    await expect(side.locator('.total-row')).toContainText('OMR 10.500')
    await expect(side).not.toContainText('Intrusion Prevention')
    expect((await readCart(page)).addons).toEqual(['addon.backup'])

    // Change the plan to XL on this step: Backup is included there, so the
    // BSS add-on is dropped.
    await page.locator('input[type="radio"][name="plan"][value="xl"]').check()
    await expect(side.locator('.total-row')).toContainText('OMR 30.000')
    await expect(side).not.toContainText('Backup')
    const cart = await readCart(page)
    expect(cart.plan).toBe('xl')
    expect(cart.packageSku).toBe('plan.xl')
    expect(cart.addons).toEqual([])

    // Every figure above came from /billing/quote, re-asked with the cart as
    // it stood: M with the BSS add-on, then XL with the pruned list.
    expect(quotes.length).toBeGreaterThanOrEqual(2)
    expect(quotes.some((q) => q.plan_id === 'm' && q.package_sku === 'plan.m' && JSON.stringify(q.addons) === JSON.stringify(['addon.backup']) && q.topology === 'single-region')).toBe(true)
    expect(quotes[quotes.length - 1]).toMatchObject({ plan_id: 'xl', package_sku: 'plan.xl', addons: [] })
  })

  test('/checkout shows the add-on line, the total, and both POSTs carry addons + package_sku', async ({ page }) => {
    const bodies: Record<string, any> = {}
    await mockQuote(page, (b) => { bodies.quote = b })
    await mockPackages(page)
    await page.route('**/api/tenant/orgs', (route) => {
      if (route.request().method() === 'POST') {
        bodies.org = JSON.parse(route.request().postData() || '{}')
        return route.fulfill({ status: 201, contentType: 'application/json', body: JSON.stringify({ id: 'org-1', slug: 'demo-co', name: 'Demo Co', status: 'pending_payment' }) })
      }
      return route.fulfill({ status: 200, contentType: 'application/json', body: '[]' })
    })
    await page.route('**/api/billing/checkout', (route) => {
      bodies.checkout = JSON.parse(route.request().postData() || '{}')
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ order_id: 'order-1', paid_by_credit: true }) })
    })
    await page.route('**/api/provisioning/start', (route) => {
      bodies.provision = JSON.parse(route.request().postData() || '{}')
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ id: 'prov-1', status: 'running', steps: [] }) })
    })
    // The post-checkout redirect leaves the storefront; sink it so the test stays hermetic.
    await page.route('https://console.**', (route) => route.fulfill({ status: 200, contentType: 'text/html', body: '<title>console</title>' }))

    await seedCart(page, { plan: 'm', planName: 'M', packageSku: 'plan.m', addons: ['addon.backup', 'addon.dedicated-ip'] })
    await page.goto('/checkout')

    await expect(page.getByText(/Order summary/i)).toBeVisible({ timeout: 10_000 })
    const summary = page.getByText(/Order summary/i).locator('..')
    await expect(summary).toContainText('+ Backup')
    await expect(summary).toContainText('OMR 1.500')
    await expect(summary).toContainText('+ Dedicated IP address')
    await expect(page.getByTestId('checkout-total')).toContainText('OMR 12.500')

    // The summary is the server's quote of the checkout body's pricing fields.
    expect(bodies.quote, 'billing quote body captured').toBeTruthy()
    expect(bodies.quote).toMatchObject({ plan_id: 'm', package_sku: 'plan.m', addons: ['addon.backup', 'addon.dedicated-ip'], topology: 'single-region' })

    const purchase = page.getByRole('button', { name: /Purchase|Launch my Organization/i }).first()
    await expect(purchase).toBeVisible()
    await Promise.all([
      page.waitForRequest((r) => r.url().includes('/api/provisioning/start') && r.method() === 'POST', { timeout: 15_000 }),
      purchase.click(),
    ])

    expect(bodies.org, 'Organization create body captured').toBeTruthy()
    expect(bodies.org.plan_id).toBe('m')
    expect(bodies.org.package_sku).toBe('plan.m')
    expect(bodies.org.addons).toEqual(['addon.backup', 'addon.dedicated-ip'])

    expect(bodies.checkout, 'billing checkout body captured').toBeTruthy()
    expect(bodies.checkout.plan_id).toBe('m')
    expect(bodies.checkout.package_sku).toBe('plan.m')
    expect(bodies.checkout.addons).toEqual(['addon.backup', 'addon.dedicated-ip'])
  })
})
