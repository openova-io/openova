import {
  parseRateLimitBody,
  rateLimitMessage,
  retryAfterSeconds,
  type HeaderBag,
} from './rateLimitNotice';
import {
  baisaFromMicro,
  creditShortMessage,
  currencyCode,
  voucherProblemFromReason,
  voucherProblemMessage,
  type Credits,
  type Voucher,
  type VoucherProblem,
} from './checkoutPaymentGate';
import { CREDIT_CURRENCY } from './currency';
import { forgetVoucherCodes } from './checkoutAttempt';
import { signInRefusalMessage, signInUnansweredMessage } from './checkoutSignIn';
import { endBothSessions } from './signOut';

const API_BASE = '/api';

let refreshing: Promise<void> | null = null;

// Dispatched whenever the marketplace auth state changes (login, logout,
// token refresh, active-org switch). Components in the same tab cannot rely
// on the native `storage` event — it only fires for cross-tab writes — so
// they listen for this custom event instead.
export const AUTH_CHANGED_EVENT = 'org-auth-changed';

export function notifyAuthChanged(): void {
  if (typeof window === 'undefined') return;
  window.dispatchEvent(new Event(AUTH_CHANGED_EVENT));
}

export function setAuthTokens(token: string, refreshToken: string): void {
  localStorage.setItem('org-token', token);
  localStorage.setItem('org-refresh-token', refreshToken);
  notifyAuthChanged();
}

export function setActiveOrg(orgId: string): void {
  localStorage.setItem('org-active-org', orgId);
  notifyAuthChanged();
}

/**
 * Persist the active tenant's slug. The slug is the leftmost label of the
 * per-tenant console hostname (`console.<slug>.<sov-fqdn>` — TBD-V10
 * #2001 / TBD-A67 PR #1993). The marketplace runs ONE process for ALL
 * tenants on a Sovereign, so the slug can only be threaded into the
 * console redirect by stamping it client-side at the moment the tenant
 * becomes active (post-createTenant, at the credit-settled checkout).
 *
 * `src/lib/config.ts::ACTIVE_ORG_SLUG_KEY` is the canonical key; we
 * duplicate the literal string here ONLY to keep this module free of a
 * circular import (config.ts already imports from elsewhere via Layout/
 * components and we want api.ts to remain dependency-free).
 */
export function setActiveOrgSlug(slug: string): void {
  if (!slug) return;
  localStorage.setItem('org-active-org-slug', slug);
  notifyAuthChanged();
}

/**
 * #4176 — persist the Org's SERVER-AUTHORITATIVE console host
 * (`console.<slug>.<parentDomain>`, e.g. console.demo.omani.works) so
 * `deriveConsoleURL` redirects to the chosen pool domain instead of
 * re-deriving `console.<slug>.<marketplace-host-domain>` (which on
 * marketplace.omantel.biz is the Sovereign domain → console.<slug>.omantel.biz,
 * an unreachable host that breaks every org creation). Canonical key:
 * `src/lib/config.ts::ACTIVE_CONSOLE_HOST_KEY`.
 */
export function setActiveOrgConsoleHost(host: string): void {
  if (!host) return;
  localStorage.setItem('org-active-console-host', host.trim().toLowerCase());
  notifyAuthChanged();
}

async function request<T>(path: string, opts?: RequestInit): Promise<T> {
  const token = localStorage.getItem('org-token');
  const headers: Record<string, string> = {
    ...(opts?.headers as Record<string, string> | undefined),
    'Content-Type': 'application/json',
    ...(token ? { Authorization: `Bearer ${token}` } : {}),
  };
  const res = await fetch(`${API_BASE}${path}`, { ...opts, headers });
  if (res.status === 401 && token && path !== '/auth/refresh') {
    // Try to refresh the token once, then retry the original request.
    await refreshSession(token);
    const newToken = localStorage.getItem('org-token');
    if (newToken && newToken !== token) {
      const retryHeaders: Record<string, string> = {
        ...headers,
        Authorization: `Bearer ${newToken}`,
      };
      const retry = await fetch(`${API_BASE}${path}`, { ...opts, headers: retryHeaders });
      if (!retry.ok) {
        const body = await retry.text();
        throw requestError(retry.status, body, retry.headers);
      }
      return retry.json();
    }
  }
  if (!res.ok) {
    const body = await res.text();
    throw requestError(res.status, body, res.headers);
  }
  return res.json();
}

/**
 * A 429 raised anywhere in the funnel. Carries the server's own retry window so
 * a caller can decide what to do with a THROTTLE specifically, instead of having
 * to pattern-match the customer-facing string. `message` is that customer-facing
 * string, because most callers do just surface `e.message`.
 */
export class RateLimitError extends Error {
  readonly status = 429;
  readonly retryAfterSec: number;
  constructor(message: string, retryAfterSec: number) {
    super(message);
    this.name = 'RateLimitError';
    this.retryAfterSec = retryAfterSec;
  }
}

