// The address a customer is sold: `<slug>.<domain>`.
//
// The domains come from the installation (/order-domains.json, the same
// list the tenant and provisioning services judge an order by), never from a
// list in this tree: a storefront that offered a domain its installation does
// not serve sold addresses that could not be made. What the customer chose is
// never replaced behind his back: a change carries the sentence that says so,
// and an order whose address cannot be made is refused before the payment.
import { checkSlug, getMe, getMyOrgs, getPoolDomains, RequestError } from './api';

export const ADDRESS_STRINGS = {
  loading: 'Reading the domains offered here…',
  empty: 'This installation offers no domains at the moment, so an address cannot be ordered. Please try again later.',
  unreadable: 'The domains offered here could not be read. Please try again.',
  retry: 'Try again',
  checkFailed: 'We could not check this address just now. It is checked again when you order.',
  tooShort: 'Subdomain must be at least 3 characters',
  yours: 'is held for you by your order that is not paid yet',
  movedTo: (from: string, to: string) =>
    `Addresses under ".${from}" are not offered here. Your address is now under ".${to}".`,
  notOffered: (tld: string) =>
    `Addresses under ".${tld}" are not offered here. Please change your address before you order.`,
  taken: (address: string) => `${address} is already taken. Please choose another name.`,
  paid: (address: string) =>
    `Your order for ${address} is already paid and waits for its installation. You do not need to pay again.`,
  heldUnder: (slug: string, tld: string) =>
    `You already hold "${slug}" under ".${tld}" from an order that is not paid yet. Choose that domain again, or another name.`,
  heldUnderGone: (slug: string) =>
    `You already hold "${slug}" from an order that is not paid yet, under a domain that is no longer offered. Choose another name.`,
  heldWithoutDomain: (slug: string) =>
    `You already hold "${slug}" from an order that is not paid yet and names no domain. Choose another name.`,
  changed: 'Your address changed since this page was opened. Check it, then press Purchase again.',
  notAsOrdered: (ordered: string, made: string) =>
    `You ordered ${ordered}, but the address prepared was ${made}. Nothing was charged. Please choose your address again.`,
  busy: 'Another change of this Organization is still running. Please wait a moment and try again.',
  paidNext: 'You do not need to pay again. Open your Organization to see how far it is.',
  openPaid: 'Open my Organization',
} as const;

/** The domains of the installation, as a page can show them. */
export type Pool =
  | { state: 'loading' }
  | { state: 'ready'; domains: string[] }
  | { state: 'empty' }
  | { state: 'error' };

export async function loadPool(): Promise<Pool> {
  try {
    const { domains } = await getPoolDomains();
    if (!Array.isArray(domains)) return { state: 'error' };
    return domains.length > 0 ? { state: 'ready', domains } : { state: 'empty' };
  } catch {
    return { state: 'error' };
  }
}

/**
 * The domain a picker starts with: the stored choice when it is served, else
 * the installation's first. A choice that had to be given up carries the
 * sentence that tells the customer.
 */
export function settleDomain(domains: string[], chosen: string): { tld: string; notice: string | null } {
  if (domains.includes(chosen)) return { tld: chosen, notice: null };
  const tld = domains[0] ?? '';
  return { tld, notice: chosen && tld ? ADDRESS_STRINGS.movedTo(chosen, tld) : null };
}

/** Why no address can be ordered from this pool under `tld`, or null. */
export function poolProblem(pool: Pool, tld: string): string | null {
  switch (pool.state) {
    case 'loading': return null;
    case 'empty': return ADDRESS_STRINGS.empty;
    case 'error': return ADDRESS_STRINGS.unreadable;
    case 'ready': return pool.domains.includes(tld) ? null : ADDRESS_STRINGS.notOffered(tld);
  }
}

export function normalizeSlug(s: string): string {
  return s.toLowerCase().replace(/[^a-z0-9-]/g, '-').replace(/-+/g, '-').replace(/^-|-$/g, '');
}

export type AddressCheck =
  | { status: 'idle' | 'checking' | 'available' | 'yours' | 'invalid' | 'error' }
  // colleagues: an Organization he is a member of and somebody else started.
  | { status: 'taken'; reason: string; colleagues?: true };

