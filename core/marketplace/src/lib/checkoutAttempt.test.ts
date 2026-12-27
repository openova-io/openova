import { beforeEach, describe, expect, it } from 'vitest';

import { endCheckoutAttempt, keepCheckoutAttempt, provesNoOrder, repeatable, unansweredCheckout } from './checkoutAttempt';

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
    endCheckoutAttempt('u1');
    expect(unansweredCheckout('u1')).toBeNull();
    expect(keepCheckoutAttempt('u1', purchase, tenant).key).not.toBe(first.key);
  });

  it.each(['{', 'null', '{}', '"x"'])('an unreadable entry (%s) is no order', (entry) => {
    localStorage.setItem('org-checkout-attempt:u1', entry);
    expect(unansweredCheckout('u1')).toBeNull();
  });

  it('is repeated only while billing knows the key', () => {
    const attempt = keepCheckoutAttempt('u1', purchase, tenant);
    expect(repeatable(attempt)).toBe(true);
    expect(repeatable({ ...attempt, sentAt: Date.now() - 23 * 3600 * 1000 })).toBe(false);
  });

  it.each([
    // status, first sending, repeat
    [0, false, false], [400, true, true], [401, true, false], [402, true, true], [403, true, false], [408, false, false],
    [409, true, true], [422, true, true], [429, true, false], [500, false, false], [502, false, false],
  ])('status %i proves that nothing was paid: first %s, repeat %s', (status, first, repeat) => {
    expect(provesNoOrder(status, false)).toBe(first);
    expect(provesNoOrder(status, true)).toBe(repeat);
  });
});