/**
 * #5634 (UAT row 92): callers surface `e.message` straight to the customer
 * (CheckoutStep puts it in `provisionError`), so a throttled checkout used to
 * read as a raw status code joined to a raw JSON blob. A 429 becomes the plain
 * wait-and-retry notice instead, carrying the server's own retry window from
 * whichever place the response put it — the `Retry-After` header (what the
 * gateway/CDN sends) or the body's `retry_after` (what our services send).
 *
 * Billing's refusal of an order the customer's credit does not cover —
 * `402 {"error":"insufficient-credit","missing_micro":n,"currency":c}` — becomes
 * a sentence that names the missing amount, and its refusal of the order's code
 * — `400 {"error":"invalid promo code: <reason>"}` — the reason in words.
 *
 * Every other status keeps the existing `<status>: <body>` shape ON PURPOSE:
 * `CheckoutStep.svelte` matches on it (`msg.startsWith('409')` at the
 * slug-collision retry), so this shape is load-bearing, not incidental.
 */
export function requestErrorMessage(status: number, body: string, headers?: HeaderBag): string {
  if (status === 429) return rateLimitMessage(parseRateLimitBody(body), 'checkout', headers);
  const short = status === 402 ? insufficientCredit(body) : null;
  if (short) return creditShortMessage(short.missingBaisa, short.currency);
  const problem = status === 400 ? voucherProblemOf(body) : null;
  if (problem !== null) return `${voucherProblemMessage(problem)} The order was not placed.`;
  return `${status}: ${body}`;
}

/**
 * Billing settles an order from credit only (balance plus the order's voucher)
 * and refuses a shortfall with 402 `insufficient-credit`, naming the exact
 * missing amount in millionths of the offer's currency: what is missing AFTER the
 * voucher sent with the order, which is rolled back with it. Carries that amount
 * in thousandths, the storefront's unit; `message` is the customer-facing sentence.
 */
export class InsufficientCreditError extends Error {
  readonly status = 402;
  readonly missingBaisa: number;
  readonly currency: string;
  constructor(message: string, missingBaisa: number, currency: string) {
    super(message);
    this.name = 'InsufficientCreditError';
    this.missingBaisa = missingBaisa;
    this.currency = currency;
  }
}

/** Billing refused the order because its code cannot be redeemed. Nothing was written. */
export class VoucherRefusedError extends Error {
  readonly status = 400;
  readonly problem: VoucherProblem;
  constructor(message: string, problem: VoucherProblem) {
    super(message);
    this.name = 'VoucherRefusedError';
    this.problem = problem;
  }
}

/** Any other refused request: the `<status>: <body>` message, with both parts readable. */
export class RequestError extends Error {
  readonly status: number;
  readonly body: string;
  constructor(message: string, status: number, body: string) {
    super(message);
    this.name = 'RequestError';
    this.status = status;
    this.body = body;
  }
}

/** The platform cannot use the address that was typed; `message` is the sentence for the customer. */
export class AddressRefusedError extends Error {
  readonly status = 400;
  constructor(message: string) {
    super(message);
    this.name = 'AddressRefusedError';
  }
}

/** The sentence of a 400 `email-invalid` answer, or null when the body is anything else. */
function addressRefusalOf(body: string): string | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return null;
  }
  const { error, detail } = (parsed ?? {}) as { error?: unknown; detail?: unknown };
  return error === 'email-invalid' && typeof detail === 'string' && detail ? detail : null;
}

const INVALID_PROMO_PREFIX = 'invalid promo code: ';

/** Why billing refused the code, from its 400 body; null when the 400 is about anything else. */
function voucherProblemOf(body: string): VoucherProblem | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return null;
  }
  const error = (parsed as { error?: unknown } | null)?.error;
  if (typeof error !== 'string' || !error.startsWith(INVALID_PROMO_PREFIX)) return null;
  return voucherProblemFromReason(error.slice(INVALID_PROMO_PREFIX.length));
}

/**
 * The shortfall from a 402 body of billing's insufficient-credit shape, or null
 * when the body is anything else (that 402 then keeps the `<status>: <body>`
 * shape: the storefront does not guess at an amount). A billing that names no
 * currency counts in CREDIT_CURRENCY.
 */
function insufficientCredit(body: string): { missingBaisa: number; currency: string } | null {
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== 'object') return null;
  const { error, missing_micro, currency } = parsed as { error?: unknown; missing_micro?: unknown; currency?: unknown };
  if (error !== 'insufficient-credit') return null;
  if (typeof missing_micro !== 'number' || !Number.isFinite(missing_micro) || missing_micro <= 0) return null;
  return { missingBaisa: baisaFromMicro(missing_micro), currency: typeof currency === 'string' && currency ? currency : CREDIT_CURRENCY };
}

function requestError(status: number, body: string, headers?: HeaderBag): Error {
  const message = requestErrorMessage(status, body, headers);
  if (status === 429) {
    return new RateLimitError(message, retryAfterSeconds(parseRateLimitBody(body), headers));
  }
  const short = status === 402 ? insufficientCredit(body) : null;
  if (short) return new InsufficientCreditError(message, short.missingBaisa, short.currency);
  const problem = status === 400 ? voucherProblemOf(body) : null;
  if (problem !== null) return new VoucherRefusedError(message, problem);
  const refusal = status === 400 ? addressRefusalOf(body) : null;
  if (refusal !== null) return new AddressRefusedError(refusal);
  return new RequestError(message, status, body);
}

/**
 * #5634 sibling: a refresh that fails must only end the session when the server
 * actually REJECTED the credentials. This used to clear the tokens on ANY
 * non-ok status and on any network error, so a 429 — which is exactly what a
 * rapid-retry storm produces, i.e. UAT row 92's own scenario — silently signed
 * the customer out mid-checkout. So did a 503 during a rolling restart. Both are
 * recoverable; only 401/403 mean "these credentials are no longer good".
 */
