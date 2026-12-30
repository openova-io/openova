import { API_BASE } from '@/shared/config/urls'

/**
 * What the console reads of GET /api/v1/sovereign/self: the console id and
 * the FQDN of this Sovereign, and status.regionSeparation of the Sovereign
 * object of its own cluster with the message of its condition
 * RegionSeparation (NET-213). The route leaves out what the object does not
 * hold, so the two separation fields are unknown until a reader checks them.
 */
export interface SovereignSelf {
  deploymentId: string
  sovereignFQDN: string
  regionSeparation?: unknown
  regionSeparationMessage?: unknown
}

/** The one query key of the self route: every reader shares one answer. */
export const SELF_QUERY_KEY = ['sovereign', 'self'] as const

/**
 * The one fetcher of the self route, for SELF_QUERY_KEY. A route that answers
 * 404 (the mothership) or any other status that is not ok gives null; a body
 * that is not JSON rejects, so a reader shows the read as failed.
 */
export async function fetchSovereignSelf(): Promise<SovereignSelf | null> {
  const res = await fetch(`${API_BASE}/v1/sovereign/self`, { credentials: 'include' })
  if (!res.ok) return null
  return (await res.json()) as SovereignSelf
}
