// An order whose answer was lost: the real CheckoutStep against a stand-in that
// REMEMBERS (Organizations, orders by key, balance, vouchers), as the services
// do, so that a second Organization or a second debit shows.
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

import { flushSync, mount, unmount } from 'svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { logout } from '../lib/api';
import { tenantCacheKey } from '../lib/cart';
import { ATTEMPT_STRINGS, endCheckoutAttempt, keepCheckoutAttempt, unansweredCheckout } from '../lib/checkoutAttempt';
import CheckoutStep from './CheckoutStep.svelte';

const OFFER = JSON.parse(readFileSync(join(__dirname, '..', '..', 'fixtures', 'public-packages.json'), 'utf8'));
const TOTAL = 4_490;
const CART = {
  plan: 'm', planName: 'M', packageSku: 'plan.m', apps: ['1'], addons: [], orgName: 'Demo Co',
  subdomain: 'demo-co', email: 'demo@example.com', tld: 'example.com',
};

let orgs: { id: string; slug: string; status: string; owner_id: string; stranger?: true }[]; // a stranger's is not in the customer's list
let orders: { id: string; key: string | null; tenant: string; promo?: string; body: string; at: number; by?: string }[]; // by: another customer
let balance: number;
let price = TOTAL; // what billing prices the order at now
let currency = 'OMR'; // ... and in which currency
let creditCurrency = 'OMR'; // the currency the balance is kept in
let offer = { version: 7, vcpu: '1.796' }; // the published offer: its version and a usage rate
let vouchers: Record<string, { omr: number; left: number }>;
let redeemed: Set<string>;
let loseCheckoutAnswer: boolean;
let networkDown: boolean;
let orgsFailOnce = false;
let refuseNext: number | null = null;
let serverNow = 0; // hours on billing's own clock
let raw200: string | null = null; // the next checkout is answered 200 with this text by something before billing
let reused = false; // billing reads the content of a stored key differently
let loseCreateAnswer = false;
let holdCheckout: Promise<void> | null = null;
let sent: { key: string | null; body: any }[] = [];
let created = 0; // Organizations ever made: an id is never given twice
let questions: any[] = []; // "did I order this before?", which names no Organization
let closed = new Set<string | null>(); // keys a question closed
let unheard = new Set<string>(); // deleted Organizations billing has not heard of
let unlisted = new Set<string>(); // restored Organizations this customer is no longer a member of
let stall = false; // the next checkout is on its way for longer than the browser waits
let late: (() => unknown) | null = null; // ... and this lets it arrive
let notOwner = false;
let sessionOver = false;
let plansOffered = ['s', 'm', 'l', 'xl'];
let refuseRepeats: number | null = null; // every order is refused with this, before billing looks at its key
let refuseLookup: number | null = null; // the question before a new order is refused with this
let unseen = false; // the question comes before billing booked the order, so the order is sent again
let refuseQuestions: number | null = null; // ... and every question (0: no answer at all)
let hideAnswer: number | null = null; // the next checkout does its work, but the browser gets this status
let oldBilling = false; // billing is still the release that knows neither the key nor the question
let otherTab: (() => void) | null = null; // what another tab does while this one creates its Organization
let starts: any[] = []; // the direct starts of provisioning
// What came back for each key, and each kept order that left the browser
// although nothing that came back says what became of it.
let answers = new Map<string | null, { status: number; body?: any }[]>();
let ended: string[] = [];
let endedUnanswered: string[] = [];
function answered(key: string): boolean {
  const all = answers.get(key) ?? [];
  return all.some((a) => a.body?.paid_by_credit === true || a.body?.code === 'idempotency-key-reused' || a.body?.code === 'order-not-placed' || a.body?.code === 'already-ordered')
    // Each sending was refused after a look at the key: none is on its way.
    || (all.length > 0 && all.every((a) => [400, 402, 409, 422].includes(a.status)));
}
function watchKeptOrders() {
  const keyIn = (name: string, text: string | null) => {
    if (!name.startsWith('org-checkout-attempt:') || !text) return null;
    try { return JSON.parse(text).key as string; } catch { return null; }
  };
  const { removeItem, setItem } = Storage.prototype;
  const leaves = (key: string | null, next: string | null) => {
    if (!key || key === next) return;
    ended.push(key);
    if (!answered(key)) endedUnanswered.push(key);
  };
  vi.spyOn(Storage.prototype, 'removeItem').mockImplementation(function (this: Storage, name: string) {
    leaves(keyIn(name, this.getItem(name)), null);
    removeItem.call(this, name);
  });
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, name: string, text: string) {
    leaves(keyIn(name, this.getItem(name)), keyIn(name, text));
    setItem.call(this, name, text);
  });
}

// The customer's newest order of the same purchase that he still has, or any for
// the same Organization, and the older ones (refuseSamePurchase in
// core/services/billing). Billing hears of a deletion by an event, which may
// not have arrived: "unheard" holds those Organizations. One that was reported
// deleted and exists after all ("unlisted") is named as living.
const content = (b: any) => JSON.stringify([b.plan_id, b.package_sku, [...b.apps].sort(), [...b.addons].sort(), b.topology ?? 'single-region']);
function earlier(body: any) {
  let consented = false;
  const found: { order_id: string; tenant_id: string }[] = [];
  for (const o of [...orders].reverse()) {
    if (o.by && o.tenant !== body.tenant_id) continue;
    if (found.length || o.tenant !== body.tenant_id) {
      const gone = orgs.find((g) => g.id === o.tenant)?.status === 'deleted' && !unheard.has(o.tenant);
      if (gone || consented || content(JSON.parse(o.body)) !== content(body)) continue;
      if (!found.length && o.id === body.besides_order) { consented = true; continue; }
    }
    found.push({ order_id: o.id, tenant_id: o.tenant });
  }
  const [named, ...older] = found;
  if (!named) return null;
  const living = found.map((o) => o.tenant_id).filter((id) => unlisted.has(id));
  return { status: 409, body: { error: 'already ordered', code: 'already-ordered', ...named, ...(older.length ? { older } : {}), ...(living.length ? { living } : {}) } };
}