function isAuthRejection(status: number): boolean {
  return status === 401 || status === 403;
}

function clearAuthTokens(): void {
  localStorage.removeItem('org-token');
  localStorage.removeItem('org-refresh-token');
  forgetVoucherCodes(); // the session is over, as at sign-out
  notifyAuthChanged();
}

/**
 * Renew the session with the stored refresh token; callers at the same time
 * share one renewal, because the server spends the refresh token on use.
 * `refused` is the token that is no longer good. Never throws: read
 * `org-token` afterwards.
 */
export function refreshSession(refused: string | null = localStorage.getItem('org-token')): Promise<void> {
  if (!refreshing) {
    refreshing = renewSession(refused).finally(() => { refreshing = null; });
  }
  return refreshing;
}

// Every page of the storefront shares one stored session, and the server
// accepts a refresh token once. So one page renews at a time (ACC-642): the
// others wait for the browser's lock and then find the session renewed, or
// ended, by the page before them. A browser without Web Locks renews without
// waiting; tryRefresh then still never ends a session that another page
// renewed meanwhile.
async function renewSession(refused: string | null): Promise<void> {
  const renew = async () => {
    const stored = localStorage.getItem('org-token');
    if (stored && stored !== refused) return;
    await tryRefresh();
  };
  const locks = typeof navigator === 'undefined' ? undefined : navigator.locks;
  if (!locks) return renew();
  try {
    await locks.request('org-session-renewal', renew);
  } catch {
    // The browser gave no lock: the session stays as it is, as after a
    // renewal that did not get through.
  }
}

async function tryRefresh(): Promise<void> {
  const rt = localStorage.getItem('org-refresh-token');
  if (!rt) {
    forgetVoucherCodes(); // refused and nothing to renew it with: over as well
    return;
  }
  try {
    const res = await fetch(`${API_BASE}/auth/refresh`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ refresh_token: rt }),
    });
    if (res.ok) {
      const data = await res.json();
      setAuthTokens(data.token, data.refresh_token);
    } else if (isAuthRejection(res.status) && localStorage.getItem('org-refresh-token') === rt) {
      clearAuthTokens();
    }
    // Any other status (429, 5xx) is transient: keep the session and let the
    // caller surface the original failure so the customer can retry.
  } catch {
    // Network error — transient by definition. Keep the session.
  }
}

export const getApps = async (): Promise<App[]> => {
  // Marketplace storefront sees only Published=true (operator-curated)
  // AND System=false AND Deployable=true. The catalog service enforces
  // the three-predicate filter server-side via ?published=true (#710).
  // The Sovereign-console operator view hits /catalog/apps without the
  // query param to get every app for the per-row publish toggle.
  const raw = await request<any[]>('/catalog/apps?published=true');
  return raw.map(a => ({
    id: a.id, name: a.name, slug: a.slug, tagline: a.tagline || '',
    description: a.description || a.tagline || '',
    category: a.category || '', icon: a.icon || a.name[0], color: a.icon_bg || a.color || '#3b82f6',
    logo: appLogos[a.slug] || '',
    free: a.free ?? true, featured: a.featured, popular: a.popular,
    features: a.features || [],
    website: a.website || '',
    license: a.license || '',
    dependencies: a.dependencies || [],
    system: a.system ?? false,
    kind: (a.kind as 'business' | 'service') || (a.system ? 'service' : 'business'),
    shareable: a.shareable ?? false,
    deployable: a.deployable ?? false, // #102 — must carry through to template
    // TBD-V18 (#2026) — surface ConfigSchema so AppDetail renders
    // per-instance tunables (replicas/disk/backup for Postgres-backed
    // bundles, etc.). Go store carries this as `config_schema` (per
    // store.App.ConfigSchema bson tag); wire shape matches
    // store.ConfigField exactly. Empty list when the catalog has no
    // tunables for the app (omitempty on the Go side).
    configSchema: Array.isArray(a.config_schema)
      ? (a.config_schema as ConfigField[])
      : [],
  }));
};
export const getIndustries = async (): Promise<Industry[]> => {
  const raw = await request<any[]>('/catalog/industries');
  return raw.map(i => ({
    id: i.id, name: i.name, icon: i.emoji || i.icon || '',
    app_ids: i.suggested_apps || i.app_ids || [],
  }));
};

// Auth
// `expires_in_sec` is the code's real TTL, reported so the sign-in page can
// state it instead of hardcoding a number that drifts (UAT row 84). Optional:
// a server predating the field simply omits it and the client falls back.
export const sendMagicLink = (email: string) =>
  codeRequest<{ message: string; expires_in_sec?: number }>('/auth/magic-link', { email }, 'code-request');

export const verifyMagicLink = (email: string, code: string) =>
  codeRequest<AuthResponse>('/auth/verify', { email, code }, 'code-entry');

/** What the sign-in page says when the code was not sent: the sentences of codeRequest. */
export function sendCodeProblem(e: unknown): string {
  if (e instanceof RateLimitError || e instanceof AddressRefusedError || e instanceof RequestError) return e.message;
  return signInUnansweredMessage('code-request');
}

