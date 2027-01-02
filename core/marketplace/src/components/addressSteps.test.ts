// addressSteps.test.ts — the address a customer is sold is the address he gets.
//
// The add-ons step used to offer a list of four domains written into the page.
// On an installation that serves another one, the order was taken and paid and
// the address made under the installation's own domain. Here the steps are
// mounted in jsdom against a stand-in installation whose domains are none of
// those four.

import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import AddonsStep from './AddonsStep.svelte';
import CheckoutStep from './CheckoutStep.svelte';
import ReviewStep from './ReviewStep.svelte';

const OFFER = JSON.parse(readFileSync(join(__dirname, '..', '..', 'fixtures', 'public-packages.json'), 'utf8'));
const TOTAL = 4_490;
const POOL = '/order-domains.json';
const ORGS = '/api/tenant/orgs';
const PAY = '/api/billing/checkout';

type Answer = { status: number; body: unknown };
const ok = (body: unknown): Answer => ({ status: 200, body });

let pool: Answer;
let slug: Answer;
let mine: Answer;
let made: Answer;
let paid: Answer;
let calls: string[]; // "<METHOD> <path>"
let sent: Record<string, any>;
let lookups: number; // questions whether the purchase was ordered before

function answerFor(method: string, path: string, body: any): Answer {
  if (path === POOL) return pool;
  if (path.startsWith('/api/tenant/check-slug/')) return slug;
  if (path === ORGS) return method === 'POST' ? made : mine;
  if (path === PAY) return paid;
  if (path === '/api/auth/me') return ok({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo User' } });
  if (path === '/api/billing/offer') return ok(OFFER);
  if (path === '/api/billing/balance') return ok({ credit_baisa: 5_000, entries: [] });
  if (path === '/api/billing/quote') {
    return ok({
      currency: 'OMR', price_source: 'offer', plan_id: body.plan_id, package_sku: body.package_sku,
      plan_amount_baisa: TOTAL, topology: 'single-region', topology_amount_baisa: 0, lines: [],
      amount_baisa: TOTAL, amount_omr: TOTAL / 1000,
    });
  }
  return { status: 404, body: { error: 'not found' } };
}

async function settle() {
  for (let round = 0; round < 4; round++) {
    for (let i = 0; i < 30; i++) await Promise.resolve();
    flushSync();
  }
}
async function debounce() {
  await vi.advanceTimersByTimeAsync(700);
  await settle();
}

const storeCart = (over: object) =>
  localStorage.setItem('org-cart', JSON.stringify({
    plan: 'm', planName: 'M', packageSku: 'plan.m', apps: ['1'], addons: [],
    orgName: 'Acme', subdomain: 'acme', email: 'demo@example.com', tld: 'one.example', ...over,
  }));
const storedCart = () => JSON.parse(localStorage.getItem('org-cart') ?? '{}');
const text = () => (document.body.textContent ?? '').replace(/\s+/g, ' ');
const byId = (id: string) => document.querySelector(`[data-testid="${id}"]`)?.textContent?.replace(/\s+/g, ' ').trim() ?? null;
const button = (label: RegExp) =>
  Array.from(document.querySelectorAll('button')).find((b) => label.test(b.textContent ?? '')) as HTMLButtonElement | undefined;
const purchase = () => button(/Purchase ·|Launch my Organization/);
const picker = () => document.querySelector('select.domain-tld') as HTMLSelectElement | null;
const offered = () => Array.from(picker()?.options ?? []).map((o) => o.value);
const count = (call: string) => calls.filter((c) => c === call).length;

let component: ReturnType<typeof mount> | null = null;
async function render(step: typeof AddonsStep | typeof CheckoutStep | typeof ReviewStep) {
  component = mount(step as typeof AddonsStep, { target: document.body });
  await settle();
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  calls = [];
  sent = {};
  lookups = 0;
  pool = ok({ domains: ['one.example', 'two.example'] });
  slug = ok({ available: true });
  mine = ok([]);
  made = { status: 201, body: { id: 'tenant-1', slug: 'acme', parent_domain: 'one.example', status: 'pending_payment' } };
  paid = { status: 404, body: { error: 'not found' } };
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    const method = (init?.method ?? 'GET').toUpperCase();
    const body = init?.body ? JSON.parse(String(init.body)) : {};
    // The question whether the purchase was ordered before: no. It orders nothing.
    if (path === PAY && body.asks_only) {
      lookups++;
      return new Response('{"already_ordered":false}', { status: 200, headers: { 'Content-Type': 'application/json' } });
    }
    calls.push(`${method} ${path}`);
    if (init?.body) sent[path] = body;
    const a = answerFor(method, path, body);
    return new Response(JSON.stringify(a.body), { status: a.status, headers: { 'Content-Type': 'application/json' } });
  });
  localStorage.setItem('org-token', 'signed-in');
  localStorage.setItem('org-refresh-token', 'signed-in');
  storeCart({});
});

