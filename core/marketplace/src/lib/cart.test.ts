// cart.test.ts — no order leaves the storefront without an offer package.
//
// Billing refuses an order whose plan is not a package of the offer. The
// storefront therefore settles every stored cart against the offer before a
// step prices it (settleCart), reads it again at the moment of ordering
// (cartForOrder), and the three order calls in api.ts refuse a body without
// `package_sku` before any request is made. Each layer is driven here through
// its real export with the contract fixture as the offer.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { createCheckout, createTenant, getQuote, NO_PACKAGE_MESSAGE } from './api';
import { CART_STRINGS, cartForOrder, keepOfferedApps, leftOutSentence, readCart, settleCart, tenantCacheKey, toggleApp } from './cart';
import { PACKAGE_STRINGS, parsePublicPackages, type PublicPackages } from './packages';

const FIXTURE = join(__dirname, '..', '..', 'fixtures', 'public-packages.json');

function offer(): PublicPackages {
  const p = parsePublicPackages(JSON.parse(readFileSync(FIXTURE, 'utf8')));
  if (!p) throw new Error('fixture does not parse — the test fixture is broken');
  return p;
}

function store(cart: Record<string, unknown>): void {
  localStorage.setItem('org-cart', JSON.stringify(cart));
}

beforeEach(() => {
  localStorage.clear();
});

afterEach(() => {
  vi.unstubAllGlobals();
});

const offered = (...ids: string[]) => ids.map((id) => ({ id, name: `App ${id}` }));

describe('keepOfferedApps: a stored cart names applications of the catalog', () => {
  it('drops what the catalog does not offer, and nothing when the catalog is empty', () => {
    store({ apps: ['gone', 'a', 'b'], addons: ['addon.backup'] });
    expect(keepOfferedApps([]).apps).toEqual(['gone', 'a', 'b']);
    expect(keepOfferedApps(offered('b', 'a', 'c')).apps).toEqual(['a', 'b']);
    expect(readCart().apps).toEqual(['a', 'b']);
    expect(readCart().addons).toEqual(['addon.backup']);
  });

  it('names what it dropped, on every later read, until it is chosen again', () => {
    store({ apps: ['a'] });
    toggleApp('b', 'App b');
    keepOfferedApps(offered('a', 'b', 'c'));
    expect(leftOutSentence(readCart())).toBe('');
    keepOfferedApps(offered('a', 'c'));
    expect(leftOutSentence(readCart())).toBe('App b is no longer offered and was taken out of your order.');
    keepOfferedApps(offered('c'));
    keepOfferedApps(offered('c'));
    expect(leftOutSentence(readCart())).toBe('App b and App a are no longer offered and were taken out of your order. No application is left in it: please choose one before you order.');
    toggleApp('b', 'App b');
    toggleApp('a', 'App a');
    expect(leftOutSentence(readCart())).toBe('');
  });

  it('says so too for a cart stored before the names were', () => {
    store({ apps: ['gone', 'a'] });
    keepOfferedApps(offered('a'));
    expect(leftOutSentence(readCart())).toBe('An application you chose earlier is no longer offered and was taken out of your order.');
  });
});