// Every refusal on the two sign-in code routes reaches the customer as a
// sentence, never as a status code or a raw answer.
async function codeRequest<T>(path: string, body: Record<string, string>, subject: 'code-request' | 'code-entry'): Promise<T> {
  try {
    return await request<T>(path, { method: 'POST', body: JSON.stringify(body) });
  } catch (e) {
    if (e instanceof RateLimitError) {
      throw new RateLimitError(rateLimitMessage({ retry_after: e.retryAfterSec }, subject), e.retryAfterSec);
    }
    if (e instanceof AddressRefusedError) throw e; // its message is the server's own sentence
    if (e instanceof RequestError) {
      throw new RequestError(signInRefusalMessage(e.status, e.body, subject), e.status, e.body);
    }
    throw new Error(signInUnansweredMessage(subject));
  }
}

export const getMe = async (): Promise<User> => {
  const data = await request<{ user: User }>('/auth/me');
  return data.user;
};

export const getGoogleAuthUrl = (redirectUri: string) =>
  request<{ url: string }>(`/auth/google?redirect_uri=${encodeURIComponent(redirectUri)}`);

export const googleCallback = (code: string, redirectUri: string) =>
  request<AuthResponse>('/auth/google/callback', {
    method: 'POST',
    body: JSON.stringify({ code, redirect_uri: redirectUri }),
  });

export const refreshToken = (token: string) =>
  request<AuthResponse>('/auth/refresh', {
    method: 'POST',
    body: JSON.stringify({ refresh_token: token }),
  });

/** Ends both sessions on the server; throws, and keeps the tokens, when one was not ended. */
export async function logout(): Promise<void> {
  await endBothSessions(API_BASE, localStorage.getItem('org-token'), localStorage.getItem('org-refresh-token'));
  localStorage.removeItem('org-token');
  localStorage.removeItem('org-refresh-token');
  localStorage.removeItem('org-active-org');
  localStorage.removeItem('org-active-org-slug');
  localStorage.removeItem('org-active-console-host'); // #4176
  localStorage.removeItem('org-cart');
  localStorage.removeItem('org-checkout-tenant');
  localStorage.removeItem('org-checkout-tenant-slug');
  // An order without an answer stays (lib/checkoutAttempt.ts, kept per customer):
  // forgotten here, the same customer would pay it again after signing in. A
  // voucher code does not stay.
  forgetVoucherCodes();
  for (let i = localStorage.length - 1; i >= 0; i--) {
    const k = localStorage.key(i);
    if (k && k.startsWith('org-tenant:')) localStorage.removeItem(k);
  }
  notifyAuthChanged();
}

// Every order names the offer package it buys. Billing refuses an order whose
// plan is not a package of the offer, so a body without `package_sku` is never
// sent: the three order calls below reject it before any request leaves.
export const NO_PACKAGE_MESSAGE = 'No package is chosen. Please choose a package before you order.';

function packageSkuOf(data: { package_sku?: string }): string {
  return typeof data.package_sku === 'string' ? data.package_sku.trim() : '';
}

// Tenant
export const createTenant = async (data: CreateTenantRequest): Promise<Tenant> => {
  if (!packageSkuOf(data)) throw new Error(NO_PACKAGE_MESSAGE);
  return request<Tenant>('/tenant/orgs', {
    method: 'POST',
    body: JSON.stringify(data),
  });
};

export const getMyOrgs = () => request<Tenant[]>('/tenant/orgs');

export const getOrg = (id: string) => request<Tenant>(`/tenant/orgs/${encodeURIComponent(id)}`);

const BEFORE_PAYMENT = 'before-payment';
const correctedKey = (id: string) => `org-owner-corrected:${id}`;

/** The server's own sentence in the body of a refusal, else the given one. */
function sentenceOf(body: string, otherwise: string): string {
  let sentence: unknown;
  try { sentence = JSON.parse(body)?.error; } catch { /* not JSON: the other sentence */ }
  return typeof sentence === 'string' && sentence ? sentence : otherwise;
}

/**
 * Proves the mailbox of an address with the code mailed to it, and gives the
 * proof: a session of that address. This browser stays signed in as it is, so
 * the call goes past `request`, which would send and renew its own session.
 */
export async function proveAddress(address: string, code: string): Promise<string> {
  const post = (path: string, body: object) => fetch(`${API_BASE}${path}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  const failed = 'The code could not be checked just now. Please try again.';
  const res = await post('/auth/verify', { email: address, code }).catch(() => null);
  if (!res) throw new Error(failed);
  if (!res.ok) throw new Error(sentenceOf(await res.text(), failed));
  const session = (await res.json()) as AuthResponse;
  // Only the short-lived token is needed: end the rest, best-effort.
  void post('/auth/logout', { refresh_token: session.refresh_token }).catch(() => {});
  return session.token;
}

/**
 * Replaces the address of an order that the sign-in does not take, with the
 * proof of the new mailbox. The order goes on by itself, and nothing is paid
 * again. A refusal is thrown with the server's own sentence.
 */
export async function correctOwnerEmail(id: string, address: string, proof: string): Promise<Tenant> {
  let org: Tenant;
  try {
    org = await request<Tenant>(`/tenant/orgs/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: JSON.stringify({ owner_email: address, owner_email_proof: proof }),
    });
  } catch (e) {
    if (!(e instanceof RequestError)) throw e;
    throw new Error(sentenceOf(e.body, 'The address could not be changed just now. Please try again.'));
  }
  // The mark of the launch the correction started. An order that still waits
  // for its payment is launched for the first time, without a mark.
  const mark = org.launch_run || BEFORE_PAYMENT;
  try { localStorage.setItem(correctedKey(id), mark); } catch { /* storage blocked: the console asks for a sign-in either way */ }
  return org;
}

