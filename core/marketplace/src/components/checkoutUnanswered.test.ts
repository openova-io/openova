// An order whose answer was lost: the real CheckoutStep against a stand-in that
// REMEMBERS (Organizations, orders by key, balance, vouchers), as the services
// do, so that a second Organization or a second debit shows.
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { logout } from '../lib/api';
import { ATTEMPT_STRINGS, keepCheckoutAttempt, unansweredCheckout } from '../lib/checkoutAttempt';
import CheckoutStep from './CheckoutStep.svelte';

const OFFER = JSON.parse(readFileSync(join(__dirname, '..', '..', 'fixtures', 'public-packages.json'), 'utf8'));
const TOTAL = 4_490;
const CART = {
  plan: 'm', planName: 'M', packageSku: 'plan.m', apps: ['1'], addons: [], orgName: 'Demo Co',
  subdomain: 'demo-co', email: 'demo@example.com', tld: 'example.com',
};

let orgs: { id: string; slug: string; status: string }[];
let orders: { id: string; key: string | null; tenant: string; promo?: string }[];
let balance: number;
let vouchers: Record<string, { omr: number; left: number }>;
let redeemed: Set<string>;
let loseCheckoutAnswer: boolean;
let networkDown: boolean;
let orgsFailOnce = false;
let refuseNext: number | null = null;
let sent: { key: string | null; body: any }[] = [];

function server(path: string, method: string, body: any, key: string | null): { status: number; body: unknown } {
  const ok = (b: unknown) => ({ status: 200, body: b });
  if (path === '/api/auth/me') return ok({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo' } });
  if (path === '/api/billing/offer') return ok(OFFER);
  if (path === '/api/billing/quote') {
    return ok({ currency: 'OMR', price_source: 'offer', plan_id: body.plan_id, package_sku: body.package_sku,
      plan_amount_baisa: TOTAL, topology: 'single-region', topology_amount_baisa: 0, lines: [],
      amount_baisa: TOTAL, amount_omr: TOTAL / 1000 });
  }
  if (path === '/api/billing/balance') return ok({ credit_baisa: balance, entries: [] });
  if (path === '/api/billing/vouchers/redeem-preview') {
    const v = vouchers[body.code];
    if (!v) return { status: 404, body: { error: 'voucher not valid' } };
    const b = { code: body.code, credit_omr: v.omr, description: '', active: true, accepting_redemptions: v.left > 0 };
    return v.left > 0 ? ok(b) : { status: 410, body: b };
  }
  if (path.startsWith('/api/tenant/check-slug/')) return ok({ available: !orgs.some((o) => path.endsWith('/' + o.slug)) });
  if (path === '/api/tenant/orgs' && method === 'POST') {
    if (orgs.some((o) => o.slug === body.slug)) return { status: 409, body: { error: 'slug is already taken' } };
    const o = { id: `tenant-${orgs.length + 1}`, slug: body.slug, status: 'pending_payment' };
    orgs.push(o);
    return { status: 201, body: o };
  }
  if (path === '/api/tenant/orgs' && orgsFailOnce) { orgsFailOnce = false; return { status: 503, body: { error: 'x' } }; }
  if (path === '/api/tenant/orgs') return ok(orgs);
  if (path === '/api/billing/checkout') {
    sent.push({ key, body });
    if (refuseNext) { const status = refuseNext; refuseNext = null; return { status, body: { error: 'x' } }; }
    const known = orders.find((o) => o.key === key && o.tenant === body.tenant_id);
    if (known) return ok({ paid_by_credit: true, order_id: known.id });
    let b = balance;
    if (body.promo_code) {
      if (redeemed.has(body.promo_code)) return { status: 400, body: { error: 'invalid promo code: promo code already redeemed by this customer' } };
      b += vouchers[body.promo_code].omr * 1000;
    }
    if (b < TOTAL) return { status: 402, body: { error: 'insufficient-credit', missing_micro: (TOTAL - b) * 1000 } };
    if (body.promo_code) { redeemed.add(body.promo_code); vouchers[body.promo_code].left -= 1; }
    balance = b - TOTAL;
    orders.push({ id: `order-${orders.length + 1}`, key, tenant: body.tenant_id, promo: body.promo_code });
    return ok({ paid_by_credit: true, order_id: orders[orders.length - 1].id });
  }
  if (path === '/api/provisioning/start') return ok({ id: 'prov-1' });
  return { status: 404, body: { error: 'not found' } };
}

async function settle() {
  for (let r = 0; r < 6; r++) {
    for (let i = 0; i < 40; i++) await Promise.resolve();
    flushSync();
  }
}
const button = () => Array.from(document.querySelectorAll('button')).find((b) =>
  /Purchase ·|Launch my Organization|Ask for my order/.test(b.textContent ?? '')) as HTMLButtonElement | undefined;
const field = () => document.querySelector('input[placeholder="e.g. OPENOVA-DEV-2026"]') as HTMLInputElement;
async function type(code: string) {
  field().value = code;
  field().dispatchEvent(new Event('input', { bubbles: true }));
  await settle();
  vi.advanceTimersByTime(500);
  await settle();
}
const panel = () => document.querySelector('[data-testid="checkout-unanswered"]');
const error = () => document.querySelector('[data-testid="checkout-error"]')?.textContent?.trim() ?? '';
let component: ReturnType<typeof mount> | null = null;
async function load() {
  if (component) unmount(component);
  document.body.innerHTML = '';
  component = mount(CheckoutStep, { target: document.body });
  await settle();
}
async function press() {
  expect(button()?.disabled).toBe(false);
  button()!.click();
  await settle();
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  orgs = []; orders = []; balance = 0; vouchers = {}; redeemed = new Set();
  loseCheckoutAnswer = false; networkDown = false; orgsFailOnce = false; refuseNext = null; sent = [];
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    if (networkDown) throw new TypeError('Failed to fetch');
    const path = new URL(input, 'https://x').pathname;
    const a = server(path, (init?.method ?? 'GET').toUpperCase(), init?.body ? JSON.parse(String(init.body)) : null,
      new Headers(init?.headers).get('Idempotency-Key'));
    if (path === '/api/billing/checkout' && loseCheckoutAnswer) throw new TypeError('Failed to fetch');
    return new Response(JSON.stringify(a.body), { status: a.status, headers: { 'Content-Type': 'application/json' } });
  });
  localStorage.setItem('org-token', 'tok-1');
  localStorage.setItem('org-refresh-token', 'ref-1');
  localStorage.setItem('org-cart', JSON.stringify(CART));
});
afterEach(() => {
  if (component) unmount(component);
  component = null;
  vi.unstubAllGlobals();
  vi.useRealTimers();
  localStorage.clear();
  document.body.innerHTML = '';
});

