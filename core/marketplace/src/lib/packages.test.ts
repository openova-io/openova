// packages.test.ts — #6971: the offer feeding the wizard.
//
// Fed from fixtures/public-packages.json, a body in the exact shape billing
// serves at GET /api/billing/offer. Four groups of assertions:
//
//   1. step 1 — the render model shows the THREE states and the "Included from
//      XL" hint, and the recommended column follows ?recommended=;
//   2. the icon origin and the loader's two results: `ok`, or `unavailable`
//      for a failed request, any non-2xx status, a body that is not the
//      contract or an offer with no package — logged exactly ONCE per page;
//   3. step 1 → cart: choosing a package writes the sku's tail as the plan id
//      plus the package sku;
//   4. step 3 — the chosen package's optional features ARE the add-ons (M lists
//      Backup at 1.500 with the hint; XL has Backup in the included group), and
//      a package change prunes an add-on the new package no longer offers.
//
// Plus a markup contract in the redeemMarkupContract.test.ts shape: /plans
// mounts PackageTable, PackageTable holds no built-in deck and no checkbox,
// says when prices are unavailable, AddonsStep consumes the document —
// asserted against the files on disk rather than a reconstruction.

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import {
  buildPackageTable,
  documentOf,
  funnelAddonsFor,
  hideOnError,
  includesLines,
  loadPublicPackages,
  minorUnits,
  OFFER_PATH,
  PACKAGE_STRINGS,
  packageForCart,
  parsePublicPackages,
  planIdForPackage,
  pruneAddonsForPackage,
  recommendedSku,
  resetPackagesLogOnce,
  skuTail,
  type PublicPackages,
} from './packages';
import { composeChargebackURL } from './config';
import { readCart, setPackage } from './cart';

const ROOT = join(__dirname, '..', '..');
const FIXTURE_PATH = join(ROOT, 'fixtures', 'public-packages.json');

function fixture(): unknown {
  return JSON.parse(readFileSync(FIXTURE_PATH, 'utf8'));
}

function parsed(): PublicPackages {
  const p = parsePublicPackages(fixture());
  if (!p) throw new Error('fixture does not parse — the test fixture is broken');
  return p;
}

/** A Response-like for loadPublicPackages without touching the network. */
function response(status: number, body: unknown): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
  } as unknown as Response;
}

// ---------------------------------------------------------------------------
// 1. Step 1 — render model from the contract fixture.
// ---------------------------------------------------------------------------

describe('the contract fixture parses', () => {
  it('has four packages in the server order and the fifteen features', () => {
    const p = parsed();
    expect(p.currency).toBe('OMR');
    expect(p.packages.map(x => x.sku)).toEqual(['plan.s', 'plan.m', 'plan.l', 'plan.xl']);
    expect(p.features).toHaveLength(15);
    expect(p.price_book).toBe('OpenOva plans');
    expect(p.prices_as_of).toBe('2026-09-11');
  });

  it('rejects a body with no packages (the fallback trigger), and non-contract bodies', () => {
    expect(parsePublicPackages({ ...(fixture() as object), packages: [] })).toBeNull();
    expect(parsePublicPackages({ currency: 'OMR' })).toBeNull();
    expect(parsePublicPackages(null)).toBeNull();
    expect(parsePublicPackages('nope')).toBeNull();
    expect(parsePublicPackages([])).toBeNull();
  });

  it('drops a malformed package or cell instead of failing the whole table', () => {
    const raw = fixture() as any;
    raw.packages.push({ sku: 'plan.broken' }); // no name / price
    raw.features[0].cells['plan.s'] = { state: 'maybe' }; // unknown state
    const p = parsePublicPackages(raw)!;
    expect(p.packages).toHaveLength(4);
    expect(p.features[0].cells['plan.s']).toBeUndefined();
  });
});

