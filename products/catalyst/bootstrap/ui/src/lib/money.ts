/** The currency of credit that names none (store.CreditCurrency, core/services/billing). */
export const CREDIT_CURRENCY = 'OMR'

/**
 * formatMoney: an amount with its currency's code and that currency's number
 * of decimals ("OMR 9.000", "USD 13.99").
 *
 * Billing counts thousandths of the unit in EVERY currency (13.990 USD is
 * 13990), so the scale never depends on the currency. An amount is never
 * rounded: a third decimal that is not zero is shown ("USD 13.995").
 */
export function formatMoney(thousandths: number, currency: string): string {
  const value = thousandths / 1000
  try {
    return new Intl.NumberFormat(undefined, {
      style: 'currency',
      currency,
      currencyDisplay: 'code',
      maximumFractionDigits: 3,
    }).format(value)
  } catch {
    // Not a currency code Intl takes: the amount is still shown in full.
    return `${currency} ${value.toFixed(3)}`
  }
}
