/**
 * liveApps — the live reads of the Applications views (CTL-360).
 *
 *   - useSovereignApps: the ONE query of GET /api/v1/sovereign/apps, under one
 *     key, shared by the Applications grid, the Catalog and the application
 *     console route. The handler reads HelmReleases, HTTPRoutes and
 *     Applications from the informer cache (sovereign.go, HandleSovereignApps),
 *     so an event of one of those kinds invalidates it.
 *   - recordCommitted / usePendingApplications: a change the session made and
 *     the route answered 202 for. Its Applications show as rows with the chip
 *     "Committed" until the object arrives on the state stream or a read of
 *     the estate holds it.
 *   - useIntentApplyFailures: the intent Kustomizations of the Organizations
 *     (catalyst-tenant-<slug>-intent) whose Ready condition is False, with
 *     their message and revision: the "Git apply failed" banner.
 */

import { useEffect, useMemo, useSyncExternalStore } from 'react'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import type { ObjectStatus } from './objectStatus'
import { UNCHANGED, useK8sEvents, useLiveQuery, type K8sStreamEvent } from './useLiveQuery'

/** One row of GET /api/v1/sovereign/apps, as the three views read it. */
export interface SovereignAppRow {
  id: string
  slug?: string
  title?: string
  status?: string
  marketplacePublished?: boolean
  environment?: string
  externalURL?: string
  instance?: boolean
  blueprint?: string
  /** The projected posture string, or the raw dual-form placement object ({ mode, regions }). */
  topology?: string | { mode?: string }
  contextCount?: number
  bootstrapKit?: boolean
  org?: string
  objectStatus?: ObjectStatus
}

export interface SovereignAppsBody {
  apps?: SovereignAppRow[]
}

export const SOVEREIGN_APPS_KEY = ['live', 'sovereign-apps'] as const
export const SOVEREIGN_APPS_KINDS = ['application', 'helmrelease', 'httproute'] as const

export async function fetchSovereignApps(): Promise<SovereignAppsBody> {
  const r = await authedFetch(`${API_BASE}/v1/sovereign/apps`, { headers: { Accept: 'application/json' } })
  if (!r.ok) throw new Error(`live apps fetch ${r.status}`)
  return (await r.json()) as SovereignAppsBody
}

/**
 * The shared live read of /api/v1/sovereign/apps. `sovereignId` is the
 * deployment the console resolves (useResolvedDeploymentId): the state stream
 * of that Sovereign pushes the changes.
 */
export function useSovereignApps(sovereignId: string, enabled: boolean) {
  const q = useLiveQuery<SovereignAppsBody>({
    queryKey: SOVEREIGN_APPS_KEY,
    queryFn: fetchSovereignApps,
    sovereignId,
    kinds: SOVEREIGN_APPS_KINDS,
    enabled,
    // One transient 5xx on a cold load must not read as "this Sovereign runs
    // no Applications" (the Applications grid would show no instance card).
    retry: 2,
    keepPrevious: true,
  })
  useRetireArrived(q.data)
  return q
}

/* ── Committed changes ───────────────────────────────────────────── */

/** The 202 answer of an intent route (CTL-162). */
export interface CommittedChange {
  changeId: string
  commit?: string
  state: string
  repo?: string
  targets?: Array<{ apiVersion?: string; kind?: string; namespace?: string; name?: string; path?: string; op?: string }>
}

/** An Application the session committed and the state stream has not shown yet. */
export interface PendingApplication {
  name: string
  namespace: string
  /** The Blueprint and Environment of the request ('' for the other Applications the change created). */
  blueprint: string
  environment: string
  changeId: string
}

const pending = new Map<string, PendingApplication>()
let pendingList: PendingApplication[] = []
const pendingListeners = new Set<() => void>()

function publish(): void {
  pendingList = [...pending.values()]
  for (const l of pendingListeners) l()
}

/**
 * Records the Applications a 202 answer committed: every Application target
 * the change writes (op upsert). `request` names the Application the request
 * asked for, with its Blueprint and Environment.
 */
export function recordCommitted(
  change: CommittedChange,
  request: { name: string; blueprint: string; environment: string },
): void {
  for (const t of change.targets ?? []) {
    if (t.kind !== 'Application' || t.op !== 'upsert' || !t.name || !t.namespace) continue
    const asked = t.name === request.name
    pending.set(`${t.namespace}/${t.name}`, {
      name: t.name,
      namespace: t.namespace,
      blueprint: asked ? request.blueprint : '',
      environment: asked ? request.environment : '',
      changeId: change.changeId,
    })
  }
  publish()
}

/** Removes the pending row of an object that arrived (or is gone). */
export function settlePending(ev: K8sStreamEvent): void {
  const meta = (ev.object['metadata'] ?? {}) as { name?: string; namespace?: string }
  if (pending.delete(`${meta.namespace ?? ''}/${meta.name ?? ''}`)) publish()
}

/** The pending rows now (the snapshot usePendingApplications renders). */
export function pendingApplications(): PendingApplication[] {
  return pendingList
}

/** Forgets every pending row (for tests). */
export function resetPending(): void {
  pending.clear()
  publish()
}

function subscribePending(l: () => void): () => void {
  pendingListeners.add(l)
  return () => {
    pendingListeners.delete(l)
  }
}

/**
 * Retires the pending rows whose Application a read of the estate holds. The
 * grid hides such a row already; retiring it means a later deletion of the
 * Application does not bring the Committed card back. The event of the object
 * cannot do it alone: an Organization session has no state stream, and the
 * object's events may come and go while the grid is not mounted.
 */
