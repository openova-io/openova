/** The address an Organization was sold, as this console shows and opens it.
 *
 *  BSS-604: five places here appended one fixed domain to the slug, so an
 *  Organization sold under any other domain of its installation was shown an
 *  address that is not its own. The Organization's own record carries the
 *  domain it was sold (`parent_domain`); the per-Organization console itself
 *  runs at `console.<subdomain>.<parent domain>`, which answers for an older
 *  record without the field. There is no third source: an address that is not
 *  known is null, never a guess.
 */
export interface AddressedOrg {
  slug: string;
  subdomain?: string;
  parent_domain?: string;
}

function browserHost(): string {
  return typeof window === 'undefined' ? '' : window.location.hostname;
}

export function orgAddress(org: AddressedOrg, host: string = browserHost()): string | null {
  const name = (org.subdomain || org.slug || '').trim().toLowerCase();
  if (!name) return null;
  const parent = (org.parent_domain ?? '').trim().toLowerCase();
  if (parent) return `${name}.${parent}`;
  const own = `console.${name}.`;
  const at = host.trim().toLowerCase();
  if (at.startsWith(own) && at.length > own.length) return at.slice('console.'.length);
  return null;
}

/** The direct link to an app of the Organization, null when its address is not known. */
export function appAddress(org: AddressedOrg, app: string, host?: string): string | null {
  const address = orgAddress(org, host);
  return address ? `https://${address}/${app}` : null;
}

/** What a page says in place of an address it does not know. */
export const ADDRESS_UNKNOWN = 'The address of this Organization is not known here.';