function server(path: string, method: string, body: any, key: string | null): { status: number; body: unknown } {
  const ok = (b: unknown) => ({ status: 200, body: b });
  // The domains the installation offers: the cart's is one of them.
  if (path === '/order-domains.json') return ok({ domains: [CART.tld] });
  if (sessionOver) return { status: 401, body: { error: 'the session is over' } };
  if (path === '/api/auth/me') return ok({ user: { id: 'user-1', email: 'demo@example.com', name: 'Demo' } });
  // Signing out ends the session on the server first and throws where it does not.
  if (path === '/api/auth/logout' && method === 'POST') return ok({ status: 'ok' });
  if (path === '/api/billing/offer') return ok(OFFER);
  if (path === '/api/billing/quote') {
    return ok({ currency, price_source: 'offer', offer_version: offer.version, plan_id: body.plan_id, package_sku: body.package_sku,
      overage_mode: body.overage_mode ?? 'capped', overage_rates: [{ key: 'vcpu', sku: 'k8s.vcpu', unit: 'vCPU', price_month: offer.vcpu }],
      plan_amount_baisa: price, topology: 'single-region', topology_amount_baisa: 0, lines: [],
      amount_baisa: price, amount_omr: price / 1000 });
  }
  if (path === '/api/billing/balance') return ok({ credit_baisa: creditCurrency === 'OMR' ? balance : 0, credits: [{ currency: creditCurrency, credit_baisa: balance }], entries: [] });
  if (path === '/api/billing/vouchers/redeem-preview') {
    const v = vouchers[body.code];
    if (!v) return { status: 404, body: { error: 'voucher not valid' } };
    const b = { code: body.code, credit_omr: v.omr, description: '', active: true, accepting_redemptions: v.left > 0 };
    return v.left > 0 ? ok(b) : { status: 410, body: b };
  }
  if (path.startsWith('/api/tenant/check-slug/')) return ok({ available: !orgs.some((o) => path.endsWith('/' + o.slug)) });
  if (path === '/api/tenant/orgs' && method === 'POST') {
    const taken = orgs.find((o) => o.slug === body.slug);
    // The customer's own Organization that nobody paid is his to order.
    if (taken?.status === 'pending_payment' && taken.owner_id === 'user-1') return { status: 201, body: taken };
    if (taken) return { status: 409, body: { error: 'slug is already taken' } };
    const o = {
      id: `tenant-${++created}`, slug: body.slug, status: 'pending_payment',
      owner_id: 'user-1', parent_domain: body.parent_domain,
    };
    orgs.push(o);
    return { status: 201, body: o };
  }
  if (path === '/api/tenant/orgs' && orgsFailOnce) { orgsFailOnce = false; return { status: 503, body: { error: 'x' } }; }
  if (path === '/api/tenant/orgs') return ok(orgs.filter((o) => !o.stranger && !unlisted.has(o.id)));
  if (path === '/api/billing/checkout' && oldBilling) {
    if (!body.plan_id || !body.tenant_id) return { status: 400, body: { error: 'plan_id and tenant_id are required' } };
    sent.push({ key, body });
    // It prices the order before it books it, and reads only the fields it knows.
    if (body.spend_limit_month && body.overage_mode !== 'grow') return { status: 400, body: { error: 'spend_limit_month applies only in grow mode' } };
    if (balance < TOTAL) return { status: 402, body: { error: 'insufficient-credit', missing_micro: (TOTAL - balance) * 1000 } };
    balance -= TOTAL;
    orders.push({ id: `order-${orders.length + 1}`, key: null, tenant: body.tenant_id, body: JSON.stringify(body), at: serverNow });
    return ok({ paid_by_credit: true, order_id: orders[orders.length - 1].id });
  }
  if (path === '/api/billing/checkout' && body.asks_only && !body.tenant_id) {
    questions.push(body);
    if (refuseLookup) return { status: refuseLookup, body: { error: 'x' } };
    return (unseen ? null : earlier(body)) ?? ok({ already_ordered: false });
  }
  if (path === '/api/billing/checkout') {
    sent.push({ key, body });
    if (refuseNext) { const status = refuseNext; refuseNext = null; return { status, body: { error: 'x' } }; }
    const refuse = body.asks_only ? refuseQuestions : refuseRepeats;
    if (refuse) return { status: refuse, body: { error: 'x' } };
    // A question is about the customer's own key: no Organization is touched.
    if (notOwner && !body.asks_only) return { status: 403, body: { error: 'not your Organization' } };
    const notPlaced = { status: 409, body: { error: 'the order was not placed', code: 'order-not-placed' } };
    if (closed.has(key)) return notPlaced;
    const known = orders.find((o) => o.key === key && o.tenant === body.tenant_id && serverNow - o.at < 365 * 24);
    if (known && (reused || known.body !== JSON.stringify(body))) {
      return { status: 422, body: { error: 'this Idempotency-Key was already used for another order', code: 'idempotency-key-reused' } };
    }
    if (known) return ok({ paid_by_credit: true, order_id: known.id });
    if (body.asks_only) { closed.add(key); return notPlaced; }
    const newOffer = body.overage_mode === 'grow' && body.expected_offer_version !== offer.version;
    if (body.expected_total_baisa !== price || body.expected_currency !== currency || newOffer) {
      const quote = server('/api/billing/quote', 'POST', body, null).body;
      const code = body.expected_total_baisa !== price || body.expected_currency !== currency ? 'total-changed' : 'offer-changed';
      return { status: 409, body: { error: 'the total changed', code, quote } };
    }
    if (currency !== creditCurrency && (price > 0 || body.overage_mode === 'grow')) {
      const quote = server('/api/billing/quote', 'POST', body, null).body;
      return { status: 409, body: { error: 'the credit cannot pay this offer', code: 'credit-currency', credit_currency: creditCurrency, quote } };
    }
    const same = earlier(body);
    if (same) return same;
    if (!plansOffered.includes(body.plan_id)) return { status: 400, body: { error: 'the package is not on offer' } };
    // overage_mode is capped when absent (checkOverage in core/services/billing).
    if (body.spend_limit_month && body.overage_mode !== 'grow') return { status: 400, body: { error: 'spend_limit_month applies only in grow mode' } };
    let b = balance;
    if (body.promo_code) {
      if (redeemed.has(body.promo_code)) return { status: 400, body: { error: 'invalid promo code: promo code already redeemed by this customer' } };
      b += vouchers[body.promo_code].omr * 1000;
    }
    if (b < price) return { status: 402, body: { error: 'insufficient-credit', missing_micro: (price - b) * 1000 } };
    if (body.promo_code) { redeemed.add(body.promo_code); vouchers[body.promo_code].left -= 1; }
    balance = b - price;
    orders.push({ id: `order-${orders.length + 1}`, key, tenant: body.tenant_id, promo: body.promo_code, body: JSON.stringify(body), at: serverNow });
    const org = orgs.find((o) => o.id === body.tenant_id);
    if (org) org.status = 'active';
    return ok({ paid_by_credit: true, order_id: orders[orders.length - 1].id });
  }
  if (path === '/api/provisioning/start') { starts.push(body); return ok({ id: 'prov-1' }); }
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
// Pressed, paid, and the answer lost.
async function lost() {
  balance = 20_000;
  loseCheckoutAnswer = true;
  await load();
  await press();
  loseCheckoutAnswer = false;
  expect(orders).toHaveLength(1);
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  orgs = []; created = 0; orders = []; balance = 0; price = TOTAL; currency = 'OMR'; creditCurrency = 'OMR'; offer = { version: 7, vcpu: '1.796' }; vouchers = {}; redeemed = new Set();
  loseCheckoutAnswer = false; networkDown = false; orgsFailOnce = false; refuseNext = null; sent = [];
  questions = []; refuseLookup = null; unseen = false;
  plansOffered = ['s', 'm', 'l', 'xl']; refuseRepeats = null; refuseQuestions = null;
  answers = new Map(); ended = []; endedUnanswered = [];
  hideAnswer = null; otherTab = null; starts = []; oldBilling = false;
  watchKeptOrders();
  closed = new Set(); unheard = new Set(); unlisted = new Set(); stall = false; late = null; notOwner = false; sessionOver = false;
  serverNow = 0; raw200 = null; reused = false; loseCreateAnswer = false; holdCheckout = null;
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const path = new URL(input, 'https://x').pathname;
    const key = new Headers(init?.headers).get('Idempotency-Key');
    const came = (a: { status: number; body?: unknown }) => {
      if (path === '/api/billing/checkout') answers.set(key, [...(answers.get(key) ?? []), a]);
    };
    const failed = () => { came({ status: 0 }); return new TypeError('Failed to fetch'); };
    if (networkDown) throw failed();
    if (path === '/api/billing/checkout' && !JSON.parse(String(init?.body)).tenant_id) {
      const a = server(path, 'POST', JSON.parse(String(init?.body)), key);
      // "Already ordered", for the Organization of the kept order, is its answer too.
      const kept = unansweredCheckout('user-1');
      if (kept && (a.body as any)?.tenant_id === kept.tenant.id) answers.set(kept.key, [...(answers.get(kept.key) ?? []), a]);
      return new Response(JSON.stringify(a.body), { status: a.status });
    }
    if (path === '/api/billing/checkout' && raw200 !== null) {
      const text = raw200;
      raw200 = null;
      came({ status: 200 });
      return new Response(text, { status: 200 });
    }
    const arrive = () => server(path, (init?.method ?? 'GET').toUpperCase(), init?.body ? JSON.parse(String(init.body)) : null, key);
    if (path === '/api/billing/checkout' && stall) {
      stall = false;
      // It passed the look at the offer when it was sent and waits after it.
      late = () => { const now = plansOffered; plansOffered = ['s', 'm', 'l', 'xl']; const a = arrive(); plansOffered = now; return a; };
      throw failed();
    }
    if (path === '/api/billing/checkout' && refuseQuestions === 0 && JSON.parse(String(init?.body)).asks_only) throw failed();
    const a = arrive();
    if (path === '/api/billing/checkout' && loseCheckoutAnswer) throw failed();
    if (path === '/api/billing/checkout' && holdCheckout) await holdCheckout;
    if (path === '/api/billing/checkout' && hideAnswer) {
      const status = hideAnswer;
      hideAnswer = null;
      came({ status });
      return new Response('{"error":"x"}', { status });
    }
    if (path === '/api/tenant/orgs' && init?.method === 'POST' && otherTab) {
      const act = otherTab;
      otherTab = null;
      act();
    }
    came(a);
    if (path === '/api/tenant/orgs' && init?.method === 'POST' && loseCreateAnswer) {
      loseCreateAnswer = false;
      throw new TypeError('Failed to fetch');
    }
    return new Response(JSON.stringify(a.body), { status: a.status, headers: { 'Content-Type': 'application/json' } });
  });
  localStorage.setItem('org-token', 'tok-1');
  localStorage.setItem('org-refresh-token', 'ref-1');
  localStorage.setItem('org-cart', JSON.stringify(CART));
});
afterEach(() => {
  vi.restoreAllMocks();
  if (component) unmount(component);
  component = null;
  vi.unstubAllGlobals();
  vi.useRealTimers();
  localStorage.clear();
  document.body.innerHTML = '';
  expect(endedUnanswered, 'kept orders that ended without billing saying "paid" or "not placed"').toEqual([]);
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
    unseen = true;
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

  it.each([401, 408, 429, 500, 503])('a repeat answered %i does not say the first was unpaid: the order stays kept', async (status) => {
    balance = 20_000;
    loseCheckoutAnswer = true;
    await load();
    await press();
    loseCheckoutAnswer = false;
    refuseNext = status;
    unseen = true;
    await press();
    expect(panel()).not.toBeNull();
    expect(error()).not.toBe('');
    // A 401 also ends the session in this browser: sign in again.
    localStorage.setItem('org-token', 'tok-1');
    await load();
    await press();
    expect(orders).toHaveLength(1);
  });

  // The refusals billing (or something before it) can give a repeat. Each is
  // about the request, never about the first sending of the same order.
  const REFUSALS = [400, 401, 402, 403, 404, 408, 409, 410, 413, 422, 429, 500, 502, 503, 504];
  const QUESTION_REFUSALS = [0, 400, 403, 404, 408, 409, 422, 429, 500, 503];
  it.each(REFUSALS.flatMap((s) => QUESTION_REFUSALS.map((q) => [s, q])))(
    'a repeat refused with %i while the question gets %i: the order stays kept and is paid once', async (status, question) => {
      balance = 20_000;
      stall = true;
      await load();
      await press();
      const key = sent[0]?.key ?? unansweredCheckout('user-1')!.key;
      refuseRepeats = status;
      refuseQuestions = question;
      await press();
      expect(unansweredCheckout('user-1')?.key).toBe(key);
      expect(ended).toEqual([]);
      expect(panel()).not.toBeNull();
      expect(error()).not.toBe('');
      expect(error()).not.toBe(ATTEMPT_STRINGS.neverPlaced);
      refuseRepeats = null;
      refuseQuestions = null;
      late!();
      localStorage.setItem('org-token', 'tok-1');
      await load();
      await press();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
      expect(ended).toEqual([key]);
    });

  it.each([400, 402, 403, 404, 409, 410, 413, 422])('a repeat refused with %i, the first one paid: the question finds it and its console opens', async (status) => {
    await lost();
    refuseRepeats = status;
    unseen = true;
    await press();
    expect(sent.at(-1)).toMatchObject({ key: sent[0].key, body: { asks_only: true } });
    expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
    expect(unansweredCheckout('user-1')).toBeNull();
    expect(orders).toHaveLength(1);
  });

  describe('BSS-635: an order is taken only at the total the page showed', () => {
    const total = () => document.querySelector('[data-testid="checkout-total"]')?.textContent?.trim();
    const changed = (from: string, to: string) =>
      `The total of this order changed from OMR ${from} to OMR ${to}. The order was not placed and nothing was paid. Press again if you want to order at the new total.`;

    it('no change: one press, one order at that total', async () => {
      balance = 20_000;
      await load();
      expect(total()).toBe('OMR 4.490');
      await press();
      expect(sent.map((s) => s.body.expected_total_baisa)).toEqual([4_490]);
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - 4_490);
    });

    it.each([['dearer', 5_250, '5.250'], ['cheaper', 3_000, '3.000']])('the price changes (%s) between the page and the order: nothing charged, the new total, ordered after a second yes', async (_name, now, shown) => {
      balance = 20_000;
      await load();
      expect(button()?.textContent?.trim()).toBe('Launch my Organization');
      otherTab = () => { price = now; }; // after the press priced the cart again: only the refusal names it
      await press();
      expect(orders).toHaveLength(0);
      expect(starts).toHaveLength(0);
      expect(balance).toBe(20_000);
      expect(total()).toBe(`OMR ${shown}`);
      expect(error()).toBe(changed('4.490', shown));
      expect(document.querySelector('[role="alert"]')?.textContent).toBe(changed('4.490', shown));
      expect(button()?.textContent?.trim()).toBe(`Launch my Organization · OMR ${shown}`);
      expect(panel()).toBeNull();

      await press();
      expect(sent.map((s) => s.body.expected_total_baisa)).toEqual([4_490, now]);
      expect(sent[1].key).not.toBe(sent[0].key);
      expect(orders).toHaveLength(1);
      expect(orgs).toHaveLength(1);
      expect(balance).toBe(20_000 - now);
    });

    it('the credit does not reach the new total: the page says so and does not order', async () => {
      balance = 5_000;
      await load();
      price = 6_000;
      await press();
      expect(total()).toBe('OMR 6.000');
      expect(button()?.disabled).toBe(true);
      expect(orders).toHaveLength(0);
      expect(balance).toBe(5_000);
    });

    it('a paid order whose answer was lost is found again after the price changed', async () => {
      await lost();
      price = 5_250;
      await load();
      await press();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
      expect(error()).toBe('');
    });

    it('an order kept without a total and never placed ends as not placed; the next one names its total', async () => {
      balance = 20_000;
      const org = server('/api/tenant/orgs', 'POST', { slug: 'demo-co' }, null).body as { id: string };
      keepCheckoutAttempt('user-1', { plan_id: 'm', apps: ['1'], addons: [], package_sku: 'plan.m', tenant_id: org.id }, { id: org.id, slug: 'demo-co' });
      await load();
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.neverPlaced);
      expect(orders).toHaveLength(0);
      await press();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
    });

    describe('beside an order of the same purchase', () => {
      async function orderedOnce() {
        balance = 30_000;
        await load();
        await press();
        expect(orders).toHaveLength(1);
        localStorage.setItem('org-cart', JSON.stringify({ ...CART, subdomain: 'demo-two' }));
        await load();
      }

      it('its Organization is gone and the order goes on by itself: only at the total he pressed at', async () => {
        await orderedOnce();
        orgs[0].status = 'deleted';
        unheard.add('tenant-1');
        price = 5_250; // after the page was priced, before the press
        await press();
        expect(orders).toHaveLength(1);
        expect(sent.at(-1)!.body.expected_total_baisa).toBe(4_490);
        expect(total()).toBe('OMR 5.250');
        expect(error()).toBe(changed('4.490', '5.250'));
        await press();
        expect(orders).toHaveLength(2);
        expect(balance).toBe(30_000 - 4_490 - 5_250);
      });

      it('"Order one more" at a changed total: the offer of one more stands at the new total', async () => {
        await orderedOnce();
        await press();
        const more = () => Array.from(document.querySelectorAll('button')).find((b) => b.textContent?.includes(ATTEMPT_STRINGS.orderOneMore));
        expect(more()?.textContent).toContain('OMR 4.490');
        price = 5_250;
        more()!.click();
        await settle();
        expect(orders).toHaveLength(1);
        expect(more()?.textContent).toContain('OMR 5.250');
        more()!.click();
        await settle();
        expect(orders).toHaveLength(2);
        expect(orgs).toHaveLength(2);
        expect(balance).toBe(30_000 - 4_490 - 5_250);
      });
    });
  });

  describe('BSS-640: the price has a currency, a grow order an offer version, and a refusal one standing place', () => {
    const total = () => document.querySelector('[data-testid="checkout-total"]')?.textContent?.trim();
    const growCart = () => localStorage.setItem('org-cart', JSON.stringify({ ...CART, overageMode: 'grow' }));
    const cannotPay = (offered: string, kept: string) =>
      `This offer is priced in ${offered}, but your credit is kept in ${kept}. Credit can only pay for an offer in its own currency, so this order cannot be paid from your credit. No order was placed and nothing was taken from your credit.`;
    const noGrowth = 'This offer is priced in USD, but usage beyond the package is paid from credit in OMR. Please order the package without growth. No order was placed and nothing was taken from your credit.';
    // No button that orders. A voucher in the currency of the offer would bring
    // it back, so its field stays; it does not help a grow order.
    const nothingPays = (voucherHelps = true) => {
      const labels = Array.from(document.querySelectorAll('button')).map((b) => b.textContent ?? '');
      expect(labels.filter((l) => /Purchase|Launch my Organization|Order one more|Checking|Pricing/.test(l))).toEqual([]);
      expect(field() !== null).toBe(voucherHelps);
    };

    it('the same number in another currency: nothing charged, the page names both currencies, and offers no second yes', async () => {
      balance = 20_000;
      await load();
      const place = document.querySelector('[role="alert"]');
      otherTab = () => { currency = 'USD'; };
      await press();
      expect(sent[0].body).toMatchObject({ expected_total_baisa: 4_490, expected_currency: 'OMR' });
      expect(orders).toHaveLength(0);
      expect(balance).toBe(20_000);
      expect(place?.textContent).toBe(cannotPay('USD', 'OMR'));
      expect(total()).toBe('USD 4.490');
      expect(document.querySelector('[data-testid="checkout-plan-amount"]')?.textContent).toBe('USD 4.490');
      nothingPays();
      expect(sent).toHaveLength(1);
    });

    it.each([['the balance would cover the number', 20_000], ['it would not', 1_000]])('opened with an offer in another currency (%s): said in the standing place, nothing on the page pays', async (_name, credit) => {
      balance = credit;
      currency = 'USD';
      await load();
      expect(document.querySelectorAll('[role="alert"]')).toHaveLength(1);
      expect(error()).toBe(cannotPay('USD', 'OMR'));
      expect(total()).toBe('USD 4.490');
      nothingPays();
      expect(document.querySelector('[data-testid="checkout-other-credit"]')?.textContent).toBe(`Credit in OMR, not for this offer OMR ${(credit / 1000).toFixed(3)}`);
      expect(document.body.textContent).toContain('A voucher for the missing USD 4.490 is needed');
      expect(document.body.textContent).not.toMatch(/Credit available|Due now|Still missing|Credit covers/);
      expect(orgs).toHaveLength(0);
      expect(sent).toHaveLength(0);
    });

    it('billing says that the credit is in another currency than the page takes it for: the page follows billing', async () => {
      balance = 20_000;
      await load();
      creditCurrency = 'USD';
      await press();
      expect(error()).toBe(cannotPay('OMR', 'USD'));
      expect(orders).toHaveLength(0);
      nothingPays();
    });

    it('an order that costs nothing needs no credit: it is placed whatever its currency; in grow mode its usage would need it', async () => {
      balance = 20_000;
      currency = 'USD';
      price = 0;
      growCart();
      await load();
      expect(error()).toBe(noGrowth);
      nothingPays(false);
      localStorage.setItem('org-cart', JSON.stringify(CART));
      await load();
      expect(error()).toBe('');
      await press();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000);
    });

    it('an earlier order of the same purchase, and the offer is in another currency by now: it opens, one more is not offered', async () => {
      balance = 20_000;
      await load();
      await press();
      localStorage.setItem('org-cart', JSON.stringify({ ...CART, subdomain: 'demo-two' }));
      await load();
      await press();
      const labelled = (label: string) => Array.from(document.querySelectorAll('button')).find((b) => b.textContent?.includes(label));
      expect(labelled(ATTEMPT_STRINGS.openOrdered)).toBeDefined();
      currency = 'USD';
      labelled(ATTEMPT_STRINGS.orderOneMore)!.click();
      await settle();
      expect(error()).toBe(cannotPay('USD', 'OMR'));
      expect(labelled(ATTEMPT_STRINGS.openOrdered)).toBeDefined();
      nothingPays();
      expect(orders).toHaveLength(1);
    });

    it('an order without an answer can still be asked for when the offer is in another currency by now', async () => {
      await lost();
      currency = 'USD';
      await load();
      expect(error()).toBe('');
      await press();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
    });

    it('a grow order sends the offer version; usage at another price is asked again with the prices it is billed at', async () => {
      growCart();
      balance = 20_000;
      await load();
      otherTab = () => { offer = { version: 8, vcpu: '2.500' }; };
      await press();
      expect(sent[0].body).toMatchObject({ overage_mode: 'grow', expected_offer_version: 7 });
      expect(orders).toHaveLength(0);
      expect(error()).toBe('The offer changed since you opened this page. The total of this order is still OMR 4.490. The order was not placed and nothing was paid. Press again if you want to order. Usage above your package now costs, per month: OMR 2.500 per vCPU.');
      await press();
      expect(sent[1].body.expected_offer_version).toBe(8);
      expect(orders).toHaveLength(1);
    });

    it('the place of a refusal stands empty before the press; only its text changes, and it empties for the next order', async () => {
      balance = 20_000;
      await load();
      const place = document.querySelector('[data-testid="checkout-error"]')!;
      expect(place.getAttribute('role')).toBe('alert');
      expect(place.textContent).toBe('');
      otherTab = () => { price = 5_250; };
      await press();
      expect(document.querySelectorAll('[role="alert"]')).toHaveLength(1);
      expect(document.querySelector('[role="alert"]')).toBe(place);
      expect(place.textContent).toContain('OMR 5.250');
      let release = () => {};
      holdCheckout = new Promise((r) => { release = r; });
      await press();
      expect(place.isConnected).toBe(true);
      expect(place.textContent).toBe('');
      release();
      await settle();
      expect(orders).toHaveLength(1);
    });
  });

  describe('the offer changed while the order is on its way', () => {
    async function refusedForTheOffer() {
      balance = 50_000;
      stall = true;
      await load();
      await press();
      plansOffered = ['s', 'l', 'xl'];
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.neverPlaced);
      expect(panel()).toBeNull();
    }
    async function orderTheNewOffer() {
      localStorage.setItem('org-cart', JSON.stringify({ ...CART, plan: 'l', planName: 'L', packageSku: 'plan.l' }));
      await load();
      await press();
    }

    it('the first one lands after the refusal: one order, one debit', async () => {
      await refusedForTheOffer();
      late!();
      await orderTheNewOffer();
      expect(orders).toHaveLength(1);
      expect(JSON.parse(orders[0].body).plan_id).toBe('l');
      expect(balance).toBe(50_000 - TOTAL);
    });

    it('the first one lands after the new order: one order, one debit', async () => {
      await refusedForTheOffer();
      await orderTheNewOffer();
      late!();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(50_000 - TOTAL);
    });

    it('the first one never lands: the customer orders the new offer, one debit', async () => {
      await refusedForTheOffer();
      expect(sent.at(-1)!.body.asks_only).toBe(true);
      await orderTheNewOffer();
      expect(orders).toHaveLength(1);
      expect(JSON.parse(orders[0].body).plan_id).toBe('l');
      expect(balance).toBe(50_000 - TOTAL);
    });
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

  // Billing answers these, or something before it does, without a look at the
  // key: a second copy of a paid request can get one.
  it.each([401, 403, 404, 410, 413, 429])('a first sending answered %i, but paid: it stays kept, and the next press finds it', async (status) => {
    balance = 20_000;
    hideAnswer = status;
    await load();
    await press();
    expect(orders).toHaveLength(1);
    expect.soft(panel()).not.toBeNull();
    await load();
    await press();
    expect(orders).toHaveLength(1);
    expect(balance).toBe(20_000 - TOTAL);
    expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
  });

  it.each([403, 429])('a first sending answered %i and not paid: asked, then ordered once', async (status) => {
    balance = 20_000;
    refuseNext = status;
    await load();
    await press();
    expect(orders).toHaveLength(0);
    await press();
    expect(orders).toHaveLength(1);
    expect(balance).toBe(20_000 - TOTAL);
  });

  // Billing started the Organization with the order. A start with the apps of
  // the old order would fail for one that the customer has removed since.
  it('a repeat of a paid order starts nothing again', async () => {
    await lost();
    orgs[0].status = 'active';
    serverNow = 60 * 24;
    await load();
    await press();
    expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
    expect(orders).toHaveLength(1);
    expect(starts).toEqual([]);
  });

  describe('the same purchase from somewhere else', () => {
    // What the other tab or device does, by itself: its own Organization, its own key.
    const orderElsewhere = (slug: string) => {
      const org = server('/api/tenant/orgs', 'POST', { slug }, null).body as { id: string };
      const purchase = { plan_id: 'm', apps: ['1'], addons: [], package_sku: 'plan.m', tenant_id: org.id, expected_total_baisa: price, expected_currency: currency };
      const kept = keepCheckoutAttempt('user-1', purchase, { id: org.id, slug });
      answers.set(kept.key, [server('/api/billing/checkout', 'POST', purchase, kept.key)]);
      endCheckoutAttempt('user-1', kept.key);
      return org.id;
    };
    // The browser that paid is gone, or its storage was cleared.
    const anotherDevice = async (cart = {}) => {
      localStorage.clear();
      localStorage.setItem('org-token', 'tok-2');
      localStorage.setItem('org-cart', JSON.stringify({ ...CART, ...cart }));
      await load();
    };
    const ordered = () => document.querySelector('[data-testid="checkout-ordered"]');
    const click = async (label: string) => {
      const b = Array.from(document.querySelectorAll('button')).find((e) => e.textContent?.includes(label))!;
      expect(b.disabled).toBe(false);
      b.click();
      await settle();
    };
    const paidOnce = () => {
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
    };

    it.each(['demo-co', 'another-name'])('BSS-621: two tabs order at the same time (the other one as %s): one order, one debit', async (slug) => {
      balance = 20_000;
      await load();
      let theirs = '';
      otherTab = () => { theirs = orderElsewhere(slug); };
      await press();
      expect(theirs).not.toBe('');
      paidOnce();
      expect(ordered()?.textContent).toContain(slug);
      await click(ATTEMPT_STRINGS.openOrdered);
      expect(localStorage.getItem('org-active-org')).toBe(theirs);
      paidOnce();
    });

    it('the other tab paid between the question and the creation: one Organization, one order', async () => {
      balance = 20_000;
      await load();
      const push = questions.push.bind(questions);
      questions.push = (q) => { const n = push(q); if (n === 1) queueMicrotask(() => orderElsewhere('demo-co')); return n; };
      await press();
      expect(ordered()?.textContent).toContain('demo-co');
      expect(questions).toHaveLength(2);
      expect(orgs).toHaveLength(1);
      paidOnce();
    });

    it.each([['the same name', {}], ['another name', { subdomain: 'demo-two' }]])('a second device or a cleared storage, %s: one Organization, one order', async (_name, cart) => {
      balance = 20_000;
      await load();
      await press();
      await anotherDevice(cart);
      await press();
      expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.orderedTitle);
      expect(orgs).toHaveLength(1);
      paidOnce();
      await click(ATTEMPT_STRINGS.openOrdered);
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
    });

    it('the answer was lost and the storage cleared: one Organization, one order', async () => {
      await lost();
      await anotherDevice();
      await press();
      expect(ordered()).not.toBeNull();
      expect(orgs).toHaveLength(1);
      paidOnce();
    });

    // A second Organization stands under a name of its own: an address is
    // ordered as it stands on the page or not at all, never with a number added.
    it('the customer wants one more: a second Organization, a second order', async () => {
      balance = 20_000;
      await load();
      await press();
      await anotherDevice({ subdomain: 'demo-two' });
      await press();
      await click(ATTEMPT_STRINGS.orderOneMore);
      expect(orders.map((o) => o.tenant)).toEqual(['tenant-1', 'tenant-2']);
      expect(orgs.map((o) => o.slug)).toEqual(['demo-co', 'demo-two']);
      expect(balance).toBe(20_000 - 2 * TOTAL);
      expect(localStorage.getItem('org-active-org')).toBe('tenant-2');
    });

    it('another purchase is not the same one: it is ordered without a question to the customer', async () => {
      balance = 20_000;
      await load();
      await press();
      await anotherDevice({ apps: ['1', '2'], subdomain: 'demo-two' });
      await press();
      expect(orders).toHaveLength(2);
    });

    it.each([['knows it', false], ['has not heard of it', true]])('the Organization of the earlier order is gone, billing %s: the new one is ordered at once', async (_name, late) => {
      balance = 20_000;
      await load();
      await press();
      orgs[0].status = 'deleted';
      if (late) unheard.add('tenant-1');
      await anotherDevice({ subdomain: 'demo-two' });
      await press();
      expect(ordered()).toBeNull();
      expect(orders).toHaveLength(2);
      expect(sent.at(-1)!.body.besides_order).toBe(late ? 'order-1' : undefined);
    });

    it.each([['knows it', false], ['has not heard of it', true]])('the newest of two Organizations is gone, billing %s: the older one is shown, nothing is paid', async (_name, late) => {
      balance = 20_000;
      await load();
      await press();
      await anotherDevice({ subdomain: 'demo-two' });
      await press();
      await click(ATTEMPT_STRINGS.orderOneMore);
      expect(orders).toHaveLength(2);
      orgs[1].status = 'deleted';
      if (late) unheard.add('tenant-2');
      await anotherDevice({ subdomain: 'demo-three' });
      await press();
      expect(ordered()?.textContent).toContain(orgs[0].slug);
      expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.orderedDetail);
      expect(orders).toHaveLength(2);
      expect(orgs).toHaveLength(2);
      expect(balance).toBe(20_000 - 2 * TOTAL);
      // One more beside it is still his to order.
      await click(ATTEMPT_STRINGS.orderOneMore);
      expect(ordered()).toBeNull();
      expect(orders.map((o) => o.tenant)).toEqual(['tenant-1', 'tenant-2', 'tenant-3']);
    });

    it('BSS-630: the Organization was restored but is not in his list: nothing is paid until he orders one more', async () => {
      balance = 20_000;
      await load();
      await press();
      unlisted.add('tenant-1');
      await anotherDevice({ subdomain: 'demo-two' });
      await press();
      paidOnce();
      expect(orgs).toHaveLength(1);
      expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.orderedTitle);
      expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.orderedUnlistedDetail);
      expect(ordered()?.textContent).not.toContain('Organization:');
      expect(document.body.textContent).not.toContain(ATTEMPT_STRINGS.openOrdered);
      await click(ATTEMPT_STRINGS.orderOneMore);
      expect(orders.map((o) => o.tenant)).toEqual(['tenant-1', 'tenant-2']);
      expect(sent.at(-1)!.body.besides_order).toBe('order-1');
    });

    it('BSS-630: the newest of two Organizations is gone and the older one is restored but not in his list: nothing is paid', async () => {
      balance = 20_000;
      await load();
      await press();
      await anotherDevice({ subdomain: 'demo-two' });
      await press();
      await click(ATTEMPT_STRINGS.orderOneMore);
      expect(orders).toHaveLength(2);
      orgs[1].status = 'deleted';
      unheard.add('tenant-2');
      unlisted.add('tenant-1');
      await anotherDevice({ subdomain: 'demo-three' });
      await press();
      expect(orders).toHaveLength(2);
      expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.orderedUnlistedDetail);
    });

    it.each([['other apps', { apps: ['1', '2'] }], ['the same apps', {}]])('the same Organization with %s: the page says that it was ordered before', async (_name, cart) => {
      balance = 20_000;
      await load();
      await press();
      // The browser still knows the Organization of this address.
      localStorage.setItem('org-cart', JSON.stringify({ ...CART, ...cart }));
      const known = Object.keys(localStorage).filter((k) => localStorage.getItem(k) === 'tenant-1' && k !== 'org-active-org');
      expect(known).toHaveLength(1);
      await load();
      await press();
      expect(ordered()?.textContent).toContain('demo-co');
      expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.organizationOrderedTitle);
      expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.organizationOrderedDetail);
      expect(ordered()?.textContent).not.toContain('same apps');
      paidOnce();
    });

    it('the earlier order is found and the Organizations cannot be read: nothing is ordered', async () => {
      balance = 20_000;
      await load();
      await press();
      await anotherDevice();
      orgsFailOnce = true;
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.orgsUnread);
      paidOnce();
    });

    it('the question gets no answer: nothing is created or sent', async () => {
      balance = 20_000;
      await load();
      refuseLookup = 503;
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.ordersUnread);
      expect(orgs).toEqual([]);
      expect(sent).toEqual([]);
      refuseLookup = null;
      await press();
      paidOnce();
    });

    // The browser made this Organization earlier and nobody paid for it yet.
    function knownOrganization() {
      orgs.push({
        id: 'tenant-1', slug: 'demo-co', status: 'pending_payment', owner_id: 'user-1', parent_domain: CART.tld,
      });
      created = 1;
      localStorage.setItem(tenantCacheKey('user-1', 'm', 'demo-co'), 'tenant-1');
    }

    it.each([['no Organization yet', false], ['an Organization the browser knows', true]])('a billing that cannot recognise a repeat, %s: nothing is ordered, also when it is pressed again', async (_name, known) => {
      oldBilling = true;
      balance = 20_000;
      if (known) knownOrganization();
      loseCheckoutAnswer = true;
      await load();
      await press();
      loseCheckoutAnswer = false;
      await press();
      expect(orders).toEqual([]);
      expect(balance).toBe(20_000);
      expect(sent).toEqual([]);
      expect(orgs).toHaveLength(known ? 1 : 0);
      expect(panel()).toBeNull();
      expect(error()).not.toBe('');
      // Billing is the new release now: the same press orders, once.
      oldBilling = false;
      await press();
      paidOnce();
      expect(orgs).toHaveLength(1);
    });

    it('BSS-621: paid, the answer lost, asked for while a billing answers that cannot recognise a repeat: one order, one debit', async () => {
      await lost();
      oldBilling = true;
      await press();
      paidOnce();
      await press();
      await load();
      await press();
      paidOnce();
      expect(error()).toBe(ATTEMPT_STRINGS.stillNoAnswer);
      expect(panel()).not.toBeNull();
      // The order stayed kept, so the billing that knows it answers for it.
      oldBilling = false;
      await press();
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      expect(unansweredCheckout('user-1')).toBeNull();
      paidOnce();
    });

    it('BSS-621: the question says that the kept order was paid: it opens, and nothing is sent again', async () => {
      await lost();
      const push = questions.push.bind(questions);
      // Whatever comes after the question reaches a billing that cannot recognise a repeat.
      questions.push = (q) => { const n = push(q); queueMicrotask(() => { oldBilling = true; }); return n; };
      await press();
      paidOnce();
      expect(sent).toHaveLength(1);
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      expect(unansweredCheckout('user-1')).toBeNull();
    });

    it.each([400, 403, 404])('the question before a repeat is refused with %i: only the question about the key follows, and it finds the order', async (status) => {
      await lost();
      refuseLookup = status;
      await press();
      expect(sent).toHaveLength(2);
      expect(sent[1]).toMatchObject({ key: sent[0].key, body: { asks_only: true } });
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      paidOnce();
    });

    it('a kept order that was not placed, and the same purchase paid for another Organization: it is not sent again', async () => {
      balance = 20_000;
      refuseNext = 503;
      await load();
      await press();
      const [{ key }] = sent;
      const org = server('/api/tenant/orgs', 'POST', { slug: 'another-name' }, null).body as { id: string };
      server('/api/billing/checkout', 'POST', { ...sent[0].body, tenant_id: org.id }, 'the-key-of-another-device');
      await press();
      expect(sent.at(-1)).toMatchObject({ key, body: { asks_only: true } });
      expect(sent).toHaveLength(3);
      expect(error()).toBe(ATTEMPT_STRINGS.neverPlaced);
      paidOnce();
    });

    it('the question before a repeat gets no answer: the order is not sent again and stays kept', async () => {
      await lost();
      refuseLookup = 503;
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.stillNoAnswer);
      expect(sent).toHaveLength(1);
      expect(unansweredCheckout('user-1')).not.toBeNull();
      refuseLookup = null;
      await press();
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      paidOnce();
    });

    it('a voucher order that was signed out of, asked for while a billing answers that cannot recognise a repeat: nothing is paid', async () => {
      vouchers.GIFT = { omr: 20, left: 5 };
      await load();
      await type('GIFT');
      loseCheckoutAnswer = true;
      await press();
      loseCheckoutAnswer = false;
      await logout();
      localStorage.setItem('org-token', 'tok-1');
      localStorage.setItem('org-cart', JSON.stringify(CART));
      await load();
      oldBilling = true;
      await press();
      paidOnce();
      expect(unansweredCheckout('user-1')).not.toBeNull();
      oldBilling = false;
      await press();
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      paidOnce();
    });

    it('the question gets no answer and the browser knows the Organization: nothing is sent', async () => {
      balance = 20_000;
      knownOrganization();
      refuseLookup = 503;
      await load();
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.ordersUnread);
      expect(sent).toEqual([]);
      refuseLookup = null;
      await press();
      expect(orders.map((o) => o.tenant)).toEqual(['tenant-1']);
      paidOnce();
    });

    it('a kept order whose Organization was ordered elsewhere meanwhile: it opens, one order', async () => {
      balance = 20_000;
      stall = true;
      await load();
      await press();
      expect(panel()).not.toBeNull();
      const body = { ...sent[0]?.body, plan_id: 'm', apps: ['1'], addons: [], package_sku: 'plan.m', tenant_id: 'tenant-1' };
      server('/api/billing/checkout', 'POST', body, 'the-key-of-another-device');
      await press();
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      paidOnce();
    });

    it('a kept order whose Organization a colleague ordered meanwhile: it opens, and the voucher that was not spent stays', async () => {
      vouchers.ONCE = { omr: 20, left: 1 };
      localStorage.setItem('org-pending-voucher', 'ONCE');
      stall = true;
      await load();
      await press();
      expect(unansweredCheckout('user-1')?.purchase.promo_code).toBe('ONCE');
      orders.push({ id: 'order-c', key: 'c', tenant: 'tenant-1', body: '{}', at: 0, by: 'user-2' });
      await press();
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      expect(orders).toHaveLength(1);
      expect(vouchers.ONCE.left).toBe(1);
      expect(localStorage.getItem('org-pending-voucher')).toBe('ONCE');
    });

    describe('BSS-626: the second member types the name of a colleague\'s Organization', () => {
      const colleagues = (status: string, slug = 'demo-co') => {
        orgs.push({ id: 'tenant-c', slug, status, owner_id: 'user-2' });
        if (status === 'pending_payment') return;
        const body = { plan_id: 'm', apps: ['1'], addons: [], package_sku: 'plan.m', tenant_id: 'tenant-c' };
        orders.push({ id: 'order-c', key: 'c', tenant: 'tenant-c', body: JSON.stringify(body), at: 0, by: 'user-2' });
      };
      const own = () => orders.filter((o) => !o.by);
      const nothingDone = () => {
        expect(orgs.map((o) => o.id)).not.toContain('tenant-1');
        expect(own()).toEqual([]);
        expect(sent).toEqual([]);
        expect(balance).toBe(20_000);
      };
      const oneOwn = (slug: string) => {
        expect(own()).toHaveLength(1);
        expect(orgs.find((o) => o.id === own()[0].tenant)?.slug).toBe(slug);
        expect(balance).toBe(20_000 - TOTAL);
        expect(localStorage.getItem('org-active-org')).toBe(own()[0].tenant);
      };
      beforeEach(() => { balance = 20_000; });

      it.each([['the same apps', ['1']], ['other apps', ['1', '2']]])('it is paid, his cart has %s: he sees it and opens it, nothing is ordered', async (_name, apps) => {
        colleagues('active');
        localStorage.setItem('org-cart', JSON.stringify({ ...CART, apps }));
        await load();
        await press();
        nothingDone();
        expect(ordered()?.textContent).toContain('demo-co');
        expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.organizationOrderedTitle);
        expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.organizationOrderedDetail);
        await click(ATTEMPT_STRINGS.openOrdered);
        expect(localStorage.getItem('org-active-org')).toBe('tenant-c');
        nothingDone();
      });

      it('it is not paid yet: he sees that, and there is nothing to open', async () => {
        colleagues('pending_payment');
        await load();
        await press();
        nothingDone();
        expect(ordered()?.textContent).toContain('demo-co');
        expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.organizationUnpaidTitle);
        expect(ordered()?.textContent).toContain(ATTEMPT_STRINGS.organizationUnpaidDetail);
        expect(document.body.textContent).not.toContain(ATTEMPT_STRINGS.openOrdered);
      });

      const checked = async () => { vi.advanceTimersByTime(500); await settle(); };
      const labelled = (label: string) => Array.from(document.querySelectorAll('button')).find((b) => b.textContent?.includes(label));

      it.each(['active', 'pending_payment'])('the name check answered first (%s): the page says taken, he still sees the Organization, and no second one goes under its name', async (status) => {
        colleagues(status);
        await load();
        await checked();
        expect(document.body.textContent).toContain('demo-co.example.com is already taken');
        await press();
        nothingDone();
        expect(ordered()?.textContent).toContain('demo-co');
        expect(labelled(ATTEMPT_STRINGS.orderOneMore)?.disabled).toBe(true);
      });

      it.each(['active', 'pending_payment'])('he wants one more beside it (%s): nothing under its name or a number, one order under a name he chooses', async (status) => {
        colleagues(status);
        localStorage.setItem('org-cart', JSON.stringify({ ...CART, subdomain: '' })); // the name is typed on this page
        await load();
        await press();
        await click(ATTEMPT_STRINGS.orderOneMore);
        nothingDone();
        expect(ordered()?.textContent).toContain('demo-co');
        const name = document.querySelector('input[placeholder="my-company"]') as HTMLInputElement;
        name.value = 'demo-two';
        name.dispatchEvent(new Event('input', { bubbles: true }));
        await settle();
        await checked();
        await click(ATTEMPT_STRINGS.orderOneMore);
        expect(ordered()).toBeNull();
        expect(orgs.map((o) => o.slug)).toEqual(['demo-co', 'demo-two']);
        oneOwn('demo-two');
      });

      it('he ordered the same before and types the colleague\'s name: he sees both, and pays for neither', async () => {
        balance = 20_000 + TOTAL;
        orderElsewhere('mine');
        colleagues('active');
        await load();
        await press();
        expect(ordered()?.textContent).toContain('mine');
        await click(ATTEMPT_STRINGS.orderOneMore);
        expect(ordered()?.textContent).toContain('demo-co');
        await click(ATTEMPT_STRINGS.orderOneMore);
        expect(orgs.map((o) => o.slug)).toEqual(['mine', 'demo-co']);
        expect(own()).toHaveLength(1);
        expect(balance).toBe(20_000);
      });

      it('his Organizations cannot be read: nothing is created, and the next press shows it', async () => {
        colleagues('active');
        await load();
        orgsFailOnce = true;
        await press();
        expect(error()).toBe(ATTEMPT_STRINGS.orgsUnread);
        nothingDone();
        await press();
        expect(ordered()?.textContent).toContain('demo-co');
        nothingDone();
      });

      it('the name is a stranger\'s: it is taken, and the page does not tell whose it is', async () => {
        orgs.push({ id: 'tenant-s', slug: 'demo-co', status: 'active', owner_id: 'user-3', stranger: true });
        await load();
        await press();
        expect(ordered()).toBeNull();
        expect(error()).toBe('demo-co.example.com is already taken. Please choose another name.');
        nothingDone();
      });

      it('the colleague\'s Organization was deleted: it is not shown', async () => {
        colleagues('deleted');
        await load();
        await press();
        expect(ordered()).toBeNull();
        expect(error()).toBe('demo-co.example.com is already taken. Please choose another name.');
        nothingDone();
      });
    });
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
    const kept = keepCheckoutAttempt('user-1', { plan_id: 'm', apps: ['1'], addons: [], package_sku: 'plan.m', tenant_id: 'tenant-1', expected_total_baisa: TOTAL, expected_currency: 'OMR' },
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

  // What billing answers when the key HAS paid an order whose content reads
  // different now (a release of billing that reads one more field).
  it('a repeat answered "this key is used" was paid: its console opens, nothing says otherwise', async () => {
    await lost();
    reused = true;
    await press();
    expect(error()).toBe('');
    expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
    expect(unansweredCheckout('user-1')).toBeNull();
    expect(orders).toHaveLength(1);
  });

  it.each(['{}', 'null', '{"paid_by_credit":false}', '<html>sign in</html>'])('a repeat answered 200 with %s is no answer: the order stays kept', async (text) => {
    await lost();
    raw200 = text;
    unseen = true;
    await press();
    expect(error()).toBe(ATTEMPT_STRINGS.stillNoAnswer);
    await load();
    await press();
    expect(orders).toHaveLength(1);
    expect(unansweredCheckout('user-1')).toBeNull();
  });

  describe('asked again however late, and whatever the clock of the browser says', () => {
    const HOUR = 3600e3;
    it.each([
      // browser clock when sent, browser clock and hours at billing when asked
      ['a day and more later', 0, 25 * HOUR, 25],
      ['half a year later', 0, 4380 * HOUR, 4380],
      ['the clock was ten days ahead when it was sent', 240 * HOUR, 25 * HOUR, 25],
      ['the clock jumped two days ahead after it was sent', 0, 48 * HOUR, 0],
    ])('%s: one order', async (_name, clockSent, clockAsked, hours) => {
      const real = Date.now();
      const clock = vi.spyOn(Date, 'now').mockReturnValue(real + clockSent);
      await lost(); // paid; its Organization still waits for the start
      clock.mockReturnValue(real + clockAsked);
      serverNow = hours;
      unseen = true;
      await load();
      await press();
      expect(sent[1]).toEqual(sent[0]);
      expect(orders).toHaveLength(1);
      expect(unansweredCheckout('user-1')).toBeNull();
    });
  });

  it('the late answer of one order does not forget the unanswered order of another tab', async () => {
    balance = 20_000;
    let answer = () => {};
    holdCheckout = new Promise((r) => { answer = r; });
    await load();
    await press();
    // The other tab asked about this order, heard "paid", and ordered another one.
    const first = unansweredCheckout('user-1')!.key;
    answers.set(first, [{ status: 422, body: { code: 'idempotency-key-reused' } }]);
    endCheckoutAttempt('user-1', first);
    const other = keepCheckoutAttempt('user-1', { plan_id: 'l', apps: [], addons: [], package_sku: 'plan.l', tenant_id: 'tenant-2' },
      { id: 'tenant-2', slug: 'two' });
    answer();
    await settle();
    expect(unansweredCheckout('user-1')).toEqual(other);
  });

  it('the answer to the creation of the Organization is lost: one debit', async () => {
    balance = 20_000;
    loseCreateAnswer = true;
    await load();
    await press();
    expect(orders).toHaveLength(0);
    await press();
    expect(orders).toHaveLength(1);
  });

  it('the page says that a paid order starts by itself, also without a press', async () => {
    await lost();
    expect(panel()?.textContent).toContain('your Organization starts by itself, also if you never press');
  });

  describe('signed out with a voucher order that has no answer', () => {
    async function signedOutAndIn() {
      await load();
      await type('GIFT');
      await press();
      loseCheckoutAnswer = false;
      await logout();
      const left = Object.keys(localStorage).map((k) => k + '=' + localStorage.getItem(k)).join('\n');
      expect(left).not.toContain('GIFT');
      localStorage.setItem('org-token', 'tok-1');
      localStorage.setItem('org-cart', JSON.stringify(CART));
      await load();
      expect(panel()?.textContent).toContain(ATTEMPT_STRINGS.signedOut);
    }

    it('paid: the code has left the browser, and the next press opens the order instead of paying again', async () => {
      vouchers.GIFT = { omr: 20, left: 5 }; // what is left of it would pay three more
      loseCheckoutAnswer = true;
      await signedOutAndIn();
      await press();
      expect(sent[1].key).toBe(sent[0].key);
      expect(orders).toHaveLength(1);
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      expect(unansweredCheckout('user-1')).toBeNull();
    });

    it('never paid: the page says so, takes nothing from the balance, and the code is typed again', async () => {
      balance = 20_000; // would pay the order without the voucher
      vouchers.GIFT = { omr: 20, left: 5 };
      refuseNext = 503;
      await signedOutAndIn();
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.neverPlaced);
      expect(panel()).toBeNull();
      expect(orders).toHaveLength(0);
      await type('GIFT');
      await press();
      expect(orders).toMatchObject([{ promo: 'GIFT' }]);
    });
  });

  async function inAgain() {
    localStorage.setItem('org-token', 'tok-1');
    localStorage.setItem('org-refresh-token', 'ref-1');
    localStorage.setItem('org-cart', JSON.stringify(CART));
    await load();
  }
  const stored = () => Object.keys(localStorage).map((k) => k + '=' + localStorage.getItem(k)).join('\n');

  // The first request has not reached billing when the customer asks for it.
  describe('a voucher order still on its way, signed out and in, asked for', () => {
    async function askedWhileOnItsWay() {
      vouchers.GIFT = { omr: 20, left: 5 };
      stall = true;
      await load();
      await type('GIFT');
      await press();
      expect(orders).toHaveLength(0);
      await logout();
      await inAgain();
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.neverPlaced);
      expect(panel()).toBeNull();
    }

    it('the first one arrives after the answer, pressed again: one order', async () => {
      await askedWhileOnItsWay();
      late!();
      await load();
      await type('GIFT');
      await press();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
    });

    it('a reload before and after the question, the first one arrives last: one order', async () => {
      vouchers.GIFT = { omr: 20, left: 5 };
      stall = true;
      await load();
      await type('GIFT');
      await press();
      await load();
      await logout();
      await inAgain();
      await load();
      await press();
      await load();
      await type('GIFT');
      await press();
      late!();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
    });

    it('the first one arrives before the question: its console opens', async () => {
      vouchers.GIFT = { omr: 20, left: 5 };
      stall = true;
      await load();
      await type('GIFT');
      await press();
      await logout();
      await inAgain();
      late!();
      await press();
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      expect(orders).toHaveLength(1);
    });

    it('the first one never arrives: the customer orders anew at once, one debit', async () => {
      await askedWhileOnItsWay();
      await type('GIFT');
      await press();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
    });
  });

  it('a question refused with anything but "not placed" is no answer: it stays kept', async () => {
    vouchers.GIFT = { omr: 20, left: 5 };
    stall = true;
    await load();
    await type('GIFT');
    await press();
    await logout();
    await inAgain();
    refuseNext = 400; // a billing that does not know the question
    await press();
    expect(error()).toBe(ATTEMPT_STRINGS.stillNoAnswer);
    expect(panel()).not.toBeNull();
  });

  describe('a repeat refused with 403', () => {
    it('the Organization is gone: the kept order ends and the customer orders anew', async () => {
      await lost();
      orgs = [];
      notOwner = true;
      await press();
      expect(panel()).toBeNull();
      expect(error()).toBe(ATTEMPT_STRINGS.organizationGone);
      notOwner = false;
      await press();
      expect(orders).toHaveLength(2);
      expect(sent.at(-1)!.key).not.toBe(sent[0].key);
    });

    it('the Organization is listed as deleted: the same', async () => {
      await lost();
      orgs[0].status = 'deleted';
      notOwner = true;
      await press();
      expect(panel()).toBeNull();
    });

    it('the Organization is gone and the question gets no answer: the order stays kept', async () => {
      await lost();
      orgs = [];
      notOwner = true;
      refuseQuestions = 0;
      unseen = true;
      await press();
      expect(panel()).not.toBeNull();
      expect(error()).toBe(ATTEMPT_STRINGS.stillNoAnswer);
      expect(unansweredCheckout('user-1')?.key).toBe(sent[0].key);
    });

    it('the Organization is gone and the first one is still on its way: it is refused when it lands', async () => {
      balance = 20_000;
      stall = true;
      await load();
      await press();
      orgs = [];
      notOwner = true;
      await press();
      expect(error()).toBe(ATTEMPT_STRINGS.organizationGone);
      notOwner = false;
      late!();
      await press();
      expect(orders).toHaveLength(1);
      expect(balance).toBe(20_000 - TOTAL);
    });

    it('paid, and the list cannot be read: the paid Organization opens', async () => {
      await lost();
      notOwner = true;
      orgsFailOnce = true;
      await press();
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
      expect(orders).toHaveLength(1);
    });
  });

  describe('the session expires with a voucher order that has no answer', () => {
    it.each([['its refresh is refused', true], ['it cannot be refreshed', false]])('%s: the code leaves the browser, one order', async (_name, refresh) => {
      vouchers.GIFT = { omr: 20, left: 5 };
      loseCheckoutAnswer = true;
      await load();
      await type('GIFT');
      await press();
      loseCheckoutAnswer = false;
      if (!refresh) localStorage.removeItem('org-refresh-token');
      sessionOver = true;
      await press();
      expect(stored()).not.toContain('GIFT');
      expect(panel()?.textContent).toContain(ATTEMPT_STRINGS.signedOut);
      sessionOver = false;
      await inAgain();
      await press();
      expect(sent.at(-1)!.body.promo_code).toBeUndefined();
      expect(orders).toHaveLength(1);
      expect(localStorage.getItem('org-active-org')).toBe('tenant-1');
    });
  });
});