describe('checkout — an order whose answer was lost is paid once', () => {
  it('answer lost, page reloaded, pressed again: one order', async () => {
    balance = 20_000;
    loseCheckoutAnswer = true;
    await load();
    await press();
    expect(orders).toHaveLength(1);
    loseCheckoutAnswer = false;
    await load();
    await press();
    expect(orders).toHaveLength(1);
  });

  it('the network stays away for one more press, then returns: one order', async () => {
    balance = 20_000;
    loseCheckoutAnswer = true;
    await load();
    await press();
    expect(orders).toHaveLength(1);
    loseCheckoutAnswer = false;
    networkDown = true;
    await press();
    networkDown = false;
    await load(); // the button is held without a quote: the customer reloads
    await press();
    expect(orders).toHaveLength(1);
  });

  it('the list of Organizations answers 503 once on the repeat: one order', async () => {
    balance = 20_000;
    loseCheckoutAnswer = true;
    await load();
    await press();
    expect(orders).toHaveLength(1);
    loseCheckoutAnswer = false;
    orgsFailOnce = true;
    await press();
    expect(orders).toHaveLength(1);
  });

  it('a typed voucher, answer lost, page reloaded, pressed again: one order', async () => {
    vouchers.GIFT = { omr: 20, left: 5 };
    loseCheckoutAnswer = true;
    await load();
    await type('GIFT');
    await press();
    expect(orders).toHaveLength(1);
    loseCheckoutAnswer = false;
    await load();
    await press();
    expect(orders).toHaveLength(1);
  });

  it('a single-use voucher from the redeem page, reloaded, the field cleared as the page says: one order', async () => {
    vouchers.ONCE = { omr: 20, left: 1 };
    localStorage.setItem('org-pending-voucher', 'ONCE');
    loseCheckoutAnswer = true;
    await load();
    await press();
    expect(orders).toHaveLength(1);
    loseCheckoutAnswer = false;
    await load();
    if (field()) await type(''); // what the page used to ask for
    await press();
    expect(orders).toHaveLength(1);
  });

  it('the repeat is exactly what was sent, whatever the cart says by then', async () => {
    balance = 20_000;
    loseCheckoutAnswer = true;
    await load();
    await press();
    loseCheckoutAnswer = false;
    localStorage.setItem('org-cart', JSON.stringify({ ...CART, orgName: 'Other Co', subdomain: 'other-co', apps: ['1', '2'] }));
    await load();
    expect(panel()?.textContent).toContain('demo-co');
    await press();
    expect(sent).toHaveLength(2);
    expect(sent[1]).toEqual(sent[0]);
    expect(orgs).toHaveLength(1);
    expect(unansweredCheckout('user-1')).toBeNull();
  });

  it('signed out and in again: still one order', async () => {
    balance = 20_000;
    loseCheckoutAnswer = true;
    await load();
    await press();
    loseCheckoutAnswer = false;
    await logout();
    localStorage.setItem('org-token', 'tok-1');
    localStorage.setItem('org-cart', JSON.stringify(CART));
    await load();
    await press();
    expect(orders).toHaveLength(1);
  });

  it.each([401, 403, 429, 500, 503])('a repeat answered %i does not say the first was unpaid: the order stays kept', async (status) => {
    balance = 20_000;
    loseCheckoutAnswer = true;
    await load();
    await press();
    loseCheckoutAnswer = false;
    refuseNext = status;
    await press();
    expect(panel()).not.toBeNull();
    expect(error()).not.toBe('');
    // A 401 also ends the session in this browser: sign in again.
    localStorage.setItem('org-token', 'tok-1');
    await load();
    await press();
    expect(orders).toHaveLength(1);
  });

  it('a first order that was refused is not kept: the customer changes it and orders', async () => {
    balance = 20_000;
    refuseNext = 422;
    await load();
    await press();
    expect(panel()).toBeNull();
    await press();
    expect(orders).toHaveLength(1);
    expect(sent[1].key).not.toBe(sent[0].key);
  });

  it('a repeat that billing refuses was never paid: the page says so and takes a new order', async () => {
    balance = 20_000;
    refuseNext = 500;
    await load();
    await press();
    expect(panel()).not.toBeNull();
    balance = 0;
    await press();
    expect(panel()).toBeNull();
    expect(error()).toBe(ATTEMPT_STRINGS.neverPlaced);
    expect(orders).toHaveLength(0);
  });

  it('a list of Organizations that cannot be read before a new order: nothing is created or sent', async () => {
    balance = 20_000;
    refuseNext = 422;
    await load();
    await press();
    orgsFailOnce = true;
    await press();
    expect(error()).toBe(ATTEMPT_STRINGS.orgsUnread);
    expect(orgs).toHaveLength(1);
    expect(sent).toHaveLength(1);
    await press();
    expect(orgs).toHaveLength(1);
    expect(orders).toHaveLength(1);
  });

  it('another tab has an order without an answer: this one sends nothing new', async () => {
    balance = 20_000;
    await load();
    server('/api/tenant/orgs', 'POST', { slug: 'demo-co' }, null);
    const kept = keepCheckoutAttempt('user-1', { plan_id: 'm', apps: ['1'], addons: [], package_sku: 'plan.m', tenant_id: 'tenant-1' },
      { id: 'tenant-1', slug: 'demo-co' });
    server('/api/billing/checkout', 'POST', kept.purchase, kept.key);
    await press();
    expect(panel()).not.toBeNull();
    expect(sent).toHaveLength(1);
    await press();
    expect(orders).toHaveLength(1);
  });

  it('an order of another customer of this browser is not offered', async () => {
    keepCheckoutAttempt('user-2', { plan_id: 'm', apps: ['1'], addons: [], package_sku: 'plan.m', tenant_id: 'tenant-9' },
      { id: 'tenant-9', slug: 'their-co' });
    await load();
    expect(panel()).toBeNull();
    expect(unansweredCheckout('user-2')).not.toBeNull();
  });

  describe('older than billing remembers a key: nothing is sent again, the Organization tells', () => {
    async function aged() {
      balance = 20_000;
      loseCheckoutAnswer = true;
      await load();
      await press();
      loseCheckoutAnswer = false;
      const entry = 'org-checkout-attempt:user-1';
      const kept = JSON.parse(localStorage.getItem(entry)!);
      localStorage.setItem(entry, JSON.stringify({ ...kept, sentAt: kept.sentAt - 24 * 3600 * 1000 }));
      await load();
    }

    it('paid: its console opens', async () => {
      await aged();
      orgs[0].status = 'active';
      await press();
      expect(sent).toHaveLength(1);
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      expect(unansweredCheckout('user-1')).toBeNull();
    });

    it('waiting for its payment: the order is free to be placed', async () => {
      await aged();
      await press();
      expect(sent).toHaveLength(1);
      expect(panel()).toBeNull();
      expect(error()).toBe(ATTEMPT_STRINGS.neverPlaced);
    });

    it('the list cannot be read: kept, try again', async () => {
      await aged();
      orgsFailOnce = true;
      await press();
      expect(sent).toHaveLength(1);
      expect(error()).toBe(ATTEMPT_STRINGS.orgsUnread);
      expect(panel()).not.toBeNull();
    });
  });
});
