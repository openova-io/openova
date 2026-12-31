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
  return said ? `${what} The server says: ${said}.` : `${what} The server answered with error ${parts[1]}.`;
}

/**
 * An application of the Organization signs people in with the Organization's own realm, and that realm holds
 * the people of the Organization's owners list only (docs/adr/0069). An invitation on this page changes this
 * list and not that one, so the page says it before a colleague is sent to a door that stays closed.
 */
export const SIGN_IN_NOTE =
  'This list is for the console. An invitation here does not yet give a sign-in to the applications of the ' +
  'Organization: they open for the people the Organization was created with. Ask your provider to add a colleague there.';