describe('step 1: the table renders the three states and the hint', () => {
  const model = buildPackageTable(parsed());
  const row = (key: string) => model.rows.find(r => r.key === key)!;
  const cell = (key: string, sku: string) => row(key).cells.find(c => c.sku === sku)!;

  it('has one column per package with price and included quantities', () => {
    expect(model.columns.map(c => c.name)).toEqual(['S', 'M', 'L', 'XL']);
    expect(model.columns[0].priceMonth).toBe('9.000');
    expect(includesLines(model.columns[0].includes)).toEqual(['1 vCPU', '2 GB RAM', '25 GB storage', '50 Mbps']);
    expect(includesLines(model.columns[3].includes)).toEqual(['8 vCPU', '16 GB RAM', '200 GB storage', '1000 Mbps']);
  });

  it('Included renders ✓ with no hint', () => {
    const c = cell('backup', 'plan.xl');
    expect(c.state).toBe('included');
    expect(c.label).toBe('✓');
    expect(c.hint).toBeNull();
    expect(c.addonSku).toBeNull();
  });

  it('Optional renders the add-on price beside the muted tag, with the "Included from XL" hint', () => {
    const c = cell('backup', 'plan.s');
    expect(c.state).toBe('optional');
    expect(c.label).toBe('+ 1.500 OMR');
    expect(PACKAGE_STRINGS.addonTag).toBe('add-on');
    expect(c.addonSku).toBe('addon.backup');
    expect(c.hint).toBe('Included from XL');
    expect(c.hint).toBe(PACKAGE_STRINGS.includedFrom('XL'));
  });

  it('an Optional cell with no included_from has no hint rather than an invented one', () => {
    const c = cell('dedicated-ip', 'plan.m');
    expect(c.state).toBe('optional');
    expect(c.label).toBe('+ 2.000 OMR');
    expect(c.hint).toBeNull();
  });

  it('Not offered renders —', () => {
    const c = cell('dedicated-ip', 'plan.s');
    expect(c.state).toBe('not_offered');
    expect(c.label).toBe('—');
    expect(c.hint).toBeNull();
  });

  it('a quantity feature that is included shows the quantity with its unit', () => {
    expect(cell('bandwidth', 'plan.s').label).toBe('50 Mbps');
    expect(cell('bandwidth', 'plan.xl').label).toBe('1000 Mbps');
    expect(row('bandwidth').kind).toBe('quantity');
  });

  it("a package missing from a feature's cells reads as not offered", () => {
    const p = parsed();
    delete p.features[0].cells['plan.l'];
    const m = buildPackageTable(p);
    expect(m.rows[0].cells.find(c => c.sku === 'plan.l')!.state).toBe('not_offered');
  });

  it('every row has exactly one cell per column, in column order', () => {
    for (const r of model.rows) {
      expect(r.cells.map(c => c.sku)).toEqual(model.columns.map(c => c.sku));
    }
  });
});

describe('the recommended package', () => {
  const p = parsed();

  it('is the middle one by default — M for S/M/L/XL', () => {
    expect(recommendedSku(p.packages, null)).toBe('plan.m');
    expect(buildPackageTable(p).recommendedSku).toBe('plan.m');
  });

  it('follows ?recommended=<sku> when it names a package', () => {
    expect(buildPackageTable(p, { recommended: 'plan.l' }).recommendedSku).toBe('plan.l');
    expect(buildPackageTable(p, { recommended: 'plan.xl' }).recommendedSku).toBe('plan.xl');
  });

  it('ignores a ?recommended= that names nothing in the document', () => {
    expect(buildPackageTable(p, { recommended: 'plan.xxl' }).recommendedSku).toBe('plan.m');
    expect(buildPackageTable(p, { recommended: '' }).recommendedSku).toBe('plan.m');
  });

  it('is the exact middle for an odd count', () => {
    expect(recommendedSku(p.packages.slice(0, 3), null)).toBe('plan.m');
    expect(recommendedSku(p.packages.slice(0, 1), null)).toBe('plan.s');
    expect(recommendedSku([], null)).toBeNull();
  });
});

// ---------------------------------------------------------------------------
// 2. The icon origin and the loader.
// ---------------------------------------------------------------------------

describe('the icon origin', () => {
  it('derives chargeback.<fqdn> from marketplace.<fqdn>, like the console host', () => {
    expect(composeChargebackURL('marketplace.t99.omani.works')).toBe('https://chargeback.t99.omani.works');
    expect(composeChargebackURL('MARKETPLACE.T99.OMANTEL.BIZ')).toBe('https://chargeback.t99.omantel.biz');
  });

  it('is null on a host without the marketplace. prefix (dev localhost)', () => {
    expect(composeChargebackURL('localhost')).toBeNull();
    expect(composeChargebackURL('')).toBeNull();
    expect(composeChargebackURL('marketplace.')).toBeNull();
  });

  it('config.ts holds no engine base address any more: no build-time or window override', () => {
    const config = readFileSync(join(ROOT, 'src', 'lib', 'config.ts'), 'utf8');
    const env = readFileSync(join(ROOT, 'src', 'env.d.ts'), 'utf8');
    expect(config).not.toMatch(/PUBLIC_CHARGEBACK/);
    expect(config).not.toMatch(/__ORG_CHARGEBACK/);
    expect(config).not.toMatch(/chargebackBaseURL|resolveChargebackURL/);
    expect(env).not.toMatch(/CHARGEBACK/);
  });
});

