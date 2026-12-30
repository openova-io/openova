// voucherVisit — is this page load part of redeeming a voucher?
//
// A signed-in visitor who already has an Organization is sent from the
// storefront to their console. A voucher is spent by ordering in the
// storefront, so that hand-off took the voucher away: the code of the link was
// gone after the redirect and the visitor stood in the console, where there is
// nowhere to enter it.
//
// Two page loads belong to a voucher and stay in the storefront:
//
//   1. the voucher link itself: `/redeem` with a code in the query;
//   2. the order steps after it, while the voucher is pending. The redeem page
//      remembers the code when the visitor starts the order, and the checkout
//      drops it once an order was placed with it.
//
// Every other page keeps the hand-off: the storefront root, `/redeem` without a
// code, and an order step with no voucher pending.
//
// `src/layouts/Layout.astro` carries an inline copy (an `is:inline` script
// cannot import). `layoutReturningVisitor.test.ts` runs that copy against this
// function, so the two cannot drift apart unnoticed.

/**
 * localStorage key of a voucher that was accepted for an order but not spent
 * yet. Written by the redeem page, read and dropped by the checkout.
 */
export const PENDING_VOUCHER_KEY = 'org-pending-voucher';

/** The pages a visitor passes between the redeem page and the placed order. */
const ORDER_STEP = /^\/(plans|apps|app|addons|bcp|review|checkout)(\/|$)/;
const REDEEM_PAGE = /^\/redeem(\/|$)/;

/** The code of a voucher link, as the voucher service expects it, or ''. */
export function voucherCodeFromSearch(search: string): string {
  return (new URLSearchParams(search).get('code') || '').trim().toUpperCase();
}

export function isVoucherVisit(input: {
  /** `window.location.pathname`. */
  path: string;
  /** `window.location.search`. */
  search: string;
  /** `localStorage[PENDING_VOUCHER_KEY]`, '' when there is none. */
  pendingVoucher: string;
}): boolean {
  if (REDEEM_PAGE.test(input.path)) return voucherCodeFromSearch(input.search) !== '';
  return ORDER_STEP.test(input.path) && input.pendingVoucher.trim() !== '';
}
