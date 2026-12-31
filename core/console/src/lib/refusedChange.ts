// refusedChange.ts: what a person reads when a change of the Organization was
// refused. Imports nothing, so that `node --test` runs it as it is.

/** It does not say that nothing was changed: the server does not know that. */
export const ORGANIZATION_BUSY =
  'Another change of this Organization is still running. Please wait a moment and try again.';

/**
 * The page's own sentence when the tenant service says `organization-busy`,
 * else `otherwise`. api.ts throws "<status>: <body>".
 */
export function refusedChange(e: unknown, otherwise: string): string {
  const message = e instanceof Error ? e.message : '';
  if (!message.startsWith('503:')) return otherwise;
  try {
    return JSON.parse(message.slice(4))?.code === 'organization-busy' ? ORGANIZATION_BUSY : otherwise;
  } catch {
    return otherwise; // not the service's answer
  }
}