describe('the loader: ok, or unavailable (could not be read)', () => {
  beforeEach(() => resetPackagesLogOnce());

  it('reads the offer from the page\'s own origin, never from the engine host', () => {
    expect(OFFER_PATH).toBe('/api/billing/offer');
  });

  it('200 with packages: ok, the document parsed, nothing logged, a same-origin GET', async () => {
    const warn = vi.fn();
    const fetchImpl = vi.fn(async (_url: string, _init: RequestInit) => response(200, fixture())) as unknown as typeof fetch;
    const r = await loadPublicPackages({ fetchImpl, warn, iconBase: null });
    expect(r.state).toBe('ok');
    expect(documentOf(r)?.packages.map(p => p.sku)).toEqual(['plan.s', 'plan.m', 'plan.l', 'plan.xl']);
    expect(fetchImpl).toHaveBeenCalledTimes(1);
    const [url, init] = (fetchImpl as any).mock.calls[0];
    expect(url).toBe('/api/billing/offer');
    expect(init.method).toBe('GET');
    expect(init.credentials).toBe('same-origin');
    expect(init.mode).toBeUndefined();
    expect(warn).not.toHaveBeenCalled();
  });

  it('200 without packages: unavailable, logged once', async () => {
    const warn = vi.fn();
    const fetchImpl = vi.fn(async () => response(200, { currency: 'OMR', packages: [], features: [] })) as unknown as typeof fetch;
    expect(await loadPublicPackages({ fetchImpl, warn })).toEqual({ state: 'unavailable' });
    expect(warn).toHaveBeenCalledTimes(1);
    expect(warn.mock.calls[0][0]).toBe('[packages] Could not load packages — /api/billing/offer answered an offer with no valid package.');
  });

  it('404: unavailable, logged once', async () => {
    const warn = vi.fn();
    const fetchImpl = vi.fn(async () => response(404, { error: 'not found' })) as unknown as typeof fetch;
    expect(await loadPublicPackages({ fetchImpl, warn })).toEqual({ state: 'unavailable' });
    expect(warn).toHaveBeenCalledTimes(1);
    expect(warn.mock.calls[0][0]).toBe('[packages] Could not load packages — /api/billing/offer answered 404.');
  });

  it('500: unavailable, logged once', async () => {
    const warn = vi.fn();
    const fetchImpl = vi.fn(async () => response(500, { error: 'down' })) as unknown as typeof fetch;
    expect(await loadPublicPackages({ fetchImpl, warn })).toEqual({ state: 'unavailable' });
    expect(warn).toHaveBeenCalledTimes(1);
    expect(warn.mock.calls[0][0]).toBe('[packages] Could not load packages — /api/billing/offer answered 500.');
  });

  it('network error: unavailable, logged once per page, and asked again on the next call (nothing cached)', async () => {
    const warn = vi.fn();
    const fetchImpl = vi.fn(async () => { throw new TypeError('Failed to fetch'); }) as unknown as typeof fetch;
    expect(await loadPublicPackages({ fetchImpl, warn })).toEqual({ state: 'unavailable' });
    expect(warn).toHaveBeenCalledTimes(1);
    expect(warn.mock.calls[0][0]).toBe('[packages] Could not load packages — /api/billing/offer unreachable (Failed to fetch).');
    // A second failure on the same page fetches again and does not log again.
    expect(await loadPublicPackages({ fetchImpl, warn })).toEqual({ state: 'unavailable' });
    expect(fetchImpl).toHaveBeenCalledTimes(2);
    expect(warn).toHaveBeenCalledTimes(1);
  });

  it('a 200 body that is not the contract: unavailable', async () => {
    const warn = vi.fn();
    const fetchImpl = vi.fn(async () => response(200, { error: 'not a document' })) as unknown as typeof fetch;
    expect(await loadPublicPackages({ fetchImpl, warn })).toEqual({ state: 'unavailable' });
    expect(warn.mock.calls[0][0]).toBe('[packages] Could not load packages — /api/billing/offer answered a body that is not the offer.');
    resetPackagesLogOnce();
    const notJSON = vi.fn(async () => ({
      ok: true,
      status: 200,
      json: async () => { throw new SyntaxError('Unexpected token <'); },
    }) as unknown as Response) as unknown as typeof fetch;
    expect(await loadPublicPackages({ fetchImpl: notJSON, warn })).toEqual({ state: 'unavailable' });
  });

  it('a relative icon src resolves against chargeback.<fqdn> of the page; with no icon origin the icons are dropped', async () => {
    const raw = fixture() as any;
    raw.packages[0].icon = { src: '/api/v1/public/icons/abc123', alt: 'S' };
    const fetchImpl = vi.fn(async () => response(200, raw)) as unknown as typeof fetch;
    const on = documentOf(await loadPublicPackages({ fetchImpl, iconBase: composeChargebackURL('marketplace.t99.omani.works') }));
    expect(on?.packages[0].icon?.src).toBe('https://chargeback.t99.omani.works/api/v1/public/icons/abc123');
    const off = documentOf(await loadPublicPackages({ fetchImpl, iconBase: null }));
    expect(off?.packages.map(p => p.sku)).toEqual(['plan.s', 'plan.m', 'plan.l', 'plan.xl']);
    expect(off?.packages[0].icon ?? null).toBeNull();
  });

  it('documentOf: the document for ok, null for unavailable', () => {
    const doc = parsed();
    expect(documentOf({ state: 'ok', packages: doc })).toBe(doc);
    expect(documentOf({ state: 'unavailable' })).toBeNull();
  });

  it('the plan step text is the one the contract names', () => {
    expect(PACKAGE_STRINGS.pricesUnavailable).toBe('Prices are unavailable. Please try again shortly.');
  });
});