/**
 * True when the order's address was corrected here: this browser's session
 * still names the old one, so the console is opened with its own sign-in.
 */
export function ownerEmailCorrected(id: string): boolean {
  try { return localStorage.getItem(correctedKey(id)) !== null; } catch { return false; }
}

/** The mark of the launch that the correction made here started, or '' when it started none. */
export function correctedLaunchRun(id: string): string {
  try {
    const mark = localStorage.getItem(correctedKey(id));
    return mark && mark !== BEFORE_PAYMENT ? mark : '';
  } catch { return ''; }
}

export const checkSlug = (slug: string) =>
  request<{ available: boolean }>(`/tenant/check-slug/${encodeURIComponent(slug)}`);

// The domains this installation makes customer addresses under, its default
// first: a file the chart mounts into the storefront's own web server, from the
// values the tenant and provisioning services judge an order by.
export const getPoolDomains = async (): Promise<{ domains: string[] }> => {
  const res = await fetch('/order-domains.json');
  if (!res.ok) throw new RequestError('the domains could not be read', res.status, await res.text());
  return res.json();
};

// Billing
// `idempotencyKey` names the checkout attempt (lib/checkoutAttempt.ts): billing
// pays a request once per key and gives a repeat the first one's answer.
export const createCheckout = async (data: CheckoutRequest, idempotencyKey?: string): Promise<CheckoutResponse> => {
  if (!packageSkuOf(data)) throw new Error(NO_PACKAGE_MESSAGE);
  return request<CheckoutResponse>('/billing/checkout', {
    method: 'POST',
    ...(idempotencyKey ? { headers: { 'Idempotency-Key': idempotencyKey } } : {}),
    body: JSON.stringify(data),
  });
};

// Asks whether this customer already ordered this purchase, from any tab or
// device, and writes nothing. "Yes" rejects like the order itself would
// (alreadyOrdered in lib/checkoutAttempt.ts).
export const askWhetherOrdered = (purchase: PurchaseContent) =>
  request<{ already_ordered: false }>('/billing/checkout', {
    method: 'POST',
    body: JSON.stringify({ ...purchase, asks_only: true }),
  });

// #6971 — price a cart WITHOUT creating an order. Public (no session): the
// /review and /checkout pages render every figure in their totals from this
// answer — the same pricing seam `POST /billing/checkout` bills through — so
// the package table, the review, the checkout and the receipt show one
// number and the storefront sums no money itself. A 422 (an add-on the
// chosen package does not offer) and a 503 (price book unreadable) reject,
// with the server's message.
export const getQuote = async (data: QuoteRequest): Promise<QuoteResponse> => {
  if (!packageSkuOf(data)) throw new Error(NO_PACKAGE_MESSAGE);
  return request<QuoteResponse>('/billing/quote', {
    method: 'POST',
    body: JSON.stringify(data),
  });
};

// #85 — canonicalise on baisa at the API boundary. The billing service now
// emits both legacy `credit_omr` (whole OMR) and `credit_baisa` (canonical
// baisa), and likewise for each ledger entry. We normalise to baisa here so
// the rest of the marketplace never has to think about the unit.
export type CreditEntry = {
  id: string;
  amount_baisa: number;
  currency: string;
  reason: string;
  created_at: string;
};
/**
 * `credits` is the credit in each currency, and each of the `entries` is in its
 * own. A billing that does not name the currencies has CREDIT_CURRENCY only.
 */
export type CreditBalance = { credits: Credits; entries: CreditEntry[] };

export const getCreditBalance = async (): Promise<CreditBalance> => {
  const raw = await request<{
    credit_baisa?: number;
    credit_omr?: number;
    credits?: Array<{ currency: string; credit_baisa: number }>;
    entries?: Array<{ id: string; amount_baisa?: number; amount_omr?: number; currency?: string; reason: string; created_at: string }>;
  }>('/billing/balance');
  const credit_baisa = typeof raw.credit_baisa === 'number'
    ? raw.credit_baisa
    : Math.round((raw.credit_omr ?? 0) * 1000);
  const credits: Credits = raw.credits
    ? Object.fromEntries(raw.credits.map(c => [currencyCode(c.currency), c.credit_baisa]))
    : { [CREDIT_CURRENCY]: credit_baisa };
  const entries: CreditEntry[] = (raw.entries ?? []).map(e => ({
    id: e.id,
    currency: currencyCode(e.currency || CREDIT_CURRENCY),
    reason: e.reason,
    created_at: e.created_at,
    amount_baisa: typeof e.amount_baisa === 'number' ? e.amount_baisa : Math.round((e.amount_omr ?? 0) * 1000),
  }));
  return { credits, entries };
};

