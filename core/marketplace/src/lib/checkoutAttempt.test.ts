import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { alreadyOrdered, claimUnplaced, endCheckoutAttempt, forgetVoucherCodes, isOlderBilling, keepCheckoutAttempt, orderPayments, provesNoOrder, refusesRepeat, saysAlreadyPaid, saysNotPlaced, unansweredCheckout } from './checkoutAttempt';

const purchase = { plan_id: 'm', apps: ['1'], addons: [], package_sku: 'plan.m', tenant_id: 'org-a', promo_code: 'WELCOME-5' };
const tenant = { id: 'org-a', slug: 'demo-co' };

describe('the order that was sent and has no answer', () => {
  beforeEach(() => localStorage.clear());

  it('is kept whole, with its key, for the customer who sent it', () => {
    const attempt = keepCheckoutAttempt('u1', purchase, tenant);
    expect(attempt.key).toMatch(/^[0-9a-f]{32}$/);
    expect(unansweredCheckout('u1')).toEqual(attempt);
    expect(attempt.purchase).toEqual(purchase);
    expect(unansweredCheckout('u2')).toBeNull();
  });

  it('is gone once answered, and the next one has a new key', () => {
    const first = keepCheckoutAttempt('u1', purchase, tenant);
    endCheckoutAttempt('u1', first.key);
    expect(unansweredCheckout('u1')).toBeNull();
    expect(keepCheckoutAttempt('u1', purchase, tenant).key).not.toBe(first.key);
  });

  it.each(['{', 'null', '{}', '"x"'])('an unreadable entry (%s) is no order', (entry) => {
    localStorage.setItem('org-checkout-attempt:u1', entry);
    expect(unansweredCheckout('u1')).toBeNull();
  });

  it('is ended by its own answer only, not by the answer of another order', () => {
    const first = keepCheckoutAttempt('u1', purchase, tenant);
    const second = keepCheckoutAttempt('u1', purchase, tenant); // another tab
    endCheckoutAttempt('u1', first.key);
    expect(unansweredCheckout('u1')).toEqual(second);
  });

  it('leaves the browser at sign-out when it holds a voucher code; its key and Organization can still be asked for', () => {
    const attempt = keepCheckoutAttempt('u1', purchase, tenant);
    const plain = keepCheckoutAttempt('u2', { ...purchase, promo_code: undefined }, tenant);
    localStorage.setItem('org-checkout-attempt:u3', '{');
    localStorage.setItem('org-pending-voucher', 'WELCOME-5');
    forgetVoucherCodes();
    const left = unansweredCheckout('u1');
    expect(left).toMatchObject({ key: attempt.key, tenant, asksOnly: true });
    expect(left?.purchase).toEqual({ plan_id: '-', package_sku: '-', apps: [], addons: [], tenant_id: 'org-a', spend_limit_month: '0', asks_only: true });
    expect(unansweredCheckout('u2')).toEqual(JSON.parse(JSON.stringify(plain)));
    expect(localStorage.getItem('org-checkout-attempt:u3')).toBeNull();
    expect(localStorage.getItem('org-pending-voucher')).toBeNull();
  });

  it('leaves the voucher of another order where it is at sign-out', () => {
    localStorage.setItem('org-pending-voucher', 'OTHER');
    keepCheckoutAttempt('u1', purchase, tenant);
    forgetVoucherCodes();
    expect(localStorage.getItem('org-pending-voucher')).toBe('OTHER');
  });

  it.each([
    [422, '{"error":"x","code":"idempotency-key-reused"}', true],
    [422, '{"error":"the package is not on offer"}', false],
    [422, 'null', false], [422, '<html>', false], [500, '{"code":"idempotency-key-reused"}', false],
  ])('%i with %s says that the key has paid an order: %s', (status, body, paid) => {
    expect(saysAlreadyPaid({ status, body })).toBe(paid);
  });

  it.each([
    [409, '{"error":"x","code":"order-not-placed"}', true],
    [409, '{"error":"x"}', false], [409, '<html>', false], [400, '{"code":"order-not-placed"}', false],
  ])('%i with %s says that the key paid nothing and never will: %s', (status, body, notPlaced) => {
    expect(saysNotPlaced({ status, body })).toBe(notPlaced);
  });

  it.each([
    [409, '{"error":"x","code":"already-ordered","order_id":"o-1","tenant_id":"t-1"}', { orderId: 'o-1', tenantId: 't-1', olderTenantIds: [] }],
    [409, '{"code":"already-ordered","order_id":"o-3","tenant_id":"t-3","older":[{"order_id":"o-2","tenant_id":"t-2"},{"order_id":"o-1","tenant_id":"t-1"}]}',
      { orderId: 'o-3', tenantId: 't-3', olderTenantIds: ['t-2', 't-1'] }],
    [409, '{"error":"x","code":"order-not-placed"}', null], [409, '<html>', null], [409, undefined, null],
    [400, '{"code":"already-ordered","order_id":"o-1","tenant_id":"t-1"}', null],
  ])('%i with %s names the order of the same purchase: %j', (status, body, order) => {
    expect(alreadyOrdered({ status, body })).toEqual(order);
  });

  it.each([
    // status, ends a first sending, asks about a repeat
    [0, false, false], [400, true, true], [401, false, false], [402, true, true], [403, false, true], [404, false, true],
    [408, false, false], [409, true, true], [422, true, true], [429, false, false], [500, false, false], [502, false, false],
  ])('status %i: ends a first sending %s, asks about a repeat %s', (status, first, repeat) => {
    expect(provesNoOrder(status)).toBe(first);
    expect(refusesRepeat({ status, body: '{"error":"x"}' })).toBe(repeat);
  });

  it.each([
    [422, '{"error":"x","code":"idempotency-key-reused"}'], [409, '{"error":"x","code":"order-not-placed"}'],
  ])('%i with %s is the answer about the key: nothing is left to ask', (status, body) => {
    expect(refusesRepeat({ status, body })).toBe(false);
  });
});

