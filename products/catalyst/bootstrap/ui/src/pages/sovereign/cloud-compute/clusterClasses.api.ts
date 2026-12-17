/**
 * The cluster classes admitted on this Sovereign's cloud (ADR-0037), read from
 * `GET /api/v1/sovereign/cluster-classes` (catalyst-api internal/clusterclass).
 *
 * The route lists every feature of every class: a feature whose capability is
 * false on the class carries `available: false` and the reason. The console
 * shows such a feature as not available with that reason; it never hides it
 * and never offers it.
 */

import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'

/** One platform feature and whether the class allows it. */
export interface ClusterClassFeature {
  id: string
  title: string
  available: boolean
  /** Why the feature is not available; absent when it is. */
  reason?: string
}

/** One cluster class file and the features it allows. */
export interface ClusterClass {
  name: string
  kind: string
  provider: string
  distribution: string
  mayHostControlPlane: boolean
  capabilities: Record<string, boolean>
  notes?: string
  features: ClusterClassFeature[]
}

/** The classes a region on this Sovereign's cloud may choose. */
export interface AdmittedClusterClasses {
  provider: string
  classes: ClusterClass[]
}

/** The feature a region of each role needs from its class. */
export const ROLE_FEATURE = {
  'control-plane': 'control-plane',
  'organization-workloads': 'organization-workloads',
} as const

export type RegionRole = keyof typeof ROLE_FEATURE

export async function fetchClusterClasses(): Promise<AdmittedClusterClasses> {
  const r = await authedFetch(`${API_BASE}/v1/sovereign/cluster-classes`)
  if (!r.ok) {
    let detail = ''
    try {
      const body = (await r.json()) as { detail?: string; error?: string }
      detail = body.detail ?? body.error ?? ''
    } catch {
      detail = ''
    }
    throw new Error(`cluster-classes: HTTP ${r.status}${detail ? ` — ${detail}` : ''}`)
  }
  // The route always answers the provider and the classes (an empty list when
  // none is admitted): the body is taken as it is, nothing is filled in.
  return (await r.json()) as AdmittedClusterClasses
}