// Asks billing what a code is worth WITHOUT redeeming it (the redeem itself
// commits inside /billing/checkout), so checkout can count it before the order is
// sent. `usable` carries the code as billing stores it: the preview looks a code
// up in upper case, /billing/checkout exactly as sent, so the order must send
// this one. credit_omr is whole units of its currency; normalised to baisa per #85.
//
// 404 (unknown or retired) and 410 (inactive, or its redemption limit reached)
// are billing's answer that the code cannot be used: `refused`, with the reason.
// Every other failure THROWS — a 429 of the burst limiter (#5634), a 5xx, no
// network: we could not find out, which says nothing about the code.
export const redeemVoucherPreview = async (code: string): Promise<Voucher> => {
  try {
    const raw = await request<{ code: string; credit_omr?: number; credit_baisa?: number; currency?: string }>(
      '/billing/vouchers/redeem-preview',
      { method: 'POST', body: JSON.stringify({ code }) },
    );
    return {
      kind: 'usable',
      code: raw.code,
      creditBaisa: typeof raw.credit_baisa === 'number' ? raw.credit_baisa : Math.round((raw.credit_omr ?? 0) * 1000),
      currency: currencyCode(raw.currency || CREDIT_CURRENCY),
    };
  } catch (e) {
    if (e instanceof RequestError && e.status === 404) return { kind: 'refused', problem: 'unknown' };
    if (e instanceof RequestError && e.status === 410) return { kind: 'refused', problem: goneProblem(e.body) };
    throw e;
  }
};

/** A 410 preview still carries the voucher: `active` tells an inactive code from one at its limit. */
function goneProblem(body: string): VoucherProblem {
  try {
    const active = (JSON.parse(body) as { active?: unknown } | null)?.active;
    if (active === false) return 'inactive';
    if (active === true) return 'used-up';
  } catch {
    // Not billing's body: the reason is unknown, the refusal is not.
  }
  return 'other';
}

// Provisioning
export const getProvisionStatus = (id: string) =>
  request<Provision>(`/provisioning/status/${id}`);

/** An order that was paid back (billing's PaidBackOrder). paid_at is null while the money is on its way. */
export interface PaidBack {
  order_id: string;
  reason: string;
  paid_at: string | null;
  amount_micro_omr: number;
  currency: string;
  voucher_code?: string;
}

export const getPaidBack = (tenantId: string) =>
  request<PaidBack>(`/billing/tenants/${tenantId}/paid-back`);

export const getProvisionByTenant = (tenantId: string) =>
  request<Provision>(`/provisioning/tenant/${tenantId}`);

export const startProvisioning = (data: { tenant_id: string; order_id: string; plan_id: string; apps: string[]; subdomain: string }) =>
  request<Provision>('/provisioning/start', {
    method: 'POST',
    body: JSON.stringify(data),
  });

// Types
// ConfigField mirrors the Go `core/services/catalog/store/store.go`
// `ConfigField` struct (line 91) one-for-one. The wire JSON tag for
// each Go field is the lowercase form used here, e.g. Go's
// `Default any` ⇄ TS `default?: number | string | boolean`. The
// console renders one input widget per `type` —
//   - "int"    → <input type="number">  (min/max bound)
//   - "string" → <input type="text">
//   - "bool"   → <input type="checkbox">
//   - "enum"   → <select> populated from `options`
//   - "size"   → <input type="text">    (e.g. "10Gi", parsed downstream)
//
// `advanced` fields collapse behind an "Advanced" toggle (UI iteration
// follow-up; for now they render inline with an `advanced` badge so
// nothing is hidden from the operator). See TBD-V18 (#2026).
export interface ConfigField {
  key: string;
  label: string;
  type: 'int' | 'string' | 'bool' | 'enum' | 'size';
  default?: number | string | boolean;
  min?: number;
  max?: number;
  options?: string[];
  description?: string;
  advanced?: boolean;
}

export interface App {
  id: string;
  name: string;
  slug: string;
  tagline: string;
  description: string;
  category: string;
  icon: string;
  color: string;
  logo: string;
  free: boolean;
  featured?: boolean;
  popular?: boolean;
  features: string[];
  website: string;
  license: string;
  dependencies?: string[];
  system?: boolean;
  kind?: 'business' | 'service';
  shareable?: boolean;
  // deployable=false means the catalog lists the app but provisioning isn't
  // wired yet. Cards show a 'Coming soon' overlay, toggle is disabled.
  // See issue #102.
  deployable?: boolean;
  // TBD-V18 (#2026) — per-instance tunables (replicas / disk / backup
  // for Postgres-backed bundles, replicas / persistence for Redis,
  // etc.). Empty array when the catalog has no tunables for this app.
  // The customer's chosen values are persisted to
  // `CartState.appConfigs[slug]` (see cart.ts::setAppConfig) and
  // threaded into the install POST as `CreateTenantRequest.app_configs`
  // (TBD-V18-D follow-up to PR #2038).
  configSchema?: ConfigField[];
}