afterEach(() => {
  if (component) unmount(component);
  component = null;
  vi.unstubAllGlobals();
  vi.useRealTimers();
  localStorage.clear();
  sessionStorage.clear();
  document.body.innerHTML = '';
});

describe('add-ons step — the domains on offer', () => {
  it('are the installation\'s, all of them and no other', async () => {
    await render(AddonsStep);
    expect(offered()).toEqual(['one.example', 'two.example']);
    expect(picker()?.value).toBe('one.example');
  });

  it('a first visit starts with the installation\'s first domain and stores it', async () => {
    storeCart({ tld: '' });
    await render(AddonsStep);
    expect(picker()?.value).toBe('one.example');
    expect(storedCart().tld).toBe('one.example');
    expect(byId('domain-notice')).toBeNull();
  });

  it('a stored domain that is not served is given up with a sentence', async () => {
    storeCart({ tld: 'elsewhere.example' });
    await render(AddonsStep);
    expect(picker()?.value).toBe('one.example');
    expect(byId('domain-notice')).toBe(
      'Addresses under ".elsewhere.example" are not offered here. Your address is now under ".one.example".',
    );
  });

  it('a chosen domain is stored and the address is checked again', async () => {
    await render(AddonsStep);
    await debounce();
    const before = count('GET /api/tenant/check-slug/acme');
    picker()!.value = 'two.example';
    picker()!.dispatchEvent(new Event('change', { bubbles: true }));
    await settle();
    await debounce();
    expect(storedCart().tld).toBe('two.example');
    expect(count('GET /api/tenant/check-slug/acme')).toBe(before + 1);
    expect(text()).toContain('✓ acme.two.example is available');
  });

  it('none: says so, offers no picker and calls no address available', async () => {
    pool = ok({ domains: [] });
    await render(AddonsStep);
    await debounce();
    expect(picker()).toBeNull();
    expect(byId('domains-empty')).toContain('This installation offers no domains at the moment');
    expect(text()).not.toContain('is available');
  });

  it('not readable: says so, and "Try again" reads them', async () => {
    pool = { status: 503, body: { error: 'down' } };
    await render(AddonsStep);
    expect(picker()).toBeNull();
    expect(byId('domains-error')).toContain('The domains offered here could not be read.');
    pool = ok({ domains: ['two.example', 'one.example'] });
    button(/Try again/)!.click();
    await settle();
    expect(offered()).toEqual(['two.example', 'one.example']);
    expect(picker()?.value).toBe('one.example');
  });

  it('a taken name and a check that failed are told apart', async () => {
    slug = ok({ available: false });
    await render(AddonsStep);
    await debounce();
    expect(text()).toContain('✗ acme.one.example is already taken. Please choose another name.');
    slug = { status: 503, body: { error: 'down' } };
    picker()!.value = 'two.example';
    picker()!.dispatchEvent(new Event('change', { bubbles: true }));
    await settle();
    await debounce();
    expect(text()).toContain('We could not check this address just now.');
  });
});

describe('review step', () => {
  it('names a domain that is not offered, before the checkout', async () => {
    storeCart({ tld: 'elsewhere.example' });
    await render(ReviewStep);
    expect(byId('review-address-problem')).toContain('Addresses under ".elsewhere.example" are not offered here.');
  });
  it('shows a served address without a sentence', async () => {
    await render(ReviewStep);
    expect(text()).toContain('acme.one.example');
    expect(byId('review-address-problem')).toBeNull();
  });
});

