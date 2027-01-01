// Billing currency helpers — shared by every OMR display in the marketplace app.
//
// The authoritative money unit across Organization services is the baisa (1/1000 OMR).
// The marketplace previously defined THREE near-identical helpers —
// formatPrice (rounded to integer OMR) in PlanStep/AddonsStep/ReviewStep, and
// formatOMR (toFixed(3)) in CheckoutStep (#85). That meant the same plan
// could render as "9 OMR" on one page and "9.000 OMR" on another — worse,
// rounding the plan price to the nearest whole OMR at checkout masked sub-
// OMR increments from future pricing changes.
//
// A figure of a quote goes through `formatMoney(amount, quote.currency)`: the
// offer states its currency, and so does credit.

/**
 * The currency of credit that names no other one, and the only one usage beyond
 * a package is paid from (store.CreditCurrency, core/services/billing).
 */
export const CREDIT_CURRENCY = 'OMR';

/** formatMoney renders thousandths of a currency's unit as "OMR 12.345". */
export function formatMoney(thousandths: number | null | undefined, currency: string, opts: { signed?: boolean } = {}): string {
  const n = typeof thousandths === 'number' && isFinite(thousandths) ? thousandths : 0;
  const formatted = `${currency} ${Math.abs(n / 1000).toFixed(3)}`;
  if (n < 0) return `-${formatted}`;
  return opts.signed && n > 0 ? `+${formatted}` : formatted;
}

/** formatOMR renders a baisa value as "OMR 12.345". See console/lib/currency.ts. */
export function formatOMR(baisa: number | null | undefined, opts: { signed?: boolean } = {}): string {
  return formatMoney(baisa, CREDIT_CURRENCY, opts);
}
