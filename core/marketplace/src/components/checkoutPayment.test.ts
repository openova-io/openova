// checkoutPayment.test.ts — the checkout page offers exactly the payment the
// platform takes, mounted in jsdom against a stand-in billing API.
//
// Billing settles an order from credit only — the customer's balance plus the
// voucher entered with the order — and refuses a shortfall with
// `402 {"error":"insufficient-credit","missing_micro":n}`
// (core/services/billing/handlers/handlers.go). There is no card path. The page
// used to show Apple Pay / Mastercard / Visa tiles and a Stripe redirect line
// whenever credit fell short, let the customer press Purchase into the 402, and
// then print the raw `402: {...}` answer.
//
// The preview answers are billing's own shape (handlers/vouchers.go,
// VoucherPreview: whole OMR in credit_omr, no baisa field).
//
// Each case below is paired: a shortfall (no card offer, the missing amount in
// words, Purchase disabled) against a covered order (Purchase enabled), and a
// credit figure the page could not read (Purchase stays enabled — billing, not
// a guessed zero, decides).

import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { tenantCacheKey } from '../lib/cart';
import { unansweredCheckout } from '../lib/checkoutAttempt';
import CheckoutStep from './CheckoutStep.svelte';

// The sentence a shortfall reads as, written out here so the copy the customer
// sees is pinned by the test, not re-derived from the code under test.
const neededSentence = (omr: string) =>
  `Your credit does not cover this order. A voucher for the missing OMR ${omr} is needed: enter its code in the voucher field above.`;

const OFFER = JSON.parse(readFileSync(join(__dirname, '..', '..', 'fixtures', 'public-packages.json'), 'utf8'));
const TOTAL = 4_490; // baisa: the quoted monthly total of the order below

const CART = {
  plan: 'm',
  planName: 'M',
  packageSku: 'plan.m',
  apps: ['1'],
  addons: [],
  orgName: 'Demo Co',
  subdomain: 'demo-co',
  email: 'demo@example.com',
  tld: 'omani.homes',
};

type Answer = { status: number; body: unknown };
const ok = (body: unknown): Answer => ({ status: 200, body });

// The answers of one test, by request path; a path without one is a 404.
let balance: Answer;
let preview: Answer;
let checkout: Answer;
let start: Answer;
let price: number; // what billing prices the order at now
let connectionLost: boolean; // the checkout request leaves, its answer never arrives
let tokenExpired: boolean; // the checkout answers 401 to the session's first token
let orgs: object[]; // the stored orders of the customer
let corrected: Answer; // to a corrected address
let codeSent: Answer; // to the request for a code
let proven: Answer; // to the code
let calls: string[];
let bodies: Record<string, any>; // the last JSON body sent to each path
let checkoutKeys: (string | null)[]; // the Idempotency-Key of each checkout request

function quoteFor(init?: RequestInit) {
  const req = JSON.parse(String(init?.body ?? '{}'));
  return {
    currency: 'OMR',
    price_source: 'offer',
    plan_id: req.plan_id,
    package_sku: req.package_sku,
    plan_amount_baisa: price,
    topology: 'single-region',
    topology_amount_baisa: 0,
    lines: [],
    amount_baisa: price,
    amount_omr: price / 1000,
  };
}

