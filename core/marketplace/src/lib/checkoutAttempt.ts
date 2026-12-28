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
//
// An older billing knows neither keys nor questions: it pays every checkout. The
// page finds that out from billing's own answer (isOlderBilling) before each
// sending, and there looks up by other means what became of the kept order.

import type { CheckoutRequest, CreditBalance, Tenant } from './api';

const STORE_PREFIX = 'org-checkout-attempt:'; // + the customer's id

export type CheckoutAttempt = {
  key: string;
  purchase: CheckoutRequest;
  tenant: { id: string; slug: string; console_host?: string };
  /** The purchase is only a question about the key (forgetVoucherCodes). */
  asksOnly?: boolean;
  /** When it was sent last (ms). */
  sentAt?: number;
  /**
   * The customer's order payments before it was sent, as ids of the credit
   * ledger. Missing when they were not read or the order costs nothing: then the
   * ledger cannot say whether it was placed.
   */
  paidBefore?: string[];
};

/**
 * Is this refusal of a question without an Organization (askWhetherOrdered) the
 * one of a billing that does not know questions? It asks for the Organization in
 * these fixed words, before anything else. A billing that knows the question
 * never says them to one that names a plan. Both are held by tests here and in
 * core/services/billing. Any other failure says nothing about billing.
 */
export function isOlderBilling(e: Refusal): boolean {
  return e?.status === 400 && bodyOf(e)?.error === 'plan_id and tenant_id are required';
}

/** The ids of the order payments in the customer's credit ledger. */
export function orderPayments(entries: CreditBalance['entries']): string[] {
  return (entries ?? []).filter((e) => e.reason === 'order-payment').map((e) => e.id);
}

function newKey(): string {
  // Not randomUUID: it exists only on https and localhost pages.
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join('');
}

/** Keep the order that is about to be sent, under a new key. */
export function keepCheckoutAttempt(
  userId: string, purchase: CheckoutRequest, tenant: CheckoutAttempt['tenant'], paidBefore?: string[],
): CheckoutAttempt {
  const attempt = { key: newKey(), purchase, tenant, sentAt: Date.now(), paidBefore };
  localStorage.setItem(STORE_PREFIX + userId, JSON.stringify(attempt));
  return attempt;
}

/** Longer than any request on its way is still answered or carried out. */
const ON_ITS_WAY_MS = 2 * 60_000;

/**
 * An older billing would pay a repeat as a second order. So the kept order may
 * only be sent to it again when the ledger proves that the last sending paid
 * nothing: no order payment since, and none can still arrive. An empty ledger
 * proves nothing: billing also answers with one when it could not read it. Then
 * this returns the order, marked as sent now, so that no other tab sends it too.
 */
export function claimUnplaced(
  userId: string, key: string, entries: CreditBalance['entries'],
): CheckoutAttempt | null {
  const kept = unansweredCheckout(userId);
  if (kept?.key !== key || !kept.paidBefore || !kept.sentAt) return null;
  if (Date.now() - kept.sentAt < ON_ITS_WAY_MS) return null;
  if (!entries?.length) return null;
  if (orderPayments(entries).some((id) => !kept.paidBefore?.includes(id))) return null;
  const claimed = { ...kept, sentAt: Date.now() };
  localStorage.setItem(STORE_PREFIX + userId, JSON.stringify(claimed));
  return claimed;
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
export function questionAbout({ key, tenant, sentAt, paidBefore }: CheckoutAttempt): CheckoutAttempt {
  return {
    key,
    tenant,
    sentAt,
    paidBefore,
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

function bodyOf(e: Refusal): { code?: unknown; error?: unknown } | undefined {
  try {
    return JSON.parse(e.body ?? '');
  } catch {
    return undefined; // not billing's answer
  }
}

function codeOf(e: Refusal): unknown {
  return bodyOf(e)?.code;
}

/**
 * Does this refusal of the FIRST sending prove that no order was paid under the
 * key? Only the statuses that billing gives after its look at the key do. Every
 * other one (401, 403, 429, ...) comes from billing or from something in front of
 * it before that look, so a second copy of a paid request can get it. None proves
 * anything on a repeat, see refusesRepeat.
 */
export function provesNoOrder(status: number): boolean {
  return [400, 402, 409, 422].includes(status);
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
}

/** The customer's earlier order of the same purchase, if that is why billing refused. */
export function alreadyOrdered(e: Refusal): EarlierOrder | null {
  if (e?.status !== 409 || codeOf(e) !== 'already-ordered') return null;
  const { order_id: orderId, tenant_id: tenantId, older } = JSON.parse(e.body ?? '');
  return { orderId, tenantId, olderTenantIds: (older ?? []).map((o: { tenant_id: string }) => o.tenant_id) };
}

// The name that was typed is the address of an Organization the customer is a
// member of and somebody else started; with an older billing, which does not
// recognise a repeat, also one the customer ordered before.
export class ColleaguesOrganization extends Error {
  readonly tenant: Tenant;
  readonly askedName: string;
  constructor(tenant: Tenant, askedName: string) {
    super(ATTEMPT_STRINGS.organizationOrderedTitle);
    this.tenant = tenant;
    this.askedName = askedName;
  }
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
  organizationOrderedTitle: 'This Organization is already ordered',
  organizationOrderedDetail: 'You or another member ordered this Organization before, and an Organization is ordered once. This order was not placed and you did not pay for it. Open the Organization below, or order what is in your cart as one more: that is a second Organization with its own address, and you pay for it as well.',
  organizationUnpaidTitle: 'A member of this Organization already started it',
  organizationUnpaidDetail: 'It is not paid yet, and the member who started it can pay for it. This order was not placed and you did not pay for anything. You can order what is in your cart as one more: that is a second Organization with its own address, and you pay for it as well.',
  openOrdered: 'Open my Organization',
  orderOneMore: 'Order one more',
} as const;