describe('an older billing, which knows neither keys nor questions (BSS-627)', () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => vi.restoreAllMocks());

  // The words are contract: TestOlderAndNewStorefront_AreToldApart in
  // core/services/billing holds the other side.
  it.each([
    [400, '{"error":"plan_id and tenant_id are required"}', true],
    [400, '{"error":"the package is not on offer"}', false], [400, '<html>', false], [400, 'null', false],
    [422, '{"error":"plan_id and tenant_id are required"}', false],
    [404, '{"error":"not found"}', false], [409, '{"code":"already-ordered"}', false], [503, '', false],
  ])('%i with %s says that billing is an older one: %s', (status, body, older) => {
    expect(isOlderBilling({ status, body })).toBe(older);
  });

  const row = (id: string, reason = 'order-payment') => ({ id, reason, amount_baisa: -1, created_at: '' });
  const after = (ms: number) => {
    const now = Date.now();
    vi.spyOn(Date, 'now').mockReturnValue(now + ms);
  };

  it('counts order payments only', () => {
    expect(orderPayments([row('a'), row('b', 'promo-redemption')])).toEqual(['a']);
  });

  it('gives the kept order to one tab only, when nothing was paid and nothing is on its way', () => {
    const { key } = keepCheckoutAttempt('u1', purchase, tenant, ['a']);
    after(119_000);
    expect(claimUnplaced('u1', key, [row('a')])).toBeNull();
    after(2_000);
    expect(claimUnplaced('u1', 'another key', [row('a')])).toBeNull();
    expect(claimUnplaced('u1', key, [row('b'), row('a')])).toBeNull();
    expect(claimUnplaced('u1', key, [row('b', 'promo-redemption'), row('a')])).toMatchObject({ key, purchase });
    expect(claimUnplaced('u1', key, [row('a')])).toBeNull();
  });

  it('never gives out an order whose payments before it are not known', () => {
    const { key } = keepCheckoutAttempt('u1', purchase, tenant);
    after(3_600_000);
    expect(claimUnplaced('u1', key, [row('b', 'promo-redemption')])).toBeNull();
  });

  // GET /billing/balance answers 200 with no entries also when it could not read them.
  it.each([[[]], [['a']]])('never gives out an order on an empty ledger (paid before: %j)', (before) => {
    const { key } = keepCheckoutAttempt('u1', purchase, tenant, before);
    after(3_600_000);
    expect(claimUnplaced('u1', key, [])).toBeNull();
    expect(claimUnplaced('u1', key, [row('b', 'promo-redemption')])).toMatchObject({ key });
  });
});