function answerFor(path: string, init?: RequestInit): Answer {
  const method = (init?.method ?? 'GET').toUpperCase();
  if (path === '/api/auth/me') return ok({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo User' } });
  if (path === '/api/billing/offer') return ok(OFFER);
  if (path === '/api/billing/quote') return ok(quoteFor(init));
  if (path === '/api/billing/balance') return balance;
  if (path === '/api/billing/vouchers/redeem-preview') return preview;
  if (path.startsWith('/api/tenant/check-slug/')) return ok({ available: true });
  if (path === '/order-domains.json') return ok({ domains: ['omani.homes'] });
  if (path === '/api/tenant/orgs' && method === 'POST') {
    return { status: 201, body: { id: 'tenant-1', slug: 'demo-co', name: 'Demo Co', status: 'active' } };
  }
  if (path === '/api/tenant/orgs') return ok(orgs);
  if (path === '/api/tenant/orgs/tenant-1' && method === 'PUT') return corrected;
  if (path === '/api/auth/magic-link') return codeSent;
  if (path === '/api/auth/verify') return proven;
  if (path === '/api/auth/logout') return ok({});
  if (path === '/api/billing/checkout') return checkout;
  if (path === '/api/auth/refresh') return ok({ token: 'tok-2', refresh_token: 'ref-2' });
  if (path === '/api/provisioning/start') return start;
  return { status: 404, body: { error: 'not found' } };
}

async function settle() {
  for (let round = 0; round < 4; round++) {
    for (let i = 0; i < 30; i++) await Promise.resolve();
    flushSync();
  }
}

const text = () => document.body.textContent ?? '';
const purchaseButton = () =>
  Array.from(document.querySelectorAll('button')).find((b) =>
    /Purchase ·|Launch my Organization|Ask for my order/.test(b.textContent ?? ''),
  ) as HTMLButtonElement | undefined;
const COVERED = '✓ Credit covers this order — no card charge needed.'; // read by the gate, FND-G23 row 85
const voucherField = () => document.querySelector('input[placeholder="e.g. OPENOVA-DEV-2026"]') as HTMLInputElement;
async function typeCode(code: string) {
  voucherField().value = code;
  voucherField().dispatchEvent(new Event('input', { bubbles: true }));
  await settle();
}
const tooSmall = (adds: string, missing: string, needed: string) =>
  `This voucher adds OMR ${adds}, but OMR ${missing} is still missing. An order takes one voucher: enter the code of one worth at least OMR ${needed} in place of this one.`;
const voucherNeeded = () => document.querySelector('[data-testid="checkout-voucher-needed"]');

function expectNoCardOffer() {
  // A boolean, not the element: printing a jsdom element in a failure message
  // walks the window and trips Svelte's rune guards, hiding the real failure.
  for (const label of ['Apple Pay', 'Mastercard', 'Visa']) {
    expect(document.querySelector(`[aria-label="${label}"]`) !== null, `${label} tile shown`).toBe(false);
  }
  expect(text()).not.toMatch(/stripe/i);
  // The covered-order line says that no card is charged; nothing else names one.
  expect(text().replace('no card charge needed', '')).not.toMatch(/\bcard\b/i);
  expect(text()).not.toContain('Payment method');
}

let component: ReturnType<typeof mount> | null = null;
async function render() {
  component = mount(CheckoutStep, { target: document.body });
  await settle();
}

beforeEach(() => {
  // Only the subdomain check's debounce uses a timer; it is never advanced.
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  calls = [];
  bodies = {};
  checkoutKeys = [];
  balance = ok({ credit_baisa: 0, entries: [] });
  preview = { status: 404, body: { error: 'voucher not valid' } };
  checkout = { status: 500, body: { error: 'unexpected checkout' } };
  start = { status: 404, body: { error: 'not found' } };
  price = TOTAL;
  connectionLost = false;
  tokenExpired = false;
  orgs = [];
  corrected = { status: 500, body: { error: 'unexpected correction' } };
  codeSent = ok({ message: 'sent' });
  proven = ok({ token: 'tok-new', refresh_token: 'ref-new' });
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    // The question whether the purchase was ordered before: no.
    if (path === '/api/billing/checkout' && JSON.parse(String(init?.body)).asks_only) {
      return new Response('{"already_ordered":false}', { status: 200 });
    }
    calls.push(path);
    if (init?.body) bodies[path] = JSON.parse(String(init.body));
    if (path === '/api/billing/checkout') {
      checkoutKeys.push(new Headers(init?.headers).get('Idempotency-Key'));
      if (connectionLost) throw new TypeError('Failed to fetch');
      if (tokenExpired && new Headers(init?.headers).get('Authorization') === 'Bearer tok-1') {
        return new Response('{"error":"unauthorized"}', { status: 401 });
      }
    }
    const a = answerFor(path, init);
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
  sessionStorage.clear();
  document.body.innerHTML = '';
});

describe('checkout — a stored order whose address the sign-in does not take', () => {
  const PROBLEM = 'Your order cannot be finished with the address a@b.example. Please enter another address of yours.';
  const stored = (status: string, more: object = {}) => ({ id: 'tenant-1', slug: 'demo-co', name: 'Demo Co', status, ...more });
  const form = () => document.querySelector('[data-testid="correct-address"]') as HTMLFormElement | null;
  // the two steps of the form: the address, and the code mailed to it
  async function fill(value: string) {
    const field = form()!.querySelector('input')!;
    field.value = value;
    field.dispatchEvent(new Event('input', { bubbles: true }));
    await settle();
    form()!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
  }
  const CODE = '123456';
  const alert = () => form()?.querySelector('[role="alert"]')?.textContent;
  const sent = (path: string) => calls.filter((p) => p === path).length;
  beforeEach(async () => {
    balance = ok({ credit_baisa: 5_000, entries: [] });
    localStorage.setItem(tenantCacheKey('user-1', 'm', 'demo-co', 'omani.homes'), 'tenant-1');
  });

  it('is told before the payment, and goes on to it after the correction', async () => {
    orgs = [stored('pending_payment', { owner_email_problem: PROBLEM })];
    await render();
    purchaseButton()!.click();
    await settle();
    expect(document.querySelector('[data-testid="correct-address-problem"]')?.textContent).toBe(PROBLEM);
    expect(calls).not.toContain('/api/billing/checkout');
    expect(purchaseButton() === undefined).toBe(true);

    codeSent = { status: 400, body: { error: 'email-invalid', detail: 'This is not a mail address the platform can use.' } };
    await fill('still wrong');
    expect(alert()).toBe('This is not a mail address the platform can use.');

    // the address alone changes nothing: its mailbox is proven first
    codeSent = ok({ message: 'sent' });
    await fill(' New@example.com ');
    expect(bodies['/api/auth/magic-link']).toEqual({ email: 'new@example.com' });
    expect(text()).toContain('new@example.com');
    proven = { status: 401, body: { error: 'invalid or expired code' } };
    await fill('000000');
    expect(alert()).toBe('invalid or expired code');
    expect(sent('/api/auth/verify')).toBe(1);
    expect(sent('/api/tenant/orgs/tenant-1')).toBe(0);

    corrected = ok(stored('pending_payment'));
    orgs = [stored('pending_payment')];
    proven = ok({ token: 'tok-new', refresh_token: 'ref-new' });
    const session = localStorage.getItem('org-token');
    await fill(CODE);
    expect(bodies['/api/auth/verify']).toEqual({ email: 'new@example.com', code: CODE });
    expect(bodies['/api/tenant/orgs/tenant-1']).toEqual({ owner_email: 'new@example.com', owner_email_proof: 'tok-new' });
    // this browser stays signed in as it was, and the session not needed ends
    expect(localStorage.getItem('org-token')).toBe(session);
    expect(bodies['/api/auth/logout']).toEqual({ refresh_token: 'ref-new' });
    expect(form() === null).toBe(true);
    expect(calls).not.toContain('/api/billing/checkout');
    purchaseButton()!.click();
    await settle();
    expect(calls.filter((p) => p === '/api/billing/checkout')).toHaveLength(1);
  });

  it('that was paid before is followed after the correction and never paid again', async () => {
    orgs = [stored('failed', { owner_email_problem: PROBLEM })];
    corrected = ok(stored('provisioning'));
    await render();
    purchaseButton()!.click();
    await settle();
    await fill('typo@example.com');
    document.querySelector<HTMLButtonElement>('[data-testid="correct-address-other"]')!.click();
    await settle();
    await fill('new@example.com');
    // the code works once: a second try of the correction asks for no other
    const again = corrected;
    corrected = { status: 503, body: { error: 'Please try once more.' } };
    await fill(CODE);
    expect(alert()).toBe('Please try once more.');
    corrected = again;
    form()!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle();
    expect(sent('/api/auth/verify')).toBe(1);
    expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
    expect(localStorage.getItem('org-cart')).toBeNull();
    expect(calls).not.toContain('/api/billing/checkout');
  });
});

describe('checkout — the payment offered is the payment billing takes', () => {
  it('credit short of the total: no card offer, the missing amount in words, Purchase disabled', async () => {
    await render();
    expect(document.querySelector('[data-testid="checkout-total"]')?.textContent).toBe('OMR 4.490');
    expectNoCardOffer();
    expect(voucherNeeded()?.textContent?.trim()).toBe(neededSentence('4.490'));
    expect(purchaseButton()?.disabled).toBe(true);
  });

  it('part credit: the notice names only the remainder', async () => {
    balance = ok({ credit_baisa: 1_000, entries: [] });
    await render();
    expectNoCardOffer();
    expect(voucherNeeded()?.textContent?.trim()).toBe(neededSentence('3.490'));
    expect(purchaseButton()?.disabled).toBe(true);
  });

  it('a balance that covers the total: no notice, Purchase enabled', async () => {
    balance = ok({ credit_baisa: 5_000, entries: [] });
    await render();
    expect(text()).toContain(COVERED);
    expectNoCardOffer();
    expect(voucherNeeded()).toBeNull();
    expect(purchaseButton()?.disabled).toBe(false);
  });

  it('a voucher that covers the total: no notice, Purchase enabled, the voucher field still there', async () => {
    localStorage.setItem('org-pending-voucher', 'WELCOME-5');
    preview = ok({ code: 'WELCOME-5', credit_omr: 5, description: '', active: true, accepting_redemptions: true });
    await render();
    expect(calls).toContain('/api/billing/vouchers/redeem-preview');
    expect(text()).toContain(COVERED);
    expect(voucherNeeded()).toBeNull();
    expect(purchaseButton()?.disabled).toBe(false);
    expect((document.querySelector('input[placeholder="e.g. OPENOVA-DEV-2026"]') as HTMLInputElement)?.value).toBe('WELCOME-5');
  });

  it('a voucher smaller than the order, the balance enough for the rest: Purchase enabled', async () => {
    localStorage.setItem('org-pending-voucher', 'HALF');
    preview = ok({ code: 'HALF', credit_omr: 2, description: '', active: true, accepting_redemptions: true });
    balance = ok({ credit_baisa: 2_490, entries: [] });
    await render();
    expect(text()).toContain(COVERED);
    expect(voucherNeeded()).toBeNull();
    expect(purchaseButton()?.disabled).toBe(false);
  });

  it('a voucher smaller than the order, the balance not enough: says one larger voucher must replace it', async () => {
    localStorage.setItem('org-pending-voucher', 'HALF');
    preview = ok({ code: 'HALF', credit_omr: 2, description: '', active: true, accepting_redemptions: true });
    balance = ok({ credit_baisa: 1_000, entries: [] });
    await render();
    expect(voucherNeeded()?.textContent?.trim()).toBe(tooSmall('2.000', '1.490', '3.490'));
    expect(text()).toContain('Still missing');
    expect(text()).not.toContain('Due now');
    expect(purchaseButton()?.disabled).toBe(true);
  });

  it('the voucher asked for, entered in place of the small one, makes the order possible', async () => {
    localStorage.setItem('org-pending-voucher', 'HALF');
    preview = ok({ code: 'HALF', credit_omr: 2, description: '', active: true, accepting_redemptions: true });
    await render();
    expect(voucherNeeded()?.textContent?.trim()).toBe(tooSmall('2.000', '2.490', '4.490'));
    preview = ok({ code: 'WHOLE', credit_omr: 5, description: '', active: true, accepting_redemptions: true });
    await typeCode('whole');
    await vi.advanceTimersByTimeAsync(400);
    await settle();
    expect(voucherNeeded()).toBeNull();
    expect(purchaseButton()?.disabled).toBe(false);
    // Billing looks the code up exactly as sent: it gets the stored spelling.
    purchaseButton()!.click();
    await settle();
    expect(bodies['/api/billing/checkout'].promo_code).toBe('WHOLE');
  });

  it('a code being typed is asked for once, after a pause, and Purchase waits for the answer', async () => {
    balance = ok({ credit_baisa: 5_000, entries: [] });
    await render();
    for (const part of ['W', 'WH', 'WHO']) await typeCode(part);
    expect(calls).not.toContain('/api/billing/vouchers/redeem-preview');
    expect(text()).toContain('Checking your credit…');
    await vi.advanceTimersByTimeAsync(400);
    await settle();
    expect(calls.filter((c) => c === '/api/billing/vouchers/redeem-preview')).toHaveLength(1);
  });

  it.each([
    ['unknown', { status: 404, body: { error: 'voucher not valid' } }, 'it does not exist or has been retired'],
    ['inactive', { status: 410, body: { code: 'BOGUS', credit_omr: 5, active: false, accepting_redemptions: false } }, 'it is not active'],
    ['at its limit', { status: 410, body: { code: 'BOGUS', credit_omr: 5, active: true, accepting_redemptions: false } }, 'reached its redemption limit'],
  ])('a code billing does not redeem (%s) is called not valid, with the reason', async (_name, answer, reason) => {
    localStorage.setItem('org-pending-voucher', 'BOGUS');
    preview = answer;
    await render();
    const notice = voucherNeeded()?.textContent ?? '';
    expect(notice).toContain('not valid');
    expect(notice).toContain(reason);
    expect(notice).not.toContain('in the voucher field above');
    expect(purchaseButton()?.disabled).toBe(true);
  });

  it('a code that is not valid stops even an order the balance covers, until it is cleared', async () => {
    localStorage.setItem('org-pending-voucher', 'BOGUS');
    balance = ok({ credit_baisa: 5_000, entries: [] });
    await render();
    expect(voucherNeeded()?.textContent).toContain('Your balance covers this order without it: clear the field to continue.');
    expect(purchaseButton()?.disabled).toBe(true);
    await typeCode('');
    expect(voucherNeeded()).toBeNull();
    expect(purchaseButton()?.disabled).toBe(false);
  });

  it('a voucher the page could not check is not called invalid: Purchase stays enabled, billing decides', async () => {
    localStorage.setItem('org-pending-voucher', 'WELCOME-5');
    preview = { status: 503, body: { error: 'billing unavailable' } };
    await render();
    expect(voucherNeeded()).toBeNull();
    expect(text()).toContain("Couldn't check this voucher");
    expect(purchaseButton()?.disabled).toBe(false);
  });

  it('a balance below zero is owed on top of the order', async () => {
    balance = ok({ credit_baisa: -500, entries: [] });
    await render();
    expect(text()).toContain('Balance owed');
    expect(voucherNeeded()?.textContent?.trim()).toBe(neededSentence('4.990'));
  });

  it('a balance the page could not read is not read as zero: Purchase stays enabled, billing decides', async () => {
    balance = { status: 503, body: { error: 'billing unavailable' } };
    await render();
    expect(voucherNeeded()).toBeNull();
    expect(purchaseButton()?.disabled).toBe(false);
  });
});

describe('checkout — billing refuses a shortfall (402)', () => {
  async function purchase() {
    purchaseButton()!.click();
    await settle();
    expect(calls).toContain('/api/billing/checkout');
    return document.querySelector('[data-testid="checkout-error"]')?.textContent?.trim() ?? '';
  }

  it('no voucher sent: asks for one worth what billing found missing, and reads the balance again', async () => {
    balance = ok({ credit_baisa: 5_000, entries: [] });
    checkout = { status: 402, body: { error: 'insufficient-credit', missing_micro: 1_500_000 } };
    await render();
    balance = ok({ credit_baisa: 2_990, entries: [] }); // spent in another tab
    expect(await purchase()).toBe(neededSentence('1.500'));
    expect(voucherNeeded()?.textContent?.trim()).toBe(neededSentence('1.500'));
    expect(purchaseButton()?.disabled).toBe(true);
  });

  it('a voucher of unknown worth was sent: names what is missing and no figure for a voucher', async () => {
    localStorage.setItem('org-pending-voucher', 'WELCOME-5');
    preview = { status: 503, body: { error: 'billing unavailable' } };
    checkout = { status: 402, body: { error: 'insufficient-credit', missing_micro: 1_500_000 } };
    await render();
    expect(await purchase()).toBe('Your credit does not cover this order: OMR 1.500 is still missing. The order was not placed.');
  });

  it('a code this customer already used: says so, counts it no longer, holds Purchase', async () => {
    localStorage.setItem('org-pending-voucher', 'WELCOME-5');
    preview = ok({ code: 'WELCOME-5', credit_omr: 5, description: '', active: true, accepting_redemptions: true });
    checkout = { status: 400, body: { error: 'invalid promo code: promo code already redeemed by this customer' } };
    await render();
    expect(await purchase()).toBe('You have already used this voucher code: it works once per customer. The order was not placed.');
    expect(voucherNeeded()?.textContent).toContain('A voucher worth at least OMR 4.490 is needed');
    expect(purchaseButton()?.disabled).toBe(true);
  });

  it('a voucher sent: reads the 402 as the sentence for a voucher that is too small, never the raw answer', async () => {
    // Preview and balance said the order is covered; billing then found the
    // wallet 1.500 OMR short after the voucher (metered usage in between).
    localStorage.setItem('org-pending-voucher', 'WELCOME-5');
    preview = ok({ code: 'WELCOME-5', credit_omr: 5, description: '', active: true, accepting_redemptions: true });
    checkout = { status: 402, body: { error: 'insufficient-credit', missing_micro: 1_500_000 } };
    await render();
    const button = purchaseButton();
    expect(button?.disabled).toBe(false);
    button!.click();
    await settle();
    expect(calls).toContain('/api/billing/checkout');
    const error = document.querySelector('[data-testid="checkout-error"]')?.textContent?.trim() ?? '';
    expect(error).toBe(tooSmall('5.000', '1.500', '6.500'));
    expect(error).not.toContain('402');
    expect(error).not.toContain('{');
    expectNoCardOffer();
  });
});

describe('checkout — the order is placed and paid', () => {
  it.each([
    ['answers', ok({ id: 'prov-1' })],
    ['fails', { status: 502, body: { error: 'dial tcp internal:8083' } }],
  ])('the direct start %s: no error, one order, the cart is cleared', async (_name, answer) => {
    balance = ok({ credit_baisa: 5_000, entries: [] });
    checkout = ok({ paid_by_credit: true, order_id: 'order-1' });
    start = answer;
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    await render();
    purchaseButton()!.click();
    await settle();
    expect(calls).toContain('/api/provisioning/start');
    expect(document.querySelector('[data-testid="checkout-error"]')?.textContent?.trim() ?? '').toBe('');
    expect(text()).not.toContain('dial tcp');
    expect(calls.filter((c) => c === '/api/billing/checkout')).toHaveLength(1);
    expect(localStorage.getItem('org-cart') ?? '').not.toContain('demo-co');
    vi.restoreAllMocks();
  });

  it('a start that fails is told in words, and nothing on the page pays again', async () => {
    balance = ok({ credit_baisa: 5_000, entries: [] });
    checkout = ok({ paid_by_credit: true, order_id: 'order-1' });
    start = { status: 502, body: { error: 'dial tcp internal:8083' } };
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    await render();
    purchaseButton()!.click();
    await settle();
    const said = document.querySelector('[data-testid="checkout-start-delayed"]');
    expect(said?.textContent).toContain('Your order is placed and your payment is kept');
    expect(said?.textContent).toContain('it starts by itself');
    expect(said?.getAttribute('role')).toBe('status');
    expect(document.activeElement?.textContent).toBe('Your order is placed and your payment is kept');
    expect(text()).not.toMatch(/502|dial tcp/);
    expect(purchaseButton() === undefined).toBe(true);
    const buttons = Array.from(document.querySelectorAll('button')).map((b) => b.textContent?.trim());
    expect(buttons).toEqual(['Open my Organization']);
    vi.restoreAllMocks();
  });
});

describe('checkout — one purchase is paid once (Idempotency-Key)', () => {
  const paid = ok({ paid_by_credit: true, order_id: 'order-1' });
  const press = async () => {
    purchaseButton()!.click();
    await settle();
  };

  beforeEach(() => {
    balance = ok({ credit_baisa: 9_000, entries: [] });
    start = ok({ id: 'prov-1' });
  });

  it('a double click sends one checkout, with a key', async () => {
    checkout = paid;
    await render();
    const button = purchaseButton()!;
    button.click();
    button.click();
    await settle();
    expect(checkoutKeys).toHaveLength(1);
    expect(checkoutKeys[0]).toMatch(/^[0-9a-f]{32}$/);
    expect(bodies['/api/billing/checkout'].expected_total_baisa).toBe(TOTAL);
    expect(calls.filter((c) => c === '/api/provisioning/start')).toHaveLength(1);
  });

  it('pressed again after a lost connection, also on a reloaded page: the same key', async () => {
    connectionLost = true;
    await render();
    await press();
    await press();
    unmount(component!);
    document.body.innerHTML = '';
    connectionLost = false;
    checkout = paid;
    await render();
    await press();
    expect(checkoutKeys).toHaveLength(3);
    expect(checkoutKeys[0]).toBeTruthy();
    expect(new Set(checkoutKeys).size).toBe(1);
    // The purchase was answered: the next one is a new attempt.
    expect(unansweredCheckout('user-1')).toBeNull();
  });

  it('the repeat after a refreshed session token carries the same key', async () => {
    tokenExpired = true;
    checkout = paid;
    await render();
    await press();
    expect(checkoutKeys).toHaveLength(2);
    expect(checkoutKeys[0]).toBeTruthy();
    expect(checkoutKeys[1]).toBe(checkoutKeys[0]);
  });
});
