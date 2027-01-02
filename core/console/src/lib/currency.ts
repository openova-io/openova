// Billing currency helpers — shared by every OMR display in the console app.
//
// The authoritative money unit across Organization services is the baisa (1/1000 OMR).
// Previously the console used ad-hoc `toFixed(3)` calls and string concatenation
// in BillingPage.svelte, which drifted from the marketplace's rounded "9 OMR"
// rendering. Now every money display in the console goes through `formatOMR`
// so the same plan reads identically on the marketplace checkout, the billing
// page, and the admin revenue dashboard. See issue #85. An amount that states
// its currency (the offer, a quote) goes through `formatMoney`.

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
export function formatMoney(thousandths: number | null | undefined, currency: string, opts: { signed?: boolean } = {}): string {
  const n = typeof thousandths === 'number' && isFinite(thousandths) ? thousandths : 0;
  const formatted = `${currency} ${Math.abs(n / 1000).toLocaleString('en', {
    minimumFractionDigits: decimalsOf(currency), maximumFractionDigits: 3, useGrouping: false,
  })}`;
  if (n < 0) return `-${formatted}`;
  return opts.signed && n > 0 ? `+${formatted}` : formatted;
}

/** formatOMR renders a baisa value as "OMR 12.345". */
export function formatOMR(baisa: number | null | undefined, opts: { signed?: boolean } = {}): string {
  return formatMoney(baisa, CREDIT_CURRENCY, opts);
}

/** omrToBaisa converts a whole-OMR integer into baisa. API-boundary only. */
export function omrToBaisa(omr: number | null | undefined): number {
  const n = typeof omr === 'number' && isFinite(omr) ? omr : 0;
  return Math.round(n * 1000);
}
