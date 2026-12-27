import { beforeEach, describe, expect, it } from 'vitest';

import { checkoutAttemptKey, endCheckoutAttempt } from './checkoutAttempt';

const purchase = { plan_id: 'm', tenant_id: 'org-a', promo_code: undefined as string | undefined };

describe('the key of one checkout attempt', () => {
  beforeEach(() => localStorage.clear());

  it('stays for the same purchase of the same customer', () => {
    expect(checkoutAttemptKey('u1', purchase)).toBe(checkoutAttemptKey('u1', { ...purchase }));
  });

  it.each([
    ['another customer', 'u2', purchase],
    ['another package', 'u1', { ...purchase, plan_id: 'l' }],
    ['another Organization', 'u1', { ...purchase, tenant_id: 'org-b' }],
    ['a voucher added', 'u1', { ...purchase, promo_code: 'WELCOME-5' }],
  ])('is a new one for %s', (_name, user, other) => {
    const first = checkoutAttemptKey('u1', purchase);
    expect(checkoutAttemptKey(user, other)).not.toBe(first);
  });

  it('is a new one after the attempt ended', () => {
    const first = checkoutAttemptKey('u1', purchase);
    endCheckoutAttempt();
    expect(checkoutAttemptKey('u1', purchase)).not.toBe(first);
  });

  it('an unreadable stored entry is replaced', () => {
    localStorage.setItem('org-checkout-attempt', '{');
    const key = checkoutAttemptKey('u1', purchase);
    expect(key).toMatch(/^[0-9a-f]{32}$/);
    expect(checkoutAttemptKey('u1', purchase)).toBe(key);
  });
});