function retireArrived(body: SovereignAppsBody | undefined): void {
  if (!body || pending.size === 0) return
  const held = new Set((body.apps ?? []).filter((a) => a.instance === true).map((a) => a.id))
  let changed = false
  for (const [k, p] of pending) {
    if (!held.has(p.name)) continue
    pending.delete(k)
    changed = true
  }
  if (changed) publish()
}

/** Runs retireArrived on every read of the estate, and on every new pending row. */
export function useRetireArrived(body: SovereignAppsBody | undefined): void {
  const rows = useSyncExternalStore(subscribePending, pendingApplications, pendingApplications)
  useEffect(() => retireArrived(body), [body, rows])
}

const PENDING_KINDS = ['application'] as const

/**
 * The Applications this session committed that have not arrived yet. While
 * one is pending, the Application events of the Sovereign's state stream are
 * watched; the event of the object settles its row, as a read of the estate
 * that holds it does (useRetireArrived).
 */
export function usePendingApplications(sovereignId: string): PendingApplication[] {
  const rows = useSyncExternalStore(subscribePending, pendingApplications, pendingApplications)
  useK8sEvents(rows.length > 0 ? sovereignId : '', PENDING_KINDS, settlePending)
  return rows
}

/** The chip of a pending row. */
export function committedStatus(p: PendingApplication): ObjectStatus {
  return {
    state: 'Committed',
    reason: 'Committed',
    message: `committed to Git as change ${p.changeId}; waiting for Flux to apply it`,
    kind: 'Application',
    namespace: p.namespace,
    name: p.name,
  }
}

/* ── Git apply failures (stage "apply") ───────────────────────────── */

const INTENT_SELECTOR = 'catalyst.openova.io/component=per-org-intent-reconciler'
const INTENT_NAME = /^catalyst-tenant-(.+)-intent$/

type K8sObj = Record<string, unknown>

/** One Organization whose intent Kustomization cannot apply its files. */
export interface IntentApplyFailure {
  org: string
  message: string
  revision: string
}

function isIntent(o: K8sObj): boolean {
  const meta = (o['metadata'] ?? {}) as { name?: string; labels?: Record<string, string> }
  return INTENT_NAME.test(meta.name ?? '') && meta.labels?.['catalyst.openova.io/component'] === 'per-org-intent-reconciler'
}

function keyOf(o: K8sObj): string {
  const meta = (o['metadata'] ?? {}) as { name?: string; namespace?: string }
  return `${meta.namespace ?? ''}/${meta.name ?? ''}`
}

/** The failure an intent Kustomization reports, or null while its Ready condition is not False. */
export function applyFailureOf(o: K8sObj): IntentApplyFailure | null {
  const meta = (o['metadata'] ?? {}) as { name?: string }
  const m = INTENT_NAME.exec(meta.name ?? '')
  if (!m) return null
  const status = (o['status'] ?? {}) as { conditions?: Array<{ type?: string; status?: string; message?: string }>; lastAttemptedRevision?: string }
  const ready = (status.conditions ?? []).find((c) => c.type === 'Ready')
  if (ready?.status !== 'False') return null
  return { org: m[1], message: ready.message ?? '', revision: status.lastAttemptedRevision ?? '' }
}

/**
 * Applies one Kustomization event to the list of intent Kustomizations.
 * UNCHANGED when it is not one, also while the list holds no value (its read
 * failed or has not answered), so the event of another Kustomization never
 * reads the list again; undefined (read again) for an intent one then.
 */
export function reduceIntent(current: K8sObj[] | undefined, ev: K8sStreamEvent): K8sObj[] | typeof UNCHANGED | undefined {
  if (!isIntent(ev.object)) return UNCHANGED
  if (current === undefined) return undefined
  const k = keyOf(ev.object)
  const rest = current.filter((o) => keyOf(o) !== k)
  return ev.type === 'DELETED' ? rest : [...rest, ev.object]
}

async function fetchIntentKustomizations(sovereignId: string): Promise<K8sObj[]> {
  const qs = new URLSearchParams({ labelSelector: INTENT_SELECTOR })
  const r = await authedFetch(`${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/k8s/kustomization?${qs.toString()}`, {
    headers: { Accept: 'application/json' },
  })
  if (!r.ok) throw new Error(`intent kustomizations fetch ${r.status}`)
  const body = (await r.json()) as { items?: K8sObj[] }
  if (!Array.isArray(body.items)) throw new Error('intent kustomizations: the answer has no list items')
  return body.items.filter(isIntent)
}

/** The Organizations whose intent cannot be applied now. */
export function useIntentApplyFailures(sovereignId: string, enabled: boolean): IntentApplyFailure[] {
  const q = useLiveQuery<K8sObj[]>({
    queryKey: ['live', 'intent-kustomizations', sovereignId],
    queryFn: () => fetchIntentKustomizations(sovereignId),
    sovereignId,
    kinds: ['kustomization'],
    enabled: enabled && sovereignId !== '',
    reduce: reduceIntent,
    retry: false,
  })
  return useMemo(() => {
    const out: IntentApplyFailure[] = []
    for (const o of q.data ?? []) {
      const f = applyFailureOf(o)
      if (f) out.push(f)
    }
    return out.sort((a, b) => a.org.localeCompare(b.org))
  }, [q.data])
}