describe('settleCart: a stored cart names a package of the offer, or is emptied', () => {
  it('a cart stored before the upgrade (plan id, no sku) is re-priced to the package its plan names', () => {
    store({ plan: 'm', planName: 'M', apps: ['1'], addons: ['a-ips', 'addon.backup'] });
    const r = settleCart(offer());
    expect(r.reset).toBe(false);
    expect(r.cart.packageSku).toBe('plan.m');
    expect(r.cart.plan).toBe('m');
    expect(r.cart.planName).toBe('M');
    // Only the add-ons the package offers survive; the apps are kept.
    expect(r.cart.addons).toEqual(['addon.backup']);
    expect(r.cart.apps).toEqual(['1']);
    expect(readCart().packageSku).toBe('plan.m');
  });

  it('a stamp the offer no longer sells falls back to the plan the cart names', () => {
    store({ plan: 'l', planName: 'L', apps: [], addons: [], packageSku: 'plan.gone' });
    const r = settleCart(offer());
    expect(r.reset).toBe(false);
    expect(r.cart.packageSku).toBe('plan.l');
  });

  it('a cart that names a package with an old plan id is corrected to the sku tail', () => {
    store({ plan: 'cat-uuid', planName: 'XL', apps: [], addons: [], packageSku: 'plan.xl' });
    expect(settleCart(offer()).cart.plan).toBe('xl');
    expect(readCart().plan).toBe('xl');
  });

  it('a cart no package matches is emptied, with the plain sentence', () => {
    store({ plan: 'cat-uuid', planName: 'Business', apps: ['1'], addons: ['a-ips'], subdomain: 'acme' });
    const r = settleCart(offer());
    expect(r.reset).toBe(true);
    if (!r.reset) return;
    expect(r.message).toBe('Your earlier selection is no longer offered. Please choose a package again.');
    expect(r.message).toBe(CART_STRINGS.reset);
    expect(r.cart.plan).toBeNull();
    expect(r.cart.packageSku).toBeNull();
    expect(r.cart.apps).toEqual([]);
    expect(localStorage.getItem('org-cart')).toBeNull();
  });

  it('a cart that names its package but holds add-on ids the package does not offer drops them', () => {
    // An add-on id stored from the old catalog ('daily-backup') is not a sku of
    // the offer; billing would refuse the order, so the cart is pruned.
    store({ plan: 'l', planName: 'L', apps: ['1'], addons: ['daily-backup', 'addon.backup'], packageSku: 'plan.l' });
    const r = settleCart(offer());
    expect(r.reset).toBe(false);
    expect(r.cart.packageSku).toBe('plan.l');
    expect(r.cart.addons).toEqual(['addon.backup']);
    expect(readCart().addons).toEqual(['addon.backup']);
    expect(readCart().apps).toEqual(['1']);
  });

  it('a cart already right is left as it is, and so is an empty cart', () => {
    store({ plan: 's', planName: 'S', apps: ['2'], addons: ['addon.backup'], packageSku: 'plan.s' });
    const before = localStorage.getItem('org-cart');
    expect(settleCart(offer())).toMatchObject({ reset: false, cart: { packageSku: 'plan.s', addons: ['addon.backup'] } });
    expect(localStorage.getItem('org-cart')).toBe(before);
    localStorage.clear();
    expect(settleCart(offer())).toMatchObject({ reset: false, cart: { plan: null, packageSku: null } });
    expect(localStorage.getItem('org-cart')).toBeNull();
  });

  it('without the offer the cart is left unchanged', () => {
    store({ plan: 'cat-uuid', planName: 'Business', apps: ['1'], addons: [] });
    const r = settleCart(null);
    expect(r.reset).toBe(false);
    expect(r.cart.plan).toBe('cat-uuid');
    expect(readCart().plan).toBe('cat-uuid');
  });
});