describe('checkout step — nothing is paid for an address that cannot be made as sold', () => {
  it('orders the address that stands on the page', async () => {
    storeCart({ tld: 'two.example' });
    made = { status: 201, body: { id: 'tenant-1', slug: 'acme', parent_domain: 'two.example', status: 'pending_payment' } };
    await render(CheckoutStep);
    await debounce();
    expect(text()).toContain('✓ acme.two.example is available');
    purchase()!.click();
    await settle();
    expect(sent[ORGS]).toMatchObject({ slug: 'acme', parent_domain: 'two.example' });
    expect(count(`POST ${PAY}`)).toBe(1);
  });

  it('a cart without a domain takes the installation\'s first', async () => {
    storeCart({ tld: '' });
    await render(CheckoutStep);
    purchase()!.click();
    await settle();
    expect(sent[ORGS]).toMatchObject({ parent_domain: 'one.example' });
  });

  it('a stored domain that is not served: the reason, and no purchase', async () => {
    storeCart({ tld: 'elsewhere.example' });
    await render(CheckoutStep);
    expect(byId('checkout-address-problem')).toContain('Addresses under ".elsewhere.example" are not offered here.');
    expect(purchase()?.disabled).toBe(true);
  });

  it('no domains, or a list that could not be read: the reason, and no purchase', async () => {
    pool = { status: 503, body: { error: 'down' } };
    await render(CheckoutStep);
    expect(byId('checkout-address-problem')).toContain('could not be read');
    expect(purchase()?.disabled).toBe(true);
    pool = ok({ domains: [] });
    button(/Try again/)!.click();
    await settle();
    expect(byId('checkout-address-problem')).toContain('offers no domains');
    expect(purchase()?.disabled).toBe(true);
  });

  it('a taken name: the reason, and no purchase', async () => {
    slug = ok({ available: false });
    await render(CheckoutStep);
    await debounce();
    expect(byId('checkout-address-problem')).toContain('acme.one.example is already taken.');
    expect(purchase()?.disabled).toBe(true);
  });

  it('the name of the customer\'s own unpaid order can be ordered again', async () => {
    slug = ok({ available: false });
    mine = ok([{ id: 'tenant-1', slug: 'acme', status: 'pending_payment', owner_id: 'user-1', parent_domain: 'one.example' }]);
    made = { status: 200, body: { id: 'tenant-1', slug: 'acme', parent_domain: 'one.example', status: 'pending_payment' } };
    await render(CheckoutStep);
    await debounce();
    expect(text()).toContain('is held for you by your order that is not paid yet');
    purchase()!.click();
    await settle();
    expect(count(`POST ${PAY}`)).toBe(1);
  });

  it('the name of his own order that is paid and not installed yet: he reads that it is paid, and pays nothing', async () => {
    slug = ok({ available: false });
    mine = ok([{ id: 'tenant-1', slug: 'acme', status: 'pending_payment', owner_id: 'user-1', parent_domain: 'one.example', paid_not_installed: true }]);
    await render(CheckoutStep);
    await debounce();
    expect(byId('checkout-address-problem')).toContain('Your order for acme.one.example is already paid and waits for its installation.');
    expect(text()).not.toContain('already taken');
    expect(text()).not.toContain('not paid yet');
    expect(purchase()?.disabled).toBe(true);
  });

  it('paid in the meantime: the order is refused with that, and billing was asked which order it is', async () => {
    const reason = 'This order is already paid. It waits for its installation, and you do not need to pay again.';
    made = { status: 409, body: { error: reason, code: 'order-paid' } };
    await render(CheckoutStep);
    purchase()!.click();
    await settle();
    expect(text()).toContain(reason);
    expect(count(`POST ${ORGS}`)).toBe(1);
    expect(lookups).toBe(2);
  });

  it('the name of an unpaid order under a domain that is gone: another name is advised, and no purchase', async () => {
    slug = ok({ available: false });
    mine = ok([{ id: 'tenant-1', slug: 'acme', status: 'pending_payment', owner_id: 'user-1', parent_domain: 'gone.example' }]);
    await render(CheckoutStep);
    await debounce();
    expect(byId('checkout-address-problem')).toContain('under a domain that is no longer offered. Choose another name.');
    expect(purchase()?.disabled).toBe(true);
  });

  it('refused by the installation: its sentence, and the payment is never called', async () => {
    const reason = 'Addresses under "one.example" cannot be made here. Choose one of: two.example.';
    made = { status: 422, body: { error: reason } };
    await render(CheckoutStep);
    purchase()!.click();
    await settle();
    expect(text()).toContain(reason);
    expect(count(`POST ${PAY}`)).toBe(0);
  });

  it('taken in the meantime: refused, never ordered under a name with a number', async () => {
    made = { status: 409, body: { error: 'slug is already taken' } };
    await render(CheckoutStep);
    purchase()!.click();
    await settle();
    expect(count(`POST ${ORGS}`)).toBe(1);
    expect(sent[ORGS].slug).toBe('acme');
    expect(text()).toContain('acme.one.example is already taken. Please choose another name.');
    expect(count(`POST ${PAY}`)).toBe(0);
  });

  it('an order that is already paid: says so, and leads to the Organization', async () => {
    paid = { status: 409, body: { error: 'This order is already paid. Nothing was charged now.' } };
    await render(CheckoutStep);
    purchase()!.click();
    await settle();
    expect(byId('checkout-error')).toBe('This order is already paid. Nothing was charged now.');
    expect(byId('checkout-paid-next')).toContain('You do not need to pay again. Open your Organization to see how far it is.');
    button(/Open my Organization/)!.click();
    expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
    expect(localStorage.getItem('org-cart')).toBeNull();
  });

  it('an Organization that is gone: says so, and leads nowhere', async () => {
    paid = { status: 409, body: { error: 'This Organization does not exist any more. Nothing was charged.' } };
    await render(CheckoutStep);
    purchase()!.click();
    await settle();
    expect(byId('checkout-error')).toBe('This Organization does not exist any more. Nothing was charged.');
    expect(byId('checkout-paid-next')).toBeNull();
  });

  it('an address prepared other than ordered is not paid', async () => {
    made = { status: 201, body: { id: 'tenant-1', slug: 'acme', parent_domain: 'two.example', status: 'pending_payment' } };
    await render(CheckoutStep);
    purchase()!.click();
    await settle();
    expect(text()).toContain('You ordered acme.one.example, but the address prepared was acme.two.example. Nothing was charged.');
    expect(count(`POST ${PAY}`)).toBe(0);
  });
});
