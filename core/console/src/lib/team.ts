// What the Team page says about the Organization's members, and about who can sign in to its applications.
// The words and the choice between them live here so that they are tested without a browser.

export interface TeamMember { id: string; email: string; role: string }

/** Which of its four states the list is in. A failed read is never the empty state. */
export type ListState = 'loading' | 'failed' | 'empty' | 'filled';

export function listState(loading: boolean, failure: string, members: readonly TeamMember[]): ListState {
  if (failure) return 'failed';
  if (loading) return 'loading';
  return members.length > 0 ? 'filled' : 'empty';
}

/**
 * The words for a failed request. `request` in api.ts throws "<status>: <body>", and the body is the
 * service's own JSON error where it wrote one: the person reads those words, never the raw answer.
 */
export function failureText(what: string, err: unknown): string {
  const message = err instanceof Error ? err.message : '';
  const parts = /^(\d{3}): ([\s\S]*)$/.exec(message);
  if (!parts) return `${what} The server did not answer. Try again in a moment.`;
  if (parts[1] === '403') return `${what} Only an owner or an administrator of the Organization may do this.`;
  let said = '';
  try {
    const body = JSON.parse(parts[2]) as { error?: unknown };
    if (typeof body.error === 'string') said = body.error;
  } catch {
    // Not the service's own error document, a proxy's page for example: the status alone is said.
  }
  return said ? `${what} The server says: ${said.replace(/\.$/, '')}.` : `${what} The server answered with error ${parts[1]}.`;
}

/**
 * The person inside a sentence. The first owner's row of an Organization made through the storefront holds
 * no address, so an address is never taken for granted here.
 */
export function memberName(member: TeamMember): string {
  return member.email?.trim() || (member.role === 'owner' ? 'the owner' : 'a member without an address');
}

/** The person at the start of a line. */
export function memberTitle(member: TeamMember): string {
  const name = memberName(member);
  return member.email?.trim() ? name : name[0].toUpperCase() + name.slice(1);
}

/** Two rows are one person when they share the row or an address; two rows without one share nothing. */
const samePerson = (a: TeamMember, b: TeamMember) => {
  const address = a.email?.trim().toLowerCase();
  return a.id === b.id || (!!address && address === b.email?.trim().toLowerCase());
};

/** The list after an invitation: a person already on it keeps the place and takes the new role. */
export function withMember<M extends TeamMember>(members: readonly M[], member: M): M[] {
  return members.some((m) => samePerson(m, member))
    ? members.map((m) => (samePerson(m, member) ? member : m))
    : [...members, member];
}

/** The list after a removal: every row of the person's address goes, as in the service. */
export function withoutMember<M extends TeamMember>(members: readonly M[], member: M): M[] {
  return members.filter((m) => !samePerson(m, member));
}

/**
 * An application of the Organization signs people in with the Organization's own realm, and that realm holds
 * the people of the Organization's owners list (docs/adr/0069). An invitation and a removal on this page
 * change that list.
 */
export const SIGN_IN_NOTE =
  'A person you invite signs in to this console and to the applications of the Organization with the invited ' +
  'e-mail address. Removing the person here takes both away.';
