// checkoutAttempt.ts — the order that was sent and has no answer yet.
//
// Billing pays a checkout once per `Idempotency-Key` and answers a repeat with
// the first request's answer. That only helps when the repeat IS the first
// request, and a page cannot build it a second time: the voucher field is empty
// after a reload, the voucher is used up by the order itself, the Organization
// list may not be readable. So the whole order is kept with its key before it is
// sent, and as long as it has no answer exactly that is sent again, before any
// other order. It outlives a lost connection, a gateway error, a reload and a
// sign-out; it is offered to the customer who sent it and to nobody else.

import type { CheckoutRequest } from './api';

const STORE_PREFIX = 'org-checkout-attempt:'; // + the customer's id

// Billing knows a key for 24 hours (sentCheckoutKeyKept in core/services/billing).
// After that a repeat would be a new order, so a kept order is not repeated
// blindly near that end.
const REPEATABLE_MS = 23 * 60 * 60 * 1000;

export type CheckoutAttempt = {
  key: string;
  purchase: CheckoutRequest;
  tenant: { id: string; slug: string; console_host?: string };
  sentAt: number;
};

function newKey(): string {
  // Not randomUUID: it exists only on https and localhost pages.
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join('');
}

/** Keep the order that is about to be sent, under a new key. */
export function keepCheckoutAttempt(
  userId: string, purchase: CheckoutRequest, tenant: CheckoutAttempt['tenant'],
): CheckoutAttempt {
  const attempt = { key: newKey(), purchase, tenant, sentAt: Date.now() };
  localStorage.setItem(STORE_PREFIX + userId, JSON.stringify(attempt));
  return attempt;
}

/** This customer's order that was sent and never answered, or null. */
export function unansweredCheckout(userId: string): CheckoutAttempt | null {
  try {
    const stored = JSON.parse(localStorage.getItem(STORE_PREFIX + userId) ?? 'null');
    return stored?.key && stored.purchase && stored.tenant?.id ? stored : null;
  } catch {
    return null; // an unreadable entry is no order
  }
}

/** The order has its answer: the next one is a new order. */
export function endCheckoutAttempt(userId: string): void {
  localStorage.removeItem(STORE_PREFIX + userId);
}

/** Does billing still know the key, so that sending it again cannot pay twice? */
export function repeatable(attempt: CheckoutAttempt): boolean {
  return Date.now() - attempt.sentAt < REPEATABLE_MS;
}

/**
 * Does this refusal prove that no order was paid under the key?
 *
 * On the first sending every 4xx does (408 is a proxy giving up on an answer).
 * On a repeat only the statuses billing decides after it looked the key up do:
 * the sign-in, the rate limit and the owner check refuse before that, so the
 * first sending may still have been paid.
 */
export function provesNoOrder(status: number, repeated: boolean): boolean {
  if (repeated) return [400, 402, 409, 422].includes(status);
  return status >= 400 && status < 500 && status !== 408;
}

export const ATTEMPT_STRINGS = {
  title: 'Your order was sent, but its answer did not arrive',
  detail: 'Ask for the answer below. The same order is sent again, and you pay for it once, also if the first one went through.',
  button: 'Ask for my order',
  settledElsewhere: 'Your orders changed in another tab. Please check this page and press again.',
  neverPlaced: 'Your earlier order was not placed and you did not pay for it. Please check this order and press again.',
  organizationGone: 'The Organization of your earlier order no longer exists. Please check this order and press again.',
  stillNoAnswer: 'There is still no answer. Your order is kept: please try again in a moment.',
  orgsUnread: 'We could not read your Organizations. Nothing was sent. Please try again.',
} as const;
