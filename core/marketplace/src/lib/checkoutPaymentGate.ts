// What the checkout page may offer a customer, and what it says when billing
// would refuse the order.
//
// The billing service settles an order from credit and nothing else. POST
// /billing/checkout takes at most ONE promo_code (checkoutRequest,
// core/services/billing/handlers/handlers.go) and, in one transaction
// (CreditOnlyCheckout, core/services/billing/store/store.go):
//
//   1. redeems the code into the customer's credit; a code that cannot be
//      redeemed refuses the whole order with 400 "invalid promo code: <reason>",
//      even when the balance alone would cover it;
//   2. compares the balance, voucher included, with the total;
//   3. when it is short, answers 402 {"error":"insufficient-credit",
//      "missing_micro":n,"currency":c} and rolls everything back: no order, no
//      debit, and the voucher is NOT redeemed. n is what is missing AFTER the
//      voucher.
//
// Credit has a currency and pays only an offer in the same one: there is no
// exchange rate. Billing reads the balance in the currency of the offer, and
// answers 409 `credit-currency` when the customer holds credit in another one
// only, or sends a voucher in another one.
//
// So a voucher smaller than the order cannot be saved up: no route puts it in
// the balance on its own, and a second code replaces the first. The voucher that
// makes a short order possible must cover the total less the balance by itself.
// The page computes exactly that, holds Purchase on an order billing can only
// refuse, and shows no card tile and names no card processor.
//
// These helpers are the single definition shared by the component's derived
// state, by lib/api's error mapping, and by the tests that pin both. Every
// amount is in thousandths of its currency's unit (the storefront's unit, for
// OMR the baisa).

import type { QuoteResponse } from './api';
import { CREDIT_CURRENCY, formatMoney } from './currency';

/** Why billing does not redeem a code (its PromoCodeError reasons). */
export type VoucherProblem = 'unknown' | 'inactive' | 'used-up' | 'already-used' | 'other';

/** The code in the voucher field, as billing answered for it. */
export type Voucher =
  | { kind: 'none' }
  | { kind: 'usable'; code: string; creditBaisa: number; currency: string }
  | { kind: 'refused'; problem: VoucherProblem };

/**
 * `true` when available credit fully covers the order.
 *
 * A zero-cost order is NOT "covered by credit": there is nothing to cover.
 * The button reads `totalCost === 0 || creditCovers` for its label.
 */
export function creditCoversOrder(totalCost: number, creditBaisa: number): boolean {
  return totalCost > 0 && creditBaisa >= totalCost;
}

/**
 * The amount by which credit falls short of the order, 0 when it does not:
 * billing's own `total - balance`. A balance may be below zero (metered usage
 * charged before a top-up), and then more than the total is missing.
 */
export function missingBaisa(totalCost: number, creditBaisa: number): number {
  return Math.max(0, totalCost - creditBaisa);
}

/**
 * Billing reports a shortfall in micro-OMR (1 OMR = 1,000,000); the storefront
 * counts baisa (1 OMR = 1,000). Rounded UP: a voucher one micro-OMR short is
 * still short, so the customer is never told a smaller amount than billing
 * will accept.
 */
export function baisaFromMicro(micro: number): number {
  return Math.ceil(micro / 1000);
}

/** No voucher with the order: what is missing, and the one thing that settles it. */
export function voucherNeededMessage(missing: number, currency: string): string {
  return (
    `Your credit does not cover this order. A voucher for the missing ${formatMoney(missing, currency)} ` +
    'is needed: enter its code in the voucher field above.'
  );
}

/**
 * A redeemable voucher that leaves the order short by `stillMissing`. The
 * voucher that is needed replaces it, so it must be worth both amounts.
 */
export function voucherTooSmallMessage(voucherBaisa: number, stillMissing: number, currency: string): string {
  return (
    `This voucher adds ${formatMoney(voucherBaisa, currency)}, but ${formatMoney(stillMissing, currency)} is still missing. ` +
    `An order takes one voucher: enter the code of one worth at least ${formatMoney(voucherBaisa + stillMissing, currency)} ` +
    'in place of this one.'
  );
}

/**
 * The shortfall when only billing's 402 is known, not what the voucher sent
 * with the order is worth: it states the amount and gives no figure for a
 * voucher.
 */
export function creditShortMessage(missing: number, currency: string): string {
  return `Your credit does not cover this order: ${formatMoney(missing, currency)} is still missing. The order was not placed.`;
}

/** The code of a currency as billing writes it. */
export const currencyCode = (currency: string): string => currency.trim().toUpperCase();

