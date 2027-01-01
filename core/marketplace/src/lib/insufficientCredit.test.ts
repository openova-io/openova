// Billing settles a checkout from credit only and refuses a shortfall with
// `402 {"error":"insufficient-credit","missing_micro":n}`
// (core/services/billing/handlers/handlers.go, store.InsufficientCreditError).
// The storefront used to surface that answer raw — the customer read
// `402: {"error":"insufficient-credit","missing_micro":4490000}` — so these tests
// drive the REAL exported call site (`createCheckout`) through a mocked fetch and
// assert the sentence the customer can act on.
//
// Each 402 assertion is paired with its negative: a 402 of any other shape, and
// every other status, keep the plain `<status>: <body>` text, so the mapping
// cannot relabel unrelated failures as a voucher shortfall.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { createCheckout, InsufficientCreditError, requestErrorMessage, VoucherRefusedError } from './api';
import { creditShortMessage } from './checkoutPaymentGate';

function res(status: number, body: string): Response {
  return new Response(body, { status, headers: { 'Content-Type': 'application/json' } });
}

function mockFetch(...responses: Response[]): ReturnType<typeof vi.fn> {
  const fn = vi.fn();
  for (const r of responses) fn.mockResolvedValueOnce(r);
  vi.stubGlobal('fetch', fn);
  return fn;
}

const CHECKOUT_BODY = { plan_id: 'm', package_sku: 'plan.m', tenant_id: 'org-1', apps: [], subdomain: 'acme' } as any;

const BILLING_402 = JSON.stringify({ error: 'insufficient-credit', missing_micro: 4_490_000 });

beforeEach(() => {
  localStorage.clear();
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('checkout refused for a credit shortfall (402)', () => {
  it('reads as a sentence with the missing amount, not the raw answer', async () => {
    mockFetch(res(402, BILLING_402));
    const err = await createCheckout(CHECKOUT_BODY).then(
      () => {
        throw new Error('createCheckout resolved on a 402');
      },
      (e: unknown) => e as Error,
    );
    expect(err.message).toBe(creditShortMessage(4_490, 'OMR'));
    expect(err.message).toContain('OMR 4.490');
    expect(err.message).not.toContain('402');
    expect(err.message).not.toContain('{');
    expect(err.message).not.toContain('missing_micro');
    expect(err).toBeInstanceOf(InsufficientCreditError);
    expect((err as InsufficientCreditError).missingBaisa).toBe(4_490);
  });

  it('rounds a part-baisa shortfall up, so the voucher asked for is enough', async () => {
    mockFetch(res(402, JSON.stringify({ error: 'insufficient-credit', missing_micro: 1_500_001 })));
    await expect(createCheckout(CHECKOUT_BODY)).rejects.toThrow(creditShortMessage(1_501, 'OMR'));
  });

  it('names the currency billing counted in', async () => {
    mockFetch(res(402, JSON.stringify({ error: 'insufficient-credit', missing_micro: 1_500_000, currency: 'USD' })));
    const err = (await createCheckout(CHECKOUT_BODY).catch((e: Error) => e)) as InsufficientCreditError;
    expect([err.missingBaisa, err.currency]).toEqual([1_500, 'USD']);
    expect(err.message).toContain('USD 1.500 is still missing');
  });

  it('requestErrorMessage maps the same body the same way', () => {
    expect(requestErrorMessage(402, BILLING_402)).toBe(creditShortMessage(4_490, 'OMR'));
  });
});

// The reasons are billing's own (store.go, redeemPromoTx), prefixed by Checkout.
describe('checkout refused for the voucher code (400)', () => {
  it.each([
    ['promo code not found', 'unknown', 'does not exist or has been retired'],
    ['promo code is not active', 'inactive', 'not active'],
    ['promo code has reached its redemption limit', 'used-up', 'redemption limit'],
    ['promo code already redeemed by this customer', 'already-used', 'already used this voucher code'],
    ['a reason added later', 'other', 'cannot be used'],
  ])('%s', async (reason, problem, words) => {
    mockFetch(res(400, JSON.stringify({ error: `invalid promo code: ${reason}` })));
    const err = (await createCheckout(CHECKOUT_BODY).catch((e: Error) => e)) as VoucherRefusedError;
    expect(err).toBeInstanceOf(VoucherRefusedError);
    expect(err.problem).toBe(problem);
    expect(err.message).toContain(words);
    expect(err.message).not.toContain('{');
  });

  it('a 400 about anything else, or the same body under another status, keeps its plain text', () => {
    const other = JSON.stringify({ error: 'plan_id and tenant_id are required' });
    expect(requestErrorMessage(400, other)).toBe(`400: ${other}`);
    expect(requestErrorMessage(400, 'not json')).toBe('400: not json');
    const promo = JSON.stringify({ error: 'invalid promo code: promo code not found' });
    expect(requestErrorMessage(409, promo)).toBe(`409: ${promo}`);
  });
});

describe('every other failure keeps its plain text', () => {
  it('a 402 of another shape is not read as a credit shortfall', async () => {
    const other = JSON.stringify({ error: 'payment-required' });
    mockFetch(res(402, other));
    const err = await createCheckout(CHECKOUT_BODY).catch((e: Error) => e);
    expect(err).not.toBeInstanceOf(InsufficientCreditError);
    expect((err as Error).message).toBe(`402: ${other}`);
  });

  it('a 402 without a positive amount is not read as a credit shortfall', () => {
    const zero = JSON.stringify({ error: 'insufficient-credit', missing_micro: 0 });
    expect(requestErrorMessage(402, zero)).toBe(`402: ${zero}`);
    expect(requestErrorMessage(402, 'not json')).toBe('402: not json');
  });

  it('the shortfall body under another status keeps its status text', () => {
    expect(requestErrorMessage(409, BILLING_402)).toBe(`409: ${BILLING_402}`);
    expect(requestErrorMessage(500, BILLING_402)).toBe(`500: ${BILLING_402}`);
  });
});