describe('cartForOrder: the sku and its tail, or the sentence', () => {
  it('a cart with a package hands back the sku and the plan id billing requires', () => {
    store({ plan: 'm', planName: 'M', apps: ['1'], addons: [], packageSku: 'plan.m' });
    expect(cartForOrder(offer())).toMatchObject({ ok: true, packageSku: 'plan.m', planId: 'm' });
  });

  it('a pre-upgrade cart is re-priced and then ordered with its package', () => {
    store({ plan: 'XL', planName: 'XL', apps: ['1'], addons: [] });
    expect(cartForOrder(offer())).toMatchObject({ ok: true, packageSku: 'plan.xl', planId: 'xl' });
  });

  it('a cart no package matches is not ordered: the reset sentence', () => {
    store({ plan: 'cat-uuid', planName: 'Business', apps: ['1'], addons: [] });
    expect(cartForOrder(offer())).toMatchObject({ ok: false, message: CART_STRINGS.reset });
  });

  it('an empty cart is not ordered: the no-package sentence', () => {
    expect(cartForOrder(offer())).toMatchObject({ ok: false, message: 'No package is chosen. Please choose a package before you order.' });
    expect(NO_PACKAGE_MESSAGE).toBe('No package is chosen. Please choose a package before you order.');
  });

  it('without the offer nothing is ordered, not even a stamped cart: the prices-unavailable sentence', () => {
    for (const cart of [{ plan: 'm', planName: 'M', apps: ['1'], addons: [] }, { plan: 'm', planName: 'M', apps: ['1'], addons: [], packageSku: 'plan.m' }]) {
      store(cart);
      expect(cartForOrder(null)).toMatchObject({ ok: false, message: PACKAGE_STRINGS.pricesUnavailable });
    }
  });
});

describe('tenantCacheKey: a tenant made for one package is never reused for another', () => {
  it('a stored old-form key (the catalog plan id of another package) and a key of another package are not found; the order\'s own key is', () => {
    store({ plan: 'm', planName: 'M', apps: ['1'], addons: [], packageSku: 'plan.m' });
    const order = cartForOrder(offer());
    if (!order.ok) throw new Error('the M cart must be orderable');
    // Stored before the storefront read the offer, for package L: the key
    // holds the catalog plan id the cart had then, which no package carries.
    localStorage.setItem('org-tenant:u1:cat-uuid-l:acme', 'tenant-made-for-l');
    localStorage.setItem('org-tenant:u1:l:acme', 'tenant-of-l');
    const key = tenantCacheKey('u1', order.planId, 'acme', 'one.example');
    expect(key).toBe('org-tenant:u1:m:acme.one.example');
    expect(localStorage.getItem(key)).toBeNull();
    expect(localStorage.getItem('org-tenant:u1:cat-uuid-l:acme')).toBe('tenant-made-for-l');
    expect(localStorage.getItem('org-tenant:u1:l:acme')).toBe('tenant-of-l');
    localStorage.setItem(key, 'tenant-of-m');
    expect(localStorage.getItem(tenantCacheKey('u1', order.planId, 'acme', 'one.example'))).toBe('tenant-of-m');
  });
});

describe('the order calls refuse a body without package_sku before any request', () => {
  const calls = [
    ['createTenant', (b: any) => createTenant(b)],
    ['createCheckout', (b: any) => createCheckout(b)],
    ['getQuote', (b: any) => getQuote(b)],
  ] as const;

  for (const [name, call] of calls) {
    it(`${name}: no sku, an empty sku or a blank sku is refused with the sentence and nothing is fetched`, async () => {
      const fetchFn = vi.fn();
      vi.stubGlobal('fetch', fetchFn);
      await expect(call({ plan_id: 'm', addons: [] })).rejects.toThrow(NO_PACKAGE_MESSAGE);
      await expect(call({ plan_id: 'm', addons: [], package_sku: '' })).rejects.toThrow(NO_PACKAGE_MESSAGE);
      await expect(call({ plan_id: 'm', addons: [], package_sku: '  ' })).rejects.toThrow(NO_PACKAGE_MESSAGE);
      expect(fetchFn).not.toHaveBeenCalled();
    });

    it(`${name}: with a sku the body is sent as given`, async () => {
      const fetchFn = vi.fn().mockResolvedValue(new Response('{}', { status: 200, headers: { 'Content-Type': 'application/json' } }));
      vi.stubGlobal('fetch', fetchFn);
      await call({ plan_id: 'm', addons: [], package_sku: 'plan.m' });
      expect(fetchFn).toHaveBeenCalledTimes(1);
      const body = JSON.parse(String(fetchFn.mock.calls[0][1].body));
      expect(body.package_sku).toBe('plan.m');
      expect(body.plan_id).toBe('m');
    });
  }
});