describe('hideOnError: a failed icon is hidden', () => {
  function tile(withText: boolean): { tileEl: HTMLElement; img: HTMLImageElement } {
    const tileEl = document.createElement('span');
    const img = document.createElement('img');
    tileEl.appendChild(img);
    if (withText) tileEl.appendChild(document.createTextNode('Backup'));
    document.body.appendChild(tileEl);
    return { tileEl, img };
  }

  it('an icon alone in its tile hides the tile with it', () => {
    const { tileEl, img } = tile(false);
    hideOnError(img);
    img.dispatchEvent(new Event('error'));
    expect(tileEl.style.display).toBe('none');
  });

  it('an icon beside text hides only the image', () => {
    const { tileEl, img } = tile(true);
    hideOnError(img);
    img.dispatchEvent(new Event('error'));
    expect(img.style.display).toBe('none');
    expect(tileEl.style.display).toBe('');
  });

  it('nothing is hidden before an error, nor after the action is destroyed', () => {
    const { tileEl, img } = tile(false);
    const action = hideOnError(img);
    expect(tileEl.style.display).toBe('');
    action.destroy();
    img.dispatchEvent(new Event('error'));
    expect(tileEl.style.display).toBe('');
    expect(img.style.display).toBe('');
  });

  /** An image the browser already finished: complete, no pixels, and a decode that settles as given. */
  function finished(img: HTMLImageElement, decodes: boolean): void {
    img.setAttribute('src', 'https://marketplace.example/icons/backup.svg');
    Object.defineProperty(img, 'complete', { value: true });
    Object.defineProperty(img, 'naturalWidth', { value: 0 });
    img.decode = () => (decodes ? Promise.resolve() : Promise.reject(new Error('EncodingError')));
  }

  it('an icon that failed before the action attached is hidden too', async () => {
    const { tileEl, img } = tile(false);
    finished(img, false);
    hideOnError(img);
    await Promise.resolve();
    await Promise.resolve();
    expect(tileEl.style.display).toBe('none');
  });

  it('an icon that decodes is kept', async () => {
    const { tileEl, img } = tile(false);
    finished(img, true);
    hideOnError(img);
    await Promise.resolve();
    await Promise.resolve();
    expect(tileEl.style.display).toBe('');
    expect(img.style.display).toBe('');
  });
});

