// handoverToken: the session token the launching page hands to the console
// (BSS-610).
//
// An access token lives 15 minutes (core/services/auth/handlers/handlers.go,
// issueTokens) and the console's /auth/org-handover refuses an expired one.
// The page waits 6 to 8 minutes and longer, on top of the time the customer
// already spent in the checkout, so the token it was opened with can be
// expired when the console answers. It is therefore renewed at the forward,
// with the refresh token the storefront holds; that refresh token never
// leaves the storefront's own origin.

/** A token that ends within this time does not survive the navigation. */
const MARGIN_MS = 60_000;

interface Claims {
  sub?: string;
  exp?: number;
}

/** The claims of a JWT, unverified (the console verifies them), or null. */
function claimsOf(token: string): Claims | null {
  try {
    const body = token.split('.')[1].replace(/-/g, '+').replace(/_/g, '/');
    return JSON.parse(atob(body)) as Claims;
  } catch {
    return null;
  }
}

/** Whether the token is known to end before `now` plus the margin. */
function ends(token: string, now: number): boolean {
  const exp = claimsOf(token)?.exp;
  return typeof exp === 'number' && exp * 1000 <= now + MARGIN_MS;
}

/**
 * The token to hand over: the one the page was opened with while it is valid,
 * else the storefront's session, renewed when that one ends too. Only a token
 * of the same person is taken: another account signed in from a second tab
 * must not enter this console. Null when no valid token can be had.
 */
export async function handoverToken(
  handed: string,
  stored: () => string | null,
  renew: () => Promise<void>,
  now: () => number = Date.now,
): Promise<string | null> {
  if (!ends(handed, now())) return handed;
  const person = claimsOf(handed)?.sub;
  const same = (token: string | null): token is string => !!token && claimsOf(token)?.sub === person;
  const held = stored();
  if (same(held) && !ends(held, now())) return held;
  await renew();
  // A token that was just issued is valid whatever this device's clock says.
  const renewed = stored();
  return same(renewed) && renewed !== held ? renewed : null;
}
