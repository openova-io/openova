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
// Every money display in the marketplace SHOULD go through `formatOMR(baisa)`.

/** formatOMR renders a baisa value as "OMR 12.345". See console/lib/currency.ts. */
export function formatOMR(baisa: number | null | undefined, opts: { signed?: boolean } = {}): string {
  const n = typeof baisa === 'number' && isFinite(baisa) ? baisa : 0;
  const omr = n / 1000;
  const formatted = Math.abs(omr).toFixed(3);
  if (opts.signed) {
    if (n > 0) return `+OMR ${formatted}`;
    if (n < 0) return `-OMR ${formatted}`;
  } else if (n < 0) {
    return `-OMR ${formatted}`;
  }
  return `OMR ${formatted}`;
}