// ---------------------------------------------------------------------------
// 3. Step 1 → cart: choosing a package writes the sku and its tail.
// ---------------------------------------------------------------------------

describe('choosing a package writes the package sku and its tail as the plan id', () => {
  const p = parsed();

  beforeEach(() => {
    localStorage.clear();
  });

  it('the plan id an order carries is the sku tail, lower-cased', () => {
    expect(planIdForPackage(p.packages[1])).toBe('m');
    expect(planIdForPackage({ sku: 'plan.XL' })).toBe('xl');
    expect(skuTail('addon.dedicated-ip')).toBe('dedicated-ip');
    expect(skuTail('plain')).toBe('plain');
  });

  it('setPackage writes plan id, name and plan.sku; add-ons are left alone unless given', () => {
    localStorage.setItem('org-cart', JSON.stringify({ plan: 'l', planName: 'L', apps: ['1'], addons: ['addon.backup'] }));
    const pkg = p.packages[0];
    const cart = setPackage({ planId: planIdForPackage(pkg), planName: pkg.name, packageSku: pkg.sku });
    expect(cart.plan).toBe('s');
    expect(cart.planName).toBe('S');
    expect(cart.packageSku).toBe('plan.s');
    expect(cart.addons).toEqual(['addon.backup']);
    // Persisted — the next step reads the same thing.
    expect(readCart().packageSku).toBe('plan.s');
  });

  it('an old cart without the package field reads with a safe default', () => {
    localStorage.setItem('org-cart', JSON.stringify({ plan: 'm', planName: 'M', apps: ['1'], addons: [] }));
    expect(readCart().packageSku).toBeNull();
  });

  it('packageForCart prefers the stamped sku, then billing\'s own plan.<plan id>, else nothing', () => {
    expect(packageForCart(p, { packageSku: 'plan.l', plan: 'm' })?.sku).toBe('plan.l');
    expect(packageForCart(p, { packageSku: 'plan.gone', plan: 'm' })?.sku).toBe('plan.m');
    expect(packageForCart(p, { packageSku: null, plan: ' M ' })?.sku).toBe('plan.m');
    // A catalog plan id from before the offer names no package.
    expect(packageForCart(p, { packageSku: null, plan: 'cat-uuid' })).toBeNull();
    expect(packageForCart(p, { packageSku: null, plan: null })).toBeNull();
    expect(packageForCart(p, { packageSku: 'plan.gone', plan: '' })).toBeNull();
  });

  it('minor units: "1.500" OMR is 1500 baisa, garbage is 0', () => {
    expect(minorUnits('1.500')).toBe(1500);
    expect(minorUnits('9')).toBe(9000);
    expect(minorUnits('abc')).toBe(0);
    expect(minorUnits(undefined)).toBe(0);
  });
});

// ---------------------------------------------------------------------------
// 4. Step 3 — the chosen package's features become the add-ons list.
// ---------------------------------------------------------------------------

