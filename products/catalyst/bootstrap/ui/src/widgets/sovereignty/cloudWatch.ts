/**
 * cloudWatch.ts — what the Sovereign found when it last planned each of its
 * clouds (GET /api/v1/sovereign/cloud-watch). A finding changes every few hours
 * at most, so it is read when the page opens and when it gets the focus.
 */

import { useQuery } from '@tanstack/react-query'
import { API_BASE } from '@/shared/config/urls'
import { DETECTED_MODE } from '@/shared/lib/detectMode'

export interface CloudChange {
  address: string
  action: string
}

export interface CloudFinding {
  /** 'first', or the name of the cloud group. */
  cloud: string
  provider: string
  /** A result this console does not know is 'not-known', never 'no-change'. */
  result: 'no-change' | 'difference' | 'not-known'
  checkedAt: string
  /** '' while the watch of this cloud has not begun. */
  watchedSince: string
  changes: readonly CloudChange[]
  /** How many more resources differ than `changes` names. */
  more: number
  reason: string
  /** The last difference seen, also when it is gone. */
  last: { at: string; changes: readonly CloudChange[]; more: number } | null
}

const text = (v: unknown): string => (typeof v === 'string' ? v : '')
const count = (v: unknown): number => (typeof v === 'number' && v > 0 ? v : 0)
const record = (v: unknown): Record<string, unknown> | null =>
  typeof v === 'object' && v !== null && !Array.isArray(v) ? (v as Record<string, unknown>) : null

function changesOf(v: unknown): CloudChange[] {
  return (Array.isArray(v) ? v : []).flatMap((c) => {
    const change = record(c)
    return change && text(change.address) ? [{ address: text(change.address), action: text(change.action) }] : []
  })
}

/** The findings, or null while the Sovereign does not watch its clouds yet. */
export function parseCloudWatch(raw: unknown): CloudFinding[] | null {
  const view = record(raw)
  if (!view || view.watches !== true || !Array.isArray(view.clouds)) return null
  return view.clouds.flatMap((c) => {
    const r = record(c)
    if (!r || !text(r.cloud)) return []
    const last = record(r.lastDifference)
    return [{
      cloud: text(r.cloud),
      provider: text(r.provider),
      result: r.result === 'no-change' || r.result === 'difference' ? r.result : ('not-known' as const),
      checkedAt: text(r.checkedAt),
      watchedSince: text(r.watchedSince),
      changes: changesOf(r.changes),
      more: count(r.more),
      reason: text(r.reason),
      last: last ? { at: text(last.at), changes: changesOf(last.changes), more: count(last.more) } : null,
    }]
  })
}

async function readCloudWatch(): Promise<CloudFinding[] | null> {
  const resp = await fetch(`${API_BASE}/v1/sovereign/cloud-watch`, {
    credentials: 'include',
    headers: { Accept: 'application/json' },
  })
  // Not signed in, no owner, or an API without the route: nothing to show this reader.
  if (resp.status === 401 || resp.status === 403 || resp.status === 404) return null
  if (!resp.ok) throw new Error(`cloud watch: HTTP ${resp.status}`)
  return parseCloudWatch(await resp.json())
}

/** What the Sovereign found at its clouds, for its owner; null for everybody else, on the parent and before the cutover. */
export function useCloudWatch(): { clouds: CloudFinding[] | null; unreadable: boolean } {
  const { data, isError } = useQuery({
    queryKey: ['sovereign', 'cloud-watch'],
    queryFn: readCloudWatch,
    enabled: DETECTED_MODE.mode === 'sovereign',
  })
  return { clouds: data ?? null, unreadable: isError }
}
