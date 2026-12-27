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
let orders: { id: string; key: string | null; tenant: string; promo?: string; body: string; at: number }[];
let balance: number;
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
let closed = new Set<string | null>(); // keys a question closed
let stall = false; // the next checkout is on its way for longer than the browser waits
let late: (() => unknown) | null = null; // ... and this lets it arrive
let notOwner = false;
let sessionOver = false;

function server(path: string, method: string, body: any, key: string | null): { status: number; body: unknown } {
  const ok = (b: unknown) => ({ status: 200, body: b });
  if (sessionOver) return { status: 401, body: { error: 'the session is over' } };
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
    if (notOwner) return { status: 403, body: { error: 'not your Organization' } };
    const notPlaced = { status: 409, body: { error: 'the order was not placed', code: 'order-not-placed' } };
    if (closed.has(key)) return notPlaced;
    const known = orders.find((o) => o.key === key && o.tenant === body.tenant_id && serverNow - o.at < 365 * 24);
    if (known && (reused || known.body !== JSON.stringify(body))) {
      return { status: 422, body: { error: 'this Idempotency-Key was already used for another order', code: 'idempotency-key-reused' } };
    }
    if (known) return ok({ paid_by_credit: true, order_id: known.id });
    if (body.asks_only) { closed.add(key); return notPlaced; }
    // overage_mode is capped when absent (checkOverage in core/services/billing).
    if (body.spend_limit_month && body.overage_mode !== 'grow') return { status: 400, body: { error: 'spend_limit_month applies only in grow mode' } };
    let b = balance;
    if (body.promo_code) {
      if (redeemed.has(body.promo_code)) return { status: 400, body: { error: 'invalid promo code: promo code already redeemed by this customer' } };
      b += vouchers[body.promo_code].omr * 1000;
    }
    if (b < TOTAL) return { status: 402, body: { error: 'insufficient-credit', missing_micro: (TOTAL - b) * 1000 } };
    if (body.promo_code) { redeemed.add(body.promo_code); vouchers[body.promo_code].left -= 1; }
    balance = b - TOTAL;
    orders.push({ id: `order-${orders.length + 1}`, key, tenant: body.tenant_id, promo: body.promo_code, body: JSON.stringify(body), at: serverNow });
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
  orgs = []; orders = []; balance = 0; vouchers = {}; redeemed = new Set();
  loseCheckoutAnswer = false; networkDown = false; orgsFailOnce = false; refuseNext = null; sent = [];
  closed = new Set(); stall = false; late = null; notOwner = false; sessionOver = false;
  serverNow = 0; raw200 = null; reused = false; loseCreateAnswer = false; holdCheckout = null;
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    if (networkDown) throw new TypeError('Failed to fetch');
    const path = new URL(input, 'https://x').pathname;
    if (path === '/api/billing/checkout' && raw200 !== null) {
      const text = raw200;
      raw200 = null;
      return new Response(text, { status: 200 });
    }
    const arrive = () => server(path, (init?.method ?? 'GET').toUpperCase(), init?.body ? JSON.parse(String(init.body)) : null,
      new Headers(init?.headers).get('Idempotency-Key'));
    if (path === '/api/billing/checkout' && stall) {
      stall = false;
      late = arrive;
      throw new TypeError('Failed to fetch');
    }
    const a = arrive();
    if (path === '/api/billing/checkout' && loseCheckoutAnswer) throw new TypeError('Failed to fetch');
    if (path === '/api/billing/checkout' && holdCheckout) await holdCheckout;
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

    it('the list cannot be read: nothing changes', async () => {
      await lost();
      orgs = [];
      notOwner = true;
      orgsFailOnce = true;
      await press();
      expect(panel()).not.toBeNull();
      expect(error()).toBe(ATTEMPT_STRINGS.stillNoAnswer);
      expect(unansweredCheckout('user-1')?.key).toBe(sent[0].key);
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
