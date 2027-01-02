/**
 * An application of the Organization signs people in with the Organization's own realm, and that realm holds
 * the people of the Organization's owners list (docs/adr/0069). An invitation and a removal on this page
 * change that list.
 */
export const SIGN_IN_NOTE =
  'A person you invite accepts by signing in to this console with the invited e-mail address. From then on the ' +
  'person can also sign in to the applications of the Organization. Removing the person here takes both away.';

/** An invitation that nobody has accepted yet, as the tenant service lists it. */
export interface Invitation {
  /** `incomplete`: the person cannot accept it; `unknown`: its last day could not be read. */
  state: 'open' | 'ended' | 'incomplete' | 'unknown';
  /** The last day on which it can be accepted, as YYYY-MM-DD. */
  until?: string;
}

/** A day as the page writes it. Without a time of day no zone moves it. */
function dayOf(until: string): string {
  return new Date(`${until}T00:00:00Z`).toLocaleDateString('en-GB', { day: 'numeric', month: 'long', year: 'numeric', timeZone: 'UTC' });
}

/** What stands below the address of a person who has not accepted yet. */
export function invitationNote({ state, until }: Invitation): string {
  if (state === 'incomplete') return 'The invitation cannot be accepted yet. Please invite the person again.';
  if (state === 'ended') return until ? `The invitation ended on ${dayOf(until)}.` : 'The invitation has ended.';
  if (state === 'open' && until) return `It can be accepted until ${dayOf(until)}.`;
  return 'The invitation is not accepted yet.';
}

/**
 * Whether the person is offered to change the Organization. Of a role that
 * could not be read nothing is claimed: the service judges every change itself.
 */
export function mayChange(org: { role?: string } | null | undefined): boolean {
  return !org?.role || org.role === 'owner' || org.role === 'admin';
}

/** What a person with the role member may do. Nothing is claimed of Environments that could not be read. */
export function environmentsNote(environments: string[] | undefined): string {
  if (!environments) return '';
  return environments.length > 0
    ? `Installs, upgrades and removes applications in ${environments.join(', ')}. Reads everywhere else.`
    : 'Reads only.';
}