// GitHub org/user avatar URLs — reliable, CDN-backed, consistent sizing
const appLogos: Record<string, string> = {
  wordpress: 'https://github.com/WordPress.png?size=64',
  ghost: 'https://github.com/TryGhost.png?size=64',
  'stalwart-mail': 'https://github.com/stalwartlabs.png?size=64',
  'rocket-chat': 'https://github.com/RocketChat.png?size=64',
  nextcloud: 'https://github.com/nextcloud.png?size=64',
  twenty: 'https://github.com/twentyhq.png?size=64',
  umami: 'https://github.com/umami-software.png?size=64',
  medusa: 'https://github.com/medusajs.png?size=64',
  plane: 'https://github.com/makeplane.png?size=64',
  erpnext: 'https://github.com/frappe.png?size=64',
  invoiceshelf: 'https://github.com/InvoiceShelf.png?size=64',
  listmonk: 'https://github.com/knadh.png?size=64',
  'cal-com': 'https://github.com/calcom.png?size=64',
  gitea: 'https://github.com/go-gitea.png?size=64',
  'uptime-kuma': 'https://github.com/louislam.png?size=64',
  librechat: 'https://github.com/danny-avila.png?size=64',
  documenso: 'https://github.com/documenso.png?size=64',
  vaultwarden: 'https://github.com/dani-garcia.png?size=64',
  bookstack: 'https://github.com/BookStackApp.png?size=64',
  formbricks: 'https://github.com/formbricks.png?size=64',
  dify: 'https://github.com/langgenius.png?size=64',
  openclaw: 'https://github.com/openclaw.png?size=64',
  chatwoot: 'https://github.com/chatwoot.png?size=64',
  postiz: 'https://github.com/gitroomhq.png?size=64',
  nocodb: 'https://github.com/nocodb.png?size=64',
  'jitsi-meet': 'https://github.com/jitsi.png?size=64',
  immich: 'https://github.com/immich-app.png?size=64',
};

export interface Industry {
  id: string;
  name: string;
  icon: string;
  app_ids: string[];
}

export interface AddOn {
  id: string;
  name: string;
  slug: string;
  tagline: string;
  icon: string;
  monthly_price: number;
  included: boolean;
  // #6971 — set only on an add-on that comes from the BSS package document
  // (packages.ts::funnelAddonsFor), where `id` is the BSS add-on SKU: the
  // muted "Included from XL" up-sell line the Add-ons step shows under it.
  hint?: string;
  // The feature's icon from the BSS document (validated and resolved by
  // packages.ts::parseIcon). Absent when the document publishes none — the
  // step then shows no icon at all; nothing is looked up by key.
  image?: { src: string; alt: string; bg?: string };
  // #6971 — a catalog add-on that is an application the Sovereign installs
  // (CrowdSec, Trivy, Loki) rather than a commercial
  // entitlement; listed with the applications, never beside a price.
  app?: boolean;
}

export interface User {
  id: string;
  email: string;
  name: string;
}

export interface AuthResponse {
  token: string;
  refresh_token: string;
  user: User;
}

export interface CreateTenantRequest {
  slug: string;
  name: string;
  plan_id: string;
  apps: string[];
  addons: string[];
  // #4176/#4179 — the org-pool parent apex the customer chose at the
  // /addons step (e.g. "omani.works"). The tenant-service composes the
  // per-Org console host `console.<slug>.<parent_domain>` and returns it as
  // the response `console_host`, which CheckoutStep persists + uses for the
  // post-checkout redirect. WITHOUT sending this, the server has no idea
  // which pool domain the Org is on, returns no console_host, and the client
  // falls back to splicing the slug onto the marketplace host —
  // console.<slug>.omantel.biz on the production Sovereign, an unreachable
  // host that breaks EVERY org-create. Optional so single-domain Sovereigns
  // (marketplace ON the pool domain) keep working via the host-splice path.
  parent_domain?: string;
  // TBD-V18-D follow-up to PR #2038 — per-instance configSchema
  // values, keyed by app slug. Optional so legacy clients (older cart
  // shape, machine-to-machine callers) keep working unchanged. Wire
  // mirror of `store.Tenant.AppConfigs` (bson:"app_configs"). The
  // backend tenant-service decodes via the same JSON tag and
  // round-trips on the `tenant.created` event payload — see
  // `tenant_created_wire_test.go`.
  app_configs?: Record<string, Record<string, number | string | boolean>>;
  // #4956 — when true, the tenant-service persists the Org shell but does NOT
  // fire the provisioning triggers (Organization CR, cart-install).
  // The Org stays `pending_payment` until billing settlement launches it, so a
  // checkout that is refused (a bad voucher, credit short of the order) can never leave a
  // provisioned Org with no purchased apps behind. The funnel checkout sets
  // this; omitting it preserves the immediate-launch behaviour for every other
  // caller.
  defer_launch?: boolean;
  // The offer package the Organization buys (`plan.m`), always sent: BSS
  // attaches the Organization's platform Source to it. `plan_id` is its tail
  // (`m`), the size provisioning reads.
  package_sku: string;
}

export interface Tenant {
  id: string;
  slug: string;
  name: string;
  plan_id: string;
  apps: string[];
  status: string;
  owner_id?: string;
  // #4176 — server-authoritative console host: `console.<slug>.<parentDomain>`
  // (e.g. console.demo.omani.works). Derived server-side from the Org's chosen
  // pool parent domain; the client MUST use this for the post-checkout redirect
  // rather than re-deriving from the marketplace host (which on a Sovereign whose
  // marketplace runs on the Sovereign domain yields the wrong, unreachable host).
  console_host?: string;
  parent_domain?: string;
  /** The sentence of an order that waits for another address of its owner (correctOwnerEmail). */
  owner_email_problem?: string;
  /** The mark of the launch the order is in; a later launch has a greater one, the first none. */
  launch_run?: string;
  /** Its order is paid and it is not installed yet. */
  paid_not_installed?: boolean;
}