describe('step 3: the add-ons list is the chosen package\'s optional features', () => {
  const p = parsed();

  it('for M: Backup is a priced add-on (1.500, BSS SKU, "Included from XL"), not-offered features are absent', () => {
    const { addons, included, packageName } = funnelAddonsFor(p, 'plan.m');
    expect(packageName).toBe('M');
    const backup = addons.find(a => a.id === 'addon.backup')!;
    expect(backup).toMatchObject({ id: 'addon.backup', slug: 'backup', name: 'Backup', monthly_price: 1500, included: false, hint: 'Included from XL' });
    expect(backup.tagline).toBe('Daily snapshots with 30-day retention.');
    // Dedicated IP is optional on M (no included_from → no hint).
    const ip = addons.find(a => a.id === 'addon.dedicated-ip')!;
    expect(ip.monthly_price).toBe(2000);
    expect(ip.hint).toBeUndefined();
    // The BSS optional set for M, in document order.
    expect(addons.filter(a => a.id.startsWith('addon.')).map(a => a.id))
      .toEqual(['addon.backup', 'addon.dedicated-ip', 'addon.ai-seo', 'addon.ai-website-builder', 'addon.domain']);
    // Included boolean features; the quantity (bandwidth) stays on the table.
    expect(included.map(f => f.key)).toEqual(['applications', 'databases', 'mail', 'ssl', 'sso', 'ddos', 'malware-scanner', 'waf', 'support']);
    expect(included.find(f => f.key === 'ssl')!.blurb).toBe('Automatic TLS certificates for every host.');
  });

  it('for XL: Backup moves to the included group and is not an add-on', () => {
    const { addons, included } = funnelAddonsFor(p, 'plan.xl');
    expect(addons.find(a => a.id === 'addon.backup')).toBeUndefined();
    expect(included.map(f => f.key)).toContain('backup');
    expect(addons.filter(a => a.id.startsWith('addon.')).map(a => a.id)).toEqual(['addon.dedicated-ip']);
  });

  it('for S: Dedicated IP is not offered, so it is neither an add-on nor included', () => {
    const { addons, included } = funnelAddonsFor(p, 'plan.s');
    expect(addons.find(a => a.id === 'addon.dedicated-ip')).toBeUndefined();
    expect(included.find(f => f.key === 'dedicated-ip')).toBeUndefined();
  });

  it('every add-on id is a sku of the offer — nothing else carries a price', () => {
    const { addons } = funnelAddonsFor(p, 'plan.m');
    const ids = addons.map(a => a.id);
    expect(ids.length).toBe(5);
    expect(ids.every(id => id.startsWith('addon.'))).toBe(true);
  });

  it('a package change keeps only the offer add-ons the new package still offers; any other id is dropped', () => {
    const picked = ['a-ips', 'addon.backup', 'addon.dedicated-ip'];
    // M → XL: Backup is included on XL (dropped), Dedicated IP still optional (kept).
    expect(pruneAddonsForPackage(p, 'plan.xl', picked)).toEqual(['addon.dedicated-ip']);
    // M → S: Dedicated IP is not offered on S (dropped), Backup still optional (kept).
    expect(pruneAddonsForPackage(p, 'plan.s', picked)).toEqual(['addon.backup']);
    // M → M: the offer add-ons stay as they were; a duplicate is kept once.
    expect(pruneAddonsForPackage(p, 'plan.m', [...picked, 'addon.backup'])).toEqual(['addon.backup', 'addon.dedicated-ip']);
  });

  it('setPackage with addons replaces the list in the same write', () => {
    localStorage.clear();
    localStorage.setItem('org-cart', JSON.stringify({ plan: 'm', planName: 'M', apps: ['1'], addons: ['a-ips', 'addon.backup'], packageSku: 'plan.m' }));
    const cart = setPackage({ planId: 'xl', planName: 'XL', packageSku: 'plan.xl', addons: pruneAddonsForPackage(p, 'plan.xl', ['a-ips', 'addon.backup']) });
    expect(cart.addons).toEqual([]);
    expect(cart.packageSku).toBe('plan.xl');
    expect(readCart().addons).toEqual([]);
  });
});

// ---------------------------------------------------------------------------
// Markup contract — the wiring on disk, not a reconstruction of it.
// ---------------------------------------------------------------------------