/** Each currency the customer holds credit in, and how much (getCreditBalance). */
export type Credits = Record<string, number>;

/** What the voucher adds to the credit in `currency`. */
export function voucherCredit(voucher: Voucher | null, currency: string): number {
  return voucher?.kind === 'usable' && voucher.currency === currency ? voucher.creditBaisa : 0;
}

/**
 * Why the customer's credit is no help for this quote, or null: he holds credit,
 * and none in the currency of the offer. Billing's rule (shortOfCredit,
 * core/services/billing/store/credit_currency.go; refuseUsageInAnotherCurrency,
 * handlers/checkout_total.go): an order that costs nothing needs no credit, and
 * the usage of a grow order is paid from credit in CREDIT_CURRENCY only. Who
 * holds no credit at all is short of the price, which `paymentProblem` says.
 */
export function creditCurrencyProblem(quote: QuoteResponse | null, credits: Credits | null, voucher: Voucher | null): string | null {
  if (!quote) return null;
  const offered = currencyCode(quote.currency);
  if (quote.overage_mode === 'grow' && offered !== CREDIT_CURRENCY) {
    return (
      `This offer is priced in ${offered}, but usage beyond the package is paid from credit in ${CREDIT_CURRENCY}. ` +
      'Please order the package without growth. No order was placed and nothing was taken from your credit.'
    );
  }
  if (quote.amount_baisa === 0 || !credits || (credits[offered] ?? 0) + voucherCredit(voucher, offered) > 0) return null;
  const kept = Object.keys(credits).filter((c) => c !== offered && credits[c] > 0).sort();
  if (!kept.length) return null;
  return (
    `This offer is priced in ${offered}, but your credit is kept in ${kept.join(' and ')}. ` +
    'Credit can only pay for an offer in its own currency, so this order cannot be paid from your credit. ' +
    'No order was placed and nothing was taken from your credit.'
  );
}

const PROBLEM_TEXT: Record<VoucherProblem, string> = {
  unknown: 'This voucher code is not valid: it does not exist or has been retired.',
  inactive: 'This voucher code is not valid: it is not active.',
  'used-up': 'This voucher code is not valid any more: it has reached its redemption limit.',
  'already-used': 'You have already used this voucher code: it works once per customer.',
  other: 'This voucher code cannot be used.',
};

export function voucherProblemMessage(problem: VoucherProblem): string {
  return PROBLEM_TEXT[problem];
}

/** Billing's PromoCodeError reason (core/services/billing/store/store.go, redeemPromoTx). */
export function voucherProblemFromReason(reason: string): VoucherProblem {
  switch (reason) {
    case 'promo code not found':
      return 'unknown';
    case 'promo code is not active':
      return 'inactive';
    case 'promo code has reached its redemption limit':
      return 'used-up';
    case 'promo code already redeemed by this customer':
      return 'already-used';
    default:
      return 'other';
  }
}

/**
 * Why billing would refuse this order, in the customer's words, or null when it
 * would not (or when that is not known). A non-null answer holds Purchase.
 *
 * The total and the balance are in `currency`, that of the offer. `balance` or
 * `voucher` is null when the page could not read it. An unread figure is never
 * taken for zero: billing then decides.
 */
export function paymentProblem(totalCost: number, balance: number | null, voucher: Voucher | null, currency: string): string | null {
  const foreign = voucher?.kind === 'usable' && voucher.currency !== currency && (totalCost > 0 || (balance ?? 0) < 0);
  if (voucher?.kind === 'refused' || foreign) {
    const why = voucher.kind === 'refused'
      ? voucherProblemMessage(voucher.problem)
      : `This offer is priced in ${currency}, but this voucher gives credit in ${voucher.currency}. Credit can only pay for an offer in its own currency.`;
    if (balance === null) return `${why} Enter another code, or clear the field.`;
    const missing = missingBaisa(totalCost, balance);
    return missing === 0
      ? `${why} Your balance covers this order without it: clear the field to continue.`
      : `${why} A voucher worth at least ${formatMoney(missing, currency)} is needed for this order: enter its code in place of this one.`;
  }
  if (balance === null || voucher === null) return null;
  if (voucher.kind === 'none') {
    const missing = missingBaisa(totalCost, balance);
    return missing > 0 ? voucherNeededMessage(missing, currency) : null;
  }
  const adds = voucherCredit(voucher, currency);
  const missing = missingBaisa(totalCost, balance + adds);
  return missing > 0 ? voucherTooSmallMessage(adds, missing, currency) : null;
}
