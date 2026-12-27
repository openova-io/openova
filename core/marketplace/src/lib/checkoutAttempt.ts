// checkoutAttempt.ts — the order that was sent and has no answer yet.
//
// Billing pays a checkout once per `Idempotency-Key` and answers a repeat with
// the first request's answer. That only helps when the repeat IS the first
// request, and a page cannot build it a second time: the voucher field is empty
// after a reload, the voucher is used up by the order itself, the Organization
// list may not be readable. So the whole order is kept with its key before it is
// sent, and as long as it has no answer exactly that is sent again, before any
// other order. It outlives a lost connection, a gateway error, a reload, a
// sign-out and an expired session (after these two without a voucher order's
// content, see forgetVoucherCodes); it is offered to the customer who sent it
// and to nobody else.

import type { CheckoutRequest } from './api';

const STORE_PREFIX = 'org-checkout-attempt:'; // + the customer's id

export type CheckoutAttempt = {
  key: string;
  purchase: CheckoutRequest;
  tenant: { id: string; slug: string; console_host?: string };
  /** The purchase is only a question about the key (forgetVoucherCodes). */
  asksOnly?: boolean;
};

function newKey(): string {
  // Not randomUUID: it exists only on https and localhost pages.
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join('');
}

/** Keep the order that is about to be sent, under a new key. */
export function keepCheckoutAttempt(
  userId: string, purchase: CheckoutRequest, tenant: CheckoutAttempt['tenant'],
): CheckoutAttempt {
  const attempt = { key: newKey(), purchase, tenant };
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

/**
 * The order with this key has its answer: the next one is a new order. Another
 * tab may have kept a later order meanwhile; that one has no answer yet and stays.
 */
export function endCheckoutAttempt(userId: string, key: string): void {
  if (unansweredCheckout(userId)?.key === key) localStorage.removeItem(STORE_PREFIX + userId);
}

/**
 * When the session ends (sign-out, or a 401 that no refresh repairs): whoever
 * reads a voucher code can redeem it, so no code stays in the browser. Of a
 * voucher order only its key and its Organization stay, as a question that never
 * pays (`asks_only`). Billing answers 422 when the key has paid an order
 * (saysAlreadyPaid). Otherwise it closes the key and says so (saysNotPlaced):
 * also the order itself, should it arrive later, is then refused.
 */
export function forgetVoucherCodes(): void {
  const names = Array.from({ length: localStorage.length }, (_, i) => localStorage.key(i) ?? '');
  for (const name of names.filter((n) => n.startsWith(STORE_PREFIX))) {
    const attempt = unansweredCheckout(name.slice(STORE_PREFIX.length));
    if (!attempt) {
      localStorage.removeItem(name);
      continue;
    }
    const code = attempt.purchase.promo_code;
    if (!code) continue;
    if (localStorage.getItem('org-pending-voucher') === code) localStorage.removeItem('org-pending-voucher');
    const question: CheckoutAttempt = {
      key: attempt.key,
      tenant: attempt.tenant,
      asksOnly: true,
      purchase: {
        plan_id: '-', package_sku: '-', apps: [], addons: [], tenant_id: attempt.tenant.id, asks_only: true,
        // A billing that does not know `asks_only` refuses this one: a spend
        // limit belongs to grow mode only.
        spend_limit_month: '0',
      },
    };
    localStorage.setItem(name, JSON.stringify(question));
  }
}

/**
 * Is this refusal billing's "the key has paid an order, with another content"?
 * It says so only for a key that paid, so the order went through.
 */
export function saysAlreadyPaid(e: Refusal): boolean {
  return e?.status === 422 && codeOf(e) === 'idempotency-key-reused';
}

/**
 * Is this refusal billing's "nothing was paid under this key, and nothing will
 * be"? Only this ends a question: any other refusal may come from a billing that
 * did not close the key, while the order itself is still on its way.
 */
export function saysNotPlaced(e: Refusal): boolean {
  return e?.status === 409 && codeOf(e) === 'order-not-placed';
}

type Refusal = { status?: number; body?: string };

function codeOf(e: Refusal): unknown {
  try {
    return JSON.parse(e.body ?? '')?.code;
  } catch {
    return undefined; // not billing's answer
  }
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
  detail: 'Ask for the answer below. The same order is sent again, and you pay for it once, also if the first one went through. If it went through, your Organization starts by itself, also if you never press.',
  signedOut: 'Your session ended before the answer arrived, so the voucher code was removed from this browser. If the order went through, your Organization starts by itself, also if you never press. Ask below to see it. If the order was not placed, you did not pay and can then enter the code again.',
  button: 'Ask for my order',
  settledElsewhere: 'Your orders changed in another tab. Please check this page and press again.',
  neverPlaced: 'Your earlier order was not placed and you did not pay for it. Please check this order and press again.',
  organizationGone: 'The Organization of your earlier order no longer exists. Please check this order and press again.',
  stillNoAnswer: 'There is still no answer. Your order is kept: please try again in a moment.',
  orgsUnread: 'We could not read your Organizations. Nothing was sent. Please try again.',
} as const;