describe('wizard markup contract', () => {
  const page = readFileSync(join(ROOT, 'src', 'pages', 'plans.astro'), 'utf8');
  const table = readFileSync(join(ROOT, 'src', 'components', 'PackageTable.svelte'), 'utf8');
  const addonsStep = readFileSync(join(ROOT, 'src', 'components', 'AddonsStep.svelte'), 'utf8');
  const review = readFileSync(join(ROOT, 'src', 'components', 'ReviewStep.svelte'), 'utf8');
  const checkout = readFileSync(join(ROOT, 'src', 'components', 'CheckoutStep.svelte'), 'utf8');

  it('/plans mounts PackageTable', () => {
    expect(page).toMatch(/import PackageTable from ['"]\.\.\/components\/PackageTable\.svelte['"]/);
    expect(page).toMatch(/<PackageTable\s+client:load/);
  });

  it('PackageTable has no built-in deck, reads the offer through the one loader, and picks nothing but the package', () => {
    // No second offer: the step shows what the offer publishes, or says the
    // prices cannot be read.
    expect(table).not.toMatch(/PlanStep/);
    expect(table).not.toMatch(/catalog\/(?:plans|addons)|getPlans|getAddons/);
    expect(table.match(/loadPublicPackages\(/g)).toHaveLength(1);
    expect(table).toMatch(/await loadPublicPackages\(\);/);
    // No add-on selection on step 1: no checkbox, no toggle.
    expect(table).not.toMatch(/type="checkbox"/);
    expect(table).not.toMatch(/toggleAddon|addonPicksFor|packageAddons/);
  });

  it('PackageTable: anything but an offer is the unavailable sentence, no plan and a disabled continue', () => {
    expect(table).toMatch(/if \(result\.state !== 'ok'\) \{\s*unavailable = true;\s*return;/);
    // The unavailable branch comes first and holds the text and a disabled
    // control, and no table or ladder.
    const branch = table.match(/\{#if unavailable\}([\s\S]*?)\{:else if/);
    expect(branch).not.toBeNull();
    expect(branch![1]).toMatch(/\{S\.pricesUnavailable\}/);
    expect(branch![1]).toMatch(/<button[^>]*data-testid="packages-unavailable-continue"[^>]*\sdisabled[\s>]/);
    expect(branch![1]).not.toMatch(/PlanStep|PackageLadder|package-table|<a /);
    // There is no third result: no 'none' branch and no sentence for it.
    expect(table).not.toMatch(/'none'|noPackages|packages-none/);
    expect(Object.keys(PACKAGE_STRINGS)).not.toContain('noPackages');
    // The server render is the loading notice: the initial state reaches no
    // plan of any list.
    expect(table).toMatch(/\$state<'loading' \| 'table' \| 'ladder'>\('loading'\)/);
  });

  it('the other steps read the result through documentOf: unavailable is "no document"', () => {
    const bcp = readFileSync(join(ROOT, 'src', 'components', 'BCPStep.svelte'), 'utf8');
    for (const [name, src] of [['AddonsStep', addonsStep], ['BCPStep', bcp], ['ReviewStep', review], ['CheckoutStep', checkout]] as const) {
      expect(src, name).toMatch(/loadPublicPackages\(\)\.then\(documentOf\)/);
      expect(src.match(/loadPublicPackages\(/g), name).toHaveLength(1);
      expect(src, name).not.toMatch(/catalog\/(?:plans|addons)|getPlans|getAddons|chargebackBaseURL/);
    }
  });

  it('Checkout reads the cart again at the order and sends the package sku and its tail, or nothing', () => {
    expect(checkout).toMatch(/const order = cartForOrder\(doc\);\s*cart = order\.cart;\s*if \(!order\.ok\) \{\s*provisionError = order\.message;/);
    // Every order body carries the sku and the plan id from the same order.
    expect(checkout.match(/package_sku: order\.packageSku/g)).toHaveLength(2);
    // The start of the Organization takes the plan from the order as it was sent.
    expect(checkout.match(/plan_id: order\.planId/g)).toHaveLength(2);
    expect(checkout.match(/plan_id: attempt\.purchase\.plan_id/g)).toHaveLength(1);
    expect(checkout).not.toMatch(/plan_id: cart\.plan\b|package_sku: cart\.packageSku/);
    // The button cannot be pressed without a package.
    expect(checkout).toMatch(/disabled=\{checkoutLoading \|\| !cart\.packageSku \|\|/);
  });

  it('the Add-ons step consumes the document; Review resolves ids through the same list; Checkout and both totals take the server quote', () => {
    expect(addonsStep).toMatch(/funnelAddonsFor\(/);
    expect(addonsStep).toMatch(/data-testid="addons-included"/);
    // Review still offers the package's optional features as tiles, so it
    // resolves the cart's ids through the document like the Add-ons step.
    expect(review).toMatch(/funnelAddonsFor\(/);
    // Checkout picks nothing: every line's name and amount, and both pages'
    // totals, come from POST /billing/quote — the pricing seam the checkout
    // POST bills through (quote.test.ts pins the full contract).
    expect(checkout).toMatch(/\bgetQuote\b/);
    expect(review).toMatch(/\bgetQuote\b/);
    expect(checkout).not.toMatch(/funnelAddonsFor\(/);
    // The cart's one list is what both POSTs send.
    expect(checkout).toMatch(/addons: cart\.addons/);
    expect(checkout).not.toMatch(/orderAddonIds|packageAddons/);
  });

  it('carries no feature list of its own — every row comes from the document', () => {
    // The legacy deck's hardcoded capability table must not have migrated here.
    expect(table).not.toMatch(/capsByName|capRows|backupRetention|responseSla/);
  });
});
