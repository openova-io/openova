// checkoutAttempt.ts — the idempotency key of one checkout attempt.
//
// Billing pays a checkout once per `Idempotency-Key` and answers a repeat with
// the first request's answer. The key therefore has to outlive everything that
// can hide that answer: a lost connection, a gateway error, a reloaded page. It
// is stored with the purchase it was made for and used again for exactly that
// purchase; another cart, voucher or customer gets a new key, and an answered
// checkout ends the attempt.

const STORE_KEY = 'org-checkout-attempt'; // cleared by logout() in api.ts

function newKey(): string {
  // Not randomUUID: it exists only on https and localhost pages.
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join('');
}

/** The key for this purchase: the stored one if it was made for the same. */
export function checkoutAttemptKey(userId: string, purchase: object): string {
  const content = JSON.stringify([userId, purchase]);
  try {
    const stored = JSON.parse(localStorage.getItem(STORE_KEY) ?? 'null');
    if (stored?.content === content && typeof stored.key === 'string' && stored.key) return stored.key;
  } catch {
    // An unreadable entry is no attempt.
  }
  const key = newKey();
  localStorage.setItem(STORE_KEY, JSON.stringify({ key, content }));
  return key;
}

/** Billing answered with the paid order: the next purchase is a new attempt. */
export function endCheckoutAttempt(): void {
  localStorage.removeItem(STORE_KEY);
}