export interface CheckoutRequest {
  plan_id: string;
  apps: string[];
  addons: string[];
  tenant_id: string;
  promo_code?: string;
  // #5104 facet B — BCP topology chosen on /bcp, canonical vocabulary
  // ('single-region' | 'active-hot-standby'). Billing prices the
  // hot-standby surcharge server-side; omitting it bills single-region.
  topology?: string;
  // The offer package the order buys (`plan.m`), always sent; `plan_id` is
  // its tail. Billing prices the plan from this package and every add-on SKU
  // in `addons` (`addon.backup`) from the package's feature cell (optional →
  // its price, included → 0 and redundant, not offered / unknown → 422).
  package_sku: string;
  // #6971 — the grow choice (see OverageFields).
  overage_mode?: 'capped' | 'grow';
  grow_ceiling?: GrowCeilingBody;
  spend_limit_month?: string;
  // Asks what became of the Idempotency-Key and never pays.
  asks_only?: boolean;
  // The customer's own order of this same purchase that he was shown and wants
  // one more beside. Without it billing refuses the purchase as already ordered.
  besides_order?: string;
  // The quote the page showed when the customer pressed: its total, the currency
  // of it, and the version of the offer it was priced from (the usage of a grow
  // order is billed at that offer's rates). Billing takes the order only at
  // them, else it refuses with the new quote (changedTotal in
  // lib/checkoutAttempt.ts).
  expected_total_baisa?: number;
  expected_currency?: string;
  expected_offer_version?: number;
}

/** What is bought, without the Organization it is bought for and the price agreed to. */
export type PurchaseContent = Omit<CheckoutRequest, 'tenant_id' | 'promo_code' | 'expected_total_baisa' | 'expected_currency' | 'expected_offer_version'>;

/** A grow ceiling on the wire: each ≥ the package's allowance, ≤ its grow ceiling. */
export interface GrowCeilingBody {
  vcpu: number;
  memory_gb: number;
  disk_gb: number;
  bandwidth_mbps: number;
}

/**
 * #6971 — what happens when the Organization reaches its package. `capped`
 * (the default) keeps the package a hard limit; `grow` lets it grow up to
 * `grow_ceiling` (omitted = the package's own) with the usage above the
 * allowance billed after the month, bounded by `spend_limit_month` when set.
 */
export interface OverageFields {
  overage_mode?: 'capped' | 'grow';
  grow_ceiling?: GrowCeilingBody;
  spend_limit_month?: string;
}

/** The body `POST /billing/quote` prices — the checkout body minus the order. */
export interface QuoteRequest extends OverageFields {
  plan_id: string;
  apps?: string[];
  addons: string[];
  package_sku: string;
  topology?: string;
}

/** An overage rate the quote echoes (the document's `overage_rates[]` entry). */
export interface QuoteOverageRate {
  key: string;
  sku: string;
  unit: string;
  price_month: string;
}

/** One priced add-on (a BSS `addon.*` SKU or a catalog add-on id). */
export interface QuoteLine {
  sku: string;
  name: string;
  /** Monthly price in baisa. 0 when `redundant`. */
  amount_baisa: number;
  /** The chosen package already includes this feature; kept so the receipt shows the tick. */
  redundant?: boolean;
}

/**
 * The server-priced cart. `price_source` is "bss:<price_book>@<prices_as_of>"
 * when priced from the BSS packages document (the order carried a package
 * sku) or "catalog". `amount_baisa` is the exact total; `amount_omr` the
 * whole-OMR view the credit ledger settles in.
 */
export interface QuoteResponse {
  currency: string;
  price_source: string;
  /** Billing's quote names it; one read from the published document does not. */
  offer_version?: number;
  package_sku?: string;
  plan_id?: string;
  plan_amount_baisa: number;
  topology: string;
  topology_amount_baisa: number;
  lines: QuoteLine[];
  amount_baisa: number;
  amount_omr: number;
  /** #6971 — echoed: the mode priced, the ceiling it carries, the rates the usage is billed at. */
  overage_mode?: 'capped' | 'grow';
  grow_ceiling?: GrowCeilingBody;
  spend_limit_month?: string;
  overage_rates?: QuoteOverageRate[];
}

// #6971 — the checkout response carries the priced lines the order row
// persisted (the QuoteResponse fields), so the receipt shows what was billed.
// Billing settles from credit only: a success always reads paid_by_credit, and
// a shortfall is a 402 (InsufficientCreditError), never a payment session.
export interface CheckoutResponse extends Partial<QuoteResponse> {
  order_id?: string;
  paid_by_credit?: boolean;
  credit_balance?: number;
}

export interface Provision {
  id: string;
  tenant_id: string;
  // pending | provisioning | completed | failed (store.Provision.Status).
  status: string;
  steps: ProvisionStep[];
  // The mark of the launch this record watches (Tenant.launch_run).
  launch_run?: string;
  // 0-100 rollup the provisioning service stamps as steps complete
  // (store.Provision.Progress). Optional so older payloads still decode.
  progress?: number;
}

export interface ProvisionStep {
  name: string;
  // pending | running | completed | failed (store.ProvisionStep.Status).
  status: string;
  // Human-readable detail the workflow attaches on completion/failure
  // (store.ProvisionStep.Message) — e.g. the reason a stage failed.
  message?: string;
  // The application of this step was left out (the message says why) and the
  // launch goes on without it, whatever the status says.
  left_out?: boolean;
  started_at?: string;
  // Wire field is `done_at` (store.ProvisionStep.DoneAt) — NOT completed_at.
  // The operator console (core/console) already decodes done_at; the
  // marketplace type was drifted and is corrected here so the launch
  // interstitial reads the real field.
  done_at?: string;
}
