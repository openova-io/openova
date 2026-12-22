// What the checkout may offer, and the sentence a shortfall reads as.
//
// Billing settles an order from credit only (the balance plus the order's
// voucher) and refuses a shortfall with
// `402 {"error":"insufficient-credit","missing_micro":n}`. The predicates here
// are the single definition the checkout page gates Purchase on; the rendered
// page itself is mounted in src/components/checkoutPayment.test.ts.

import { describe, it, expect } from 'vitest';
import { baisaFromMicro, creditCoversOrder, missingBaisa, paymentProblem, voucherNeededMessage, type Voucher } from './checkoutPaymentGate';

/** A priced order, in baisa — mirrors the funnel's unit. */
const ORDER = 4_490;

describe('checkout payment gate — predicates', () => {
  it('credit that meets or exceeds the order covers it', () => {
    expect(creditCoversOrder(ORDER, ORDER)).toBe(true);
    expect(creditCoversOrder(ORDER, ORDER + 1)).toBe(true);
  });

  it('a zero-cost order is not "covered by credit" — there is nothing to cover', () => {
    expect(creditCoversOrder(0, 0)).toBe(false);
    expect(creditCoversOrder(0, 5_000)).toBe(false);
  });

  it('nothing is missing when credit covers the order, or the order costs nothing', () => {
    expect(missingBaisa(ORDER, ORDER)).toBe(0);
    expect(missingBaisa(ORDER, ORDER * 2)).toBe(0);
    expect(missingBaisa(0, 0)).toBe(0);
  });

  it('the shortfall is the total less the credit', () => {
    expect(missingBaisa(ORDER, 0)).toBe(ORDER);
    expect(missingBaisa(ORDER, 1_000)).toBe(3_490);
    expect(missingBaisa(ORDER, ORDER - 1)).toBe(1);
  });

  it('a balance below zero is missing too: billing compares the total with the balance itself', () => {
    expect(missingBaisa(ORDER, -500)).toBe(ORDER + 500);
    expect(missingBaisa(0, -500)).toBe(500);
  });
});

describe('billing micro-OMR to storefront baisa', () => {
  it('converts exact amounts', () => {
    expect(baisaFromMicro(4_490_000)).toBe(4_490);
    expect(baisaFromMicro(1_000)).toBe(1);
  });

  it('rounds up, so the customer is never told less than billing needs', () => {
    expect(baisaFromMicro(1)).toBe(1);
    expect(baisaFromMicro(4_489_001)).toBe(4_490);
  });
});

describe('why billing would refuse the order', () => {
  const worth = (creditBaisa: number): Voucher => ({ kind: 'usable', code: 'V', creditBaisa });
  const none: Voucher = { kind: 'none' };
  const unknown: Voucher = { kind: 'refused', problem: 'unknown' };

  // CreditOnlyCheckout, in the storefront's unit: does this order go through?
  const billingTakes = (total: number, balance: number, v: Voucher) =>
    v.kind !== 'refused' && total <= balance + (v.kind === 'usable' ? v.creditBaisa : 0);

  it('is null exactly when billing takes the order', () => {
    for (const total of [0, 1, ORDER])
      for (const balance of [-500, 0, 1_000, 2_489, 2_490, ORDER - 1, ORDER, 9_000])
        for (const v of [none, worth(1), worth(2_000), worth(ORDER), worth(9_000), unknown])
          expect(paymentProblem(total, balance, v) === null, JSON.stringify({ total, balance, v })).toBe(billingTakes(total, balance, v));
  });

  it('the voucher it asks for in place of a small one makes the order go through, and one baisa less does not', () => {
    for (const balance of [-500, 0, 1_000]) {
      const msg = paymentProblem(ORDER, balance, worth(2_000))!;
      const asked = Math.round(Number(/worth at least OMR (\d+\.\d{3})/.exec(msg)![1]) * 1000);
      expect(asked).toBe(ORDER - balance);
      expect(billingTakes(ORDER, balance, worth(asked))).toBe(true);
      expect(billingTakes(ORDER, balance, worth(asked - 1))).toBe(false);
    }
  });

  it('a figure that could not be read is not zero: no answer, billing decides', () => {
    expect(paymentProblem(ORDER, null, none)).toBeNull();
    expect(paymentProblem(ORDER, 0, null)).toBeNull();
  });

  it('a refused code refuses the order whatever the balance', () => {
    expect(paymentProblem(ORDER, null, unknown)).toContain('not valid');
    expect(paymentProblem(ORDER, 9_000, unknown)).toContain('clear the field');
    expect(paymentProblem(ORDER, 1_000, unknown)).toContain('worth at least OMR 3.490');
  });
});

describe('the voucher-needed sentence', () => {
  it('names the missing amount in OMR and asks for a voucher for it', () => {
    const msg = voucherNeededMessage(4_490);
    expect(msg).toContain('OMR 4.490');
    expect(msg.toLowerCase()).toContain('voucher');
    expect(msg).toBe(
      'Your credit does not cover this order. A voucher for the missing OMR 4.490 is needed: enter its code in the voucher field above.',
    );
  });

  it('offers no card and no other payment instrument', () => {
    const msg = voucherNeededMessage(1).toLowerCase();
    for (const word of ['card', 'stripe', 'apple pay', 'visa', 'mastercard']) {
      expect(msg).not.toContain(word);
    }
  });
});