/**
 * Is `<slug>.<tld>` free for this customer? A name held by his own order that
 * is not paid yet is his (the tenant service takes that order up again), but
 * only under the domain it was ordered with. When that order is paid and not
 * installed yet, he reads that it is paid. A colleague's is not his: the tenant
 * service gives a name again only to the one who started it. He is told to take
 * that domain again only when it is still one of `domains`, the installation's;
 * an old order may name none. The tenant service refuses with the same sentences
 * (takenSlugRefusal).
 */
export async function checkAddress(slug: string, tld: string, domains: string[]): Promise<AddressCheck> {
  try {
    if ((await checkSlug(slug)).available) return { status: 'available' };
  } catch {
    return { status: 'error' };
  }
  const taken: AddressCheck = { status: 'taken', reason: ADDRESS_STRINGS.taken(`${slug}.${tld}`) };
  if (!localStorage.getItem('org-token')) return taken;
  try {
    const [me, orgs] = await Promise.all([getMe(), getMyOrgs()]);
    const mine = (orgs ?? []).find(o => o.slug === slug && o.status !== 'deleted');
    if (!mine || !me.id || !mine.owner_id) return taken;
    if (mine.owner_id !== me.id) return { ...taken, colleagues: true };
    if (mine.paid_not_installed) return { status: 'taken', reason: ADDRESS_STRINGS.paid(`${slug}.${mine.parent_domain || tld}`) };
    if (mine.status !== 'pending_payment') return taken;
    if (mine.parent_domain === tld) return { status: 'yours' };
    if (!mine.parent_domain) return { status: 'taken', reason: ADDRESS_STRINGS.heldWithoutDomain(slug) };
    if (!domains.includes(mine.parent_domain)) return { status: 'taken', reason: ADDRESS_STRINGS.heldUnderGone(slug) };
    return { status: 'taken', reason: ADDRESS_STRINGS.heldUnder(slug, mine.parent_domain) };
  } catch {
    // Who holds it could not be read; that it is held is known.
    return taken;
  }
}

/** The prepared Organization's address when it is not the ordered one, or null. */
export function otherAddress(
  made: { slug: string; parent_domain?: string },
  slug: string,
  tld: string,
): string | null {
  const madeTLD = made.parent_domain || tld;
  return made.slug === slug && madeTLD === tld ? null : `${made.slug}.${madeTLD}`;
}

/** What a service answered: `{"error": "<reason>", "code": "<stable code>"}`. */
function answerOf(e: RequestError): { error?: unknown; code?: unknown } {
  try {
    return (JSON.parse(e.body) as { error?: unknown; code?: unknown } | null) ?? {};
  } catch {
    return {};
  }
}

const reasonOf = (e: RequestError): unknown => answerOf(e).error;

/**
 * Billing refused a second payment: the first one went through and its answer
 * was lost, or another tab paid (orderAlreadyPaid in the billing service).
 */
export function isAlreadyPaid(e: unknown): boolean {
  if (!(e instanceof RequestError) || e.status !== 409) return false;
  const reason = reasonOf(e);
  return typeof reason === 'string' && reason.startsWith('This order is already paid.');
}

/**
 * The sentence a service refused the order with, or the error's own message.
 * A one-word error code is not a sentence. A 502 is also what a gateway answers,
 * and some services put a raw fault into it: only a whole sentence counts there.
 */
export function orderRefusal(e: unknown, address: string): string {
  if (e instanceof RequestError) {
    // The tenant service's reason; it does not say whether anything was changed.
    if (answerOf(e).code === 'organization-busy') return ADDRESS_STRINGS.busy;
    const reason = reasonOf(e);
    if (reason === 'slug is already taken') return ADDRESS_STRINGS.taken(address);
    if (typeof reason === 'string' && reason.includes(' ')) {
      if ([409, 422, 503].includes(e.status)) return reason;
      if (e.status === 502 && /^[A-Z].*\.$/.test(reason)) return reason;
    }
  }
  return e instanceof Error && e.message ? e.message : 'Failed to create Organization';
}
