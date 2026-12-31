// refusedChange.ts: what a person reads when a change of the Organization was
// refused. Imports nothing. The console has no test runner of its own: the
// tests run with the storefront's, core/marketplace/src/lib/refusedChange.test.ts
// and core/marketplace/src/components/{teamPage,changeRefused}.test.ts.

/** It does not say that nothing was changed: the server does not know that. */
export const ORGANIZATION_BUSY =
  'Another change of this Organization is still running. Please wait a moment and try again.';

/** The answer in an error of api.ts, which throws "<status>: <body>". Status 0: there was no answer. */
function answerOf(e: unknown): { status: number; body: Record<string, unknown> } {
  const message = e instanceof Error ? e.message : '';
  const status = Number(/^(\d{3}):/.exec(message)?.[1] ?? 0);
  let body: unknown;
  try {
    body = JSON.parse(message.slice(4));
  } catch { /* not the service's answer */ }
  return { status, body: body && typeof body === 'object' ? (body as Record<string, unknown>) : {} };
}

/**
 * The page's own sentence when the tenant service says `organization-busy`,
 * else `otherwise`.
 */
export function refusedChange(e: unknown, otherwise: string): string {
  const { status, body } = answerOf(e);
  return status === 503 && body.code === 'organization-busy' ? ORGANIZATION_BUSY : otherwise;
}

/** Whether the change can have been made although no answer says so. */
export function mayHaveLanded(e: unknown): boolean {
  const { status } = answerOf(e);
  return status === 0 || status >= 500;
}

/** What the Team page says about an invitation that did not succeed. */
export function refusedInvitation(e: unknown, email: string): string {
  if (e instanceof Error && e.message === 'Unauthorized') return 'Your session has ended. Please sign in again.';
  const { status, body } = answerOf(e);
  if (body.code === 'invitation-unfinished') {
    return `${email} is not finished: the applications do not know the person or the new role yet. Please send the invitation again in a moment.`;
  }
  // An upgrade_suggestion marks the plan's limit, as it does for an Application.
  if (status === 402 || (status === 409 && 'upgrade_suggestion' in body)) {
    return 'Your plan does not include more members. Please upgrade the plan to invite more people.';
  }
  if (status === 409) return `${email} is already a member of this Organization.`;
  if (status === 400 || status === 422) {
    return `The mail address ${email} was not accepted. Please check it and try again.`;
  }
  if (status === 403) return 'Only the owner or an admin of this Organization can invite people.';
  if (status === 0 || (status >= 502 && status <= 504)) {
    return refusedChange(e, 'The service did not answer. Please look at the members below before you try again.');
  }
  if (status >= 500) return 'The invitation failed. Please look at the members below before you try again.';
  return 'The invitation did not go through. Please try again.';
}
