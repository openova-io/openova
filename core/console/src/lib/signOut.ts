// signOut.ts: one sign-out for the two sessions a browser can hold, the one of
// the Organization services (tokens in this page's storage) and the one of the
// control plane (a cookie of the console host). The same file lies in the
// storefront, the Organization console and the admin page (signOut.test.ts
// holds them equal).

/** The parent serves its control plane under a prefix, every Sovereign at the root. */
const PARENT_APEX = ['openova', 'io'].join('.');

export const SIGN_OUT_FAILED =
  'You are still signed in: the server could not end your session. Please try again in a moment.';

/**
 * The address that ends the control plane's session, for a page of
 * `marketplace.<X>`, `<organization>.<X>` or `console.<X>`: always the console
 * of X. Null where no control plane stands beside the page (a development host).
 */
export function controlPlaneSessionURL(page: { protocol: string; host: string }): string | null {
  const host = page.host.toLowerCase();
  if (page.protocol !== 'https:' || !/^[a-z0-9-]+(\.[a-z0-9-]+)*\.[a-z][a-z0-9-]*$/.test(host)) return null;
  const zone = host.slice(host.indexOf('.') + 1);
  if (!zone.includes('.')) return null;
  return `https://console.${zone}${zone === PARENT_APEX ? '/sovereign' : ''}/api/v1/auth/session`;
}

/**
 * Ends both sessions on the server and throws when one of them was not ended.
 * The control plane goes first: until both are done the page keeps its tokens,
 * so that the person can try again.
 */
export async function endBothSessions(apiBase: string, token: string | null, refreshToken: string | null): Promise<void> {
  const calls: [string, RequestInit][] = [];
  const controlPlane = controlPlaneSessionURL(window.location);
  if (controlPlane) calls.push([controlPlane, { method: 'DELETE', credentials: 'include' }]);
  if (token || refreshToken) {
    calls.push([
      `${apiBase}/auth/logout`,
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', ...(token ? { Authorization: `Bearer ${token}` } : {}) },
        body: JSON.stringify({ refresh_token: refreshToken ?? '' }),
      },
    ]);
  }
  for (const [url, init] of calls) {
    const res = await fetch(url, init).catch(() => null);
    if (!res?.ok) throw new Error(SIGN_OUT_FAILED);
  }
}
