// checkoutAttempt.ts — the order that was sent and has no answer yet.
//
// Billing pays a checkout once per `Idempotency-Key` and answers a repeat with
// the first request's answer. That only helps when the repeat IS the first
// request, and a page cannot build it a second time: the voucher field is empty
// after a reload, the voucher is used up by the order itself, the Organization
// list may not be readable. So the whole order is kept with its key before it is
// sent, and as long as it has no answer exactly that is sent again, before any
// other order. A repeat that is refused proves nothing about the first sending,
// which may still be on its way: the page then asks about the key, and only
// "paid" or "not placed" ends the kept order. It outlives a lost connection, a
// gateway error, a reload, a sign-out and an expired session (after these two
// without a voucher order's content, see forgetVoucherCodes); it is offered to
// the customer who sent it and to nobody else.

import type { CheckoutRequest, QuoteResponse, Tenant } from './api';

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
 * The question what became of a kept order. It never pays (`asks_only`). Billing
 * answers 422 when the key has paid an order (saysAlreadyPaid). Otherwise it
 * closes the key and says so (saysNotPlaced): also the order itself, should it
 * arrive later, is then refused.
 */
export function questionAbout({ key, tenant }: CheckoutAttempt): CheckoutAttempt {
  return {
    key,
    tenant,
    asksOnly: true,
    purchase: {
      plan_id: '-', package_sku: '-', apps: [], addons: [], tenant_id: tenant.id, asks_only: true,
      // A billing that does not know `asks_only` refuses this one: a spend
      // limit belongs to grow mode only.
      spend_limit_month: '0',
    },
  };
}

/**
 * When the session ends (sign-out, or a 401 that no refresh repairs): whoever
 * reads a voucher code can redeem it, so no code stays in the browser. Of a
 * voucher order only its key and its Organization stay, as questionAbout it.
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
    localStorage.setItem(name, JSON.stringify(questionAbout(attempt)));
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
 * be"? Apart from "paid", only this ends an order that was sent before: any other
 * refusal leaves the key open, while the first sending is still on its way.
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
 * Does this refusal of the FIRST sending prove that no order was paid under the
 * key? Only the statuses that billing gives after its look at the key do. Every
 * other one (401, 403, 429, ...) comes from billing or from something in front of
 * it before that look, so a second copy of a paid request can get it. A 503 is
 * billing's own only with its code. None proves anything on a repeat, see
 * refusesRepeat.
 */
export function provesNoOrder(e: Refusal): boolean {
  const status = e?.status ?? 0;
  return [400, 402, 409, 422].includes(status) || (status === 503 && codeOf(e) === 'order-unchecked');
}

/**
 * Was the repeat refused for its content (the offer changed, the Organization is
 * gone, the credit is spent) and not for its key? Then no further repeat gets an
 * answer, and the page asks questionAbout the key. Without a session (401) or
 * past the rate limit (429) the question would be refused as well, and 408 is a
 * proxy that gave up on an answer.
 */
export function refusesRepeat(e: Refusal): boolean {
  const status = e?.status ?? 0;
  return status >= 400 && status < 500 && ![401, 408, 429].includes(status) && !saysAlreadyPaid(e) && !saysNotPlaced(e);
}

export interface EarlierOrder {
  /** The order billing names: the one that "one more" is ordered beside. */
  orderId: string;
  tenantId: string;
  /** The Organizations of the other such orders, newest first. */
  olderTenantIds: string[];
  /**
   * Those of them that were reported deleted and that exist after all. One that
   * is missing from the customer's list is not in it, and not gone.
   */
  livingTenantIds: string[];
}

/** The customer's earlier order of the same purchase, if that is why billing refused. */
export function alreadyOrdered(e: Refusal): EarlierOrder | null {
  if (e?.status !== 409 || codeOf(e) !== 'already-ordered') return null;
  const { order_id: orderId, tenant_id: tenantId, older, living } = JSON.parse(e.body ?? '');
  return { orderId, tenantId, olderTenantIds: (older ?? []).map((o: { tenant_id: string }) => o.tenant_id), livingTenantIds: living ?? [] };
}

/**
 * What the order costs now, if billing refused it because that is not the price
 * the page showed: another total, the same number in another currency, or
 * another version of the offer a grow order's usage is billed from. Nothing was
 * paid; the customer has to agree to this one.
 */
export function changedTotal(e: Refusal): QuoteResponse | null {
  if (e?.status !== 409 || !['total-changed', 'offer-changed'].includes(String(codeOf(e)))) return null;
  const { quote } = JSON.parse(e.body ?? '');
  return typeof quote?.amount_baisa === 'number' ? quote : null;
}

// The name that was typed is the address of an Organization the customer is a
// member of and somebody else started.
export class ColleaguesOrganization extends Error {
  readonly tenant: Tenant;
  constructor(tenant: Tenant) {
    super(ATTEMPT_STRINGS.organizationOrderedTitle);
    this.tenant = tenant;
  }
}

/**
 * The quote and the currency credit is kept in, if billing refused the order
 * because credit cannot pay an offer in another currency. No second press helps.
 */
export function anotherCreditCurrency(e: Refusal): { quote: QuoteResponse; creditCurrency: string } | null {
  if (e?.status !== 409 || codeOf(e) !== 'credit-currency') return null;
  const { quote, credit_currency: creditCurrency } = JSON.parse(e.body ?? '');
  return typeof quote?.currency === 'string' && typeof creditCurrency === 'string' ? { quote, creditCurrency } : null;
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
  ordersUnread: 'We could not look up your earlier orders. Nothing was sent. Please try again.',
  orderedTitle: 'You already have this order',
  orderedDetail: 'You ordered the same package with the same apps before, maybe in another tab or on another device. You did not pay again. Open it below, or order one more: that is a second Organization with its own address, and you pay for it as well.',
  orderedUnlistedDetail: 'You ordered the same package with the same apps before. You did not pay again. Its Organization exists, but it is not in your list, so this page cannot open it: please contact support. Or order one more: that is a second Organization with its own address, and you pay for it as well.',
  organizationOrderedTitle: 'This Organization is already ordered',
  organizationOrderedDetail: 'You or another member ordered this Organization before, and an Organization is ordered once. This order was not placed and you did not pay for it. Open the Organization below, or choose another name and order what is in your cart as one more: that is a second Organization with its own address, and you pay for it as well.',
  organizationUnpaidTitle: 'A member of this Organization already started it',
  organizationUnpaidDetail: 'It is not paid yet, and the member who started it can pay for it. This order was not placed and you did not pay for anything. You can choose another name and order what is in your cart as one more: that is a second Organization with its own address, and you pay for it as well.',
  openOrdered: 'Open my Organization',
  startDelayedTitle: 'Your order is placed and your payment is kept',
  startDelayedDetail: 'Your Organization could not be started right away. You do not need to do anything: we keep trying, and it starts by itself. You do not pay again, so please do not order it a second time.',
  orderOneMore: 'Order one more',
} as const;
