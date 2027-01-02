// Billing currency helpers — shared by every amount in the admin app.
//
// The authoritative money unit across Organization services is the baisa (1/1000 OMR).
// Order amounts arrive from the billing API as thousandths of their own
// currency's unit and render through `formatMoney`, so the admin dashboard
// never disagrees with the customer-facing console or marketplace views. See
// issue #85. Revenue is billing's sum of the OMR subscriptions.

/** The currency of credit, and of an order that names none (store.CreditCurrency, core/services/billing). */
export const CREDIT_CURRENCY = 'OMR';

/** The decimals a currency has of its own: OMR 3, USD 2. */
function decimalsOf(currency: string): number {
  try {
    const own = new Intl.NumberFormat('en', { style: 'currency', currency }).resolvedOptions().maximumFractionDigits;
    return Math.min(own ?? 3, 3);
  } catch {
    return 3; // not a currency code: nothing is cut off
  }
}

/**
 * formatMoney renders thousandths of a currency's unit, which is how billing
 * counts in every currency, with that currency's decimals: "OMR 12.345",
 * "USD 13.99". An amount is never rounded to them: 13995 is "USD 13.995".
 */
export function formatMoney(thousandths: number | null | undefined, currency: string): string {
  const n = typeof thousandths === 'number' && isFinite(thousandths) ? thousandths : 0;
  const formatted = `${currency} ${Math.abs(n / 1000).toLocaleString('en', {
    minimumFractionDigits: decimalsOf(currency), maximumFractionDigits: 3, useGrouping: false,
  })}`;
  return n < 0 ? `-${formatted}` : formatted;
}

/** formatOMR renders a baisa value as "OMR 12.345". */
export function formatOMR(baisa: number | null | undefined): string {
  return formatMoney(baisa, CREDIT_CURRENCY);
}

/** omrToBaisa converts a whole-OMR integer into baisa. API-boundary only. */
export function omrToBaisa(omr: number | null | undefined): number {
  const n = typeof omr === 'number' && isFinite(omr) ? omr : 0;
  return Math.round(n * 1000);
}
