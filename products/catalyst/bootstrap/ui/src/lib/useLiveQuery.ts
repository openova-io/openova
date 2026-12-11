/**
 * useLiveQuery — a React Query read that the server keeps current by push
 * (CTL-360).
 *
 *   1. The page names a query key, a fetcher, and what the data depends on:
 *      Kubernetes kinds (the state stream of the Sovereign), the jobs of a
 *      deployment (the jobs stream) and/or a scope of the compliance routes
 *      (the compliance stream, CMP-052).
 *   2. The hook reads once over HTTP.
 *   3. It subscribes to the shared streams of src/lib/liveStream.ts (one
 *      EventSource per stream endpoint and Sovereign for the whole tab).
 *   4. A Kubernetes event updates the cached value in place when `reduce`
 *      returns one, leaves the query alone when `reduce` returns UNCHANGED,
 *      else invalidates the query; a jobs hint and a compliance frame that
 *      concerns the query invalidate it. Invalidations
 *      of one query key are coalesced: the first event starts a 250 ms window
 *      (or the longer one a query names for the compliance stream) and the
 *      query is invalidated once at its end.
 *   5. While a stream it depends on is disconnected the query polls every
 *      60 seconds (`live` is false). When the stream opens again the query is
 *      invalidated once and the poll stops.
 *
 * A query that reads the compliance routes names its scope (`compliance`):
 * a change frame of the compliance stream whose scopes include it, or whose
 * kinds include `policy`, invalidates it, and so does a resync frame.
 *
 * A query that reads the operations routes (incidents, judgements) names
 * `ops`: true, or which hints of the operations stream concern it; such a
 * hint invalidates it (AIP-228).
 *
 * The streams are refused here, in one place, to an Organization session:
 * catalyst-api's OrgScopeGuard answers every stream endpoint with 403 for it,
 * and a refused EventSource would reconnect with back-off for as long as the
 * page is open. Every subscription of the console goes through this file
 * (useLiveQuery, or useK8sEvents for code that keeps no query), so no page
 * has to remember the session's scope; in such a session a query stays on the
 * 60-second poll.
 *
 * No other file sets a refetch interval or calls setInterval for data (guard
 * scripts/check-no-new-polling.py; this file's fallback is its one allow
 * entry).
 */

import { useEffect, useRef, useState } from 'react'
import {
  hashKey,
  keepPreviousData,
  useQuery,
  useQueryClient,
  type QueryClient,
  type UseQueryResult,
} from '@tanstack/react-query'
import { useConsoleScope } from '@/shared/lib/useConsoleScope'
import {
  ORGANIZATION_HUB,
  subscribeCompliance,
  subscribeJobs,
  subscribeK8s,
  subscribeOps,
  type ComplianceFrame,
  type ComplianceScopeRef,
  type JobsHint,
  type K8sStreamEvent,
  type OpsHint,
} from './liveStream'

export type { ComplianceFrame, ComplianceScopeRef, JobsHint, K8sStreamEvent, OpsHint } from './liveStream'

/** The poll of a query while a stream it depends on is disconnected. */
export const FALLBACK_POLL_MS = 60_000
/** The window in which the events of one query key make one invalidation. */
export const INVALIDATE_WINDOW_MS = 250

/**
 * What `reduce` returns for an event that does not concern the query: the
 * cache is left as it is and nothing is read, also while it holds no value (a
 * read that failed or has not answered yet), where undefined would invalidate.
 */
export const UNCHANGED: unique symbol = Symbol('unchanged')

export interface LiveOptions<T> {
  queryKey: readonly unknown[]
  queryFn: () => Promise<T>
  /** The Sovereign whose Kubernetes state stream carries `kinds` ('' when the session cannot open it). */
  sovereignId: string
  /** Kubernetes stream kinds this query depends on. */
  kinds?: readonly string[]
  /** Subscribe to the jobs stream of this deployment ('' while it is not known). */
  jobsDeploymentId?: string
  /**
   * Return the new cache value for a Kubernetes event, UNCHANGED (or the
   * current value) when the event does not concern the query, or undefined to
   * invalidate instead.
   */
  reduce?: (current: T | undefined, ev: K8sStreamEvent) => T | typeof UNCHANGED | undefined
  /** Which jobs hints concern this query (every hint when absent). */
  jobsHint?: (h: JobsHint) => boolean
  /**
   * Subscribe to the compliance stream of `sovereignId`: the scope the query
   * reads from the compliance routes, or true for the Sovereign scope, which
   * every change frame names (complianceFrameConcerns).
   */
  compliance?: boolean | ComplianceScopeRef
  /** The window in which the frames of the compliance stream make one invalidation (INVALIDATE_WINDOW_MS when absent). */
  complianceWindowMs?: number
  /** Subscribe to the operations stream: true for every hint, or which hints concern this query. */
  ops?: boolean | ((h: OpsHint) => boolean)
  enabled?: boolean
  retry?: boolean | number
  /** Keep the last value while a new read is in flight (no flicker through an empty state). */
  keepPrevious?: boolean
}

const windows = new WeakMap<QueryClient, Map<string, ReturnType<typeof setTimeout>>>()

/**
 * Invalidates a query once at the end of a window (250 ms unless given) that
 * the first call opens. A longer window is the floor of a costly read: when it
 * ends while the query is read, another window opens, so that read never
 * starts over one in flight.
 */
export function invalidateSoon(qc: QueryClient, queryKey: readonly unknown[], ms = INVALIDATE_WINDOW_MS): void {
  let open = windows.get(qc)
  if (!open) {
    open = new Map()
    windows.set(qc, open)
  }
  const h = hashKey(queryKey)
  if (open.has(h)) return
  const pending = open
  const end = () => {
    if (ms > INVALIDATE_WINDOW_MS && qc.isFetching({ queryKey, exact: true }) > 0) return void pending.set(h, setTimeout(end, ms))
    pending.delete(h)
    void qc.invalidateQueries({ queryKey, exact: true })
  }
  pending.set(h, setTimeout(end, ms))
}

/**
 * Whether a frame of the compliance stream concerns a query that reads the
 * scope: a resync; a change frame that names the scope (a workload id without
 * regard to case, as the routes match it); a change frame of kind `policy`,
 * which names only the Sovereign while the mode it changes is a column of the
 * checks of every scope.
 */
export function complianceFrameConcerns(f: ComplianceFrame, scope: ComplianceScopeRef): boolean {
  if (f.type === 'resync' || f.kinds.includes('policy')) return true
  const same = (a: string, b: string) => (scope.scope === 'workload' ? a.toLowerCase() === b.toLowerCase() : a === b)
  return f.scopes.some((s) => s.scope === scope.scope && same(s.id, scope.id))
}

const SOVEREIGN_SCOPE: ComplianceScopeRef = { scope: 'sovereign', id: '' }

/**
 * Whether this session may open the streams of a Sovereign: not in an
 * Organization session (OrgScopeGuard refuses both endpoints to it), and not
 * while the scope is still loading. The one place the console decides it;
 * the compliance stream of the Organization of the session (ORGANIZATION_HUB)
 * is the one an Organization session opens.
 */
function useStreamsAllowed(): boolean {
  const { orgScoped, loading } = useConsoleScope()
  return !orgScoped && !loading
}

/**
 * Hears the events of some kinds on the state stream of a Sovereign ('' for
 * none), for code that keeps no query (the Committed rows of liveApps.ts).
 * It passes the same scope gate as useLiveQuery.
 */
export function useK8sEvents(sovereignId: string, kinds: readonly string[], onEvent: (ev: K8sStreamEvent) => void): void {
  const allowed = useStreamsAllowed()
  const latest = useRef(onEvent)
  useEffect(() => {
    latest.current = onEvent
  })
  const kindsKey = [...kinds].sort().join(',')
  // The Organization of the session has no state stream of its own.
  const id = allowed && sovereignId && sovereignId !== ORGANIZATION_HUB && kindsKey ? sovereignId : ''
  useEffect(() => {
    if (id === '') return
    return subscribeK8s(id, kindsKey.split(','), { event: (ev) => latest.current(ev), state: () => {}, reconnected: () => {} })
  }, [id, kindsKey])
}

export function useLiveQuery<T>(o: LiveOptions<T>): UseQueryResult<T, Error> & { live: boolean } {
  const qc = useQueryClient()
  const allowed = useStreamsAllowed()
  const enabled = o.enabled ?? true
  const kinds = o.kinds ?? []
  // A stream the query depends on but cannot open (no Sovereign, no
  // deployment id: '') keeps `live` false, so the query polls.
  const needK8s = kinds.length > 0
  const needJobs = o.jobsDeploymentId !== undefined
  const scope = o.compliance === true ? SOVEREIGN_SCOPE : o.compliance || null
  const needCompliance = scope !== null
  const needOps = o.ops !== undefined && o.ops !== false
  // Which subscription reported which state. A state reported for another
  // subscription (the Sovereign, the kinds or the deployment changed, or the
  // query is disabled) reads as closed, so no state is reset by hand. Not
  // live on the first render: a mount reads as any query does (the events of
  // a time no subscriber of this key was mounted are lost).
  const kindsKey = [...kinds].sort().join(',')
  // The Organization of the session (CMP-141) opens its own compliance
  // stream, which OrgScopeGuard lets through, and no state stream: a query
  // of its that needs one polls.
  const hub = o.sovereignId === ORGANIZATION_HUB
  const k8sId = enabled && allowed && !hub && needK8s && o.sovereignId ? `${o.sovereignId}|${kindsKey}` : ''
  const jobsId = enabled && allowed && o.jobsDeploymentId ? o.jobsDeploymentId : ''
  const compId = enabled && (allowed || hub) && scope && o.sovereignId ? `${o.sovereignId}|${scope.scope}|${scope.id}` : ''
  const [k8sState, setK8sState] = useState({ id: '', open: false })
  const [jobsState, setJobsState] = useState({ id: '', open: false })
  // The operations stream is the session's own (catalyst-api scopes it); an
  // Organization session is refused it like the other streams.
  const opsId = enabled && allowed && needOps ? 'ops' : ''
  const [compState, setCompState] = useState({ id: '', open: false })
  const [opsState, setOpsState] = useState({ id: '', open: false })
  const k8sOpen = k8sId !== '' && k8sState.id === k8sId && k8sState.open
  const jobsOpen = jobsId !== '' && jobsState.id === jobsId && jobsState.open
  const compOpen = compId !== '' && compState.id === compId && compState.open
  const opsOpen = opsId !== '' && opsState.id === opsId && opsState.open
  const live = (!needK8s || k8sOpen) && (!needJobs || jobsOpen) && (!needCompliance || compOpen) && (!needOps || opsOpen)
  // Whether an open stream keeps the value current. A query that depends on
  // no stream (no kinds, no deployment: a page that stopped following a
  // finished deployment) is live, so it is not polled, but nothing pushes
  // it: it keeps the QueryClient's staleTime and reads again on a window
  // focus or a remount.
  const pushed = (needK8s || needJobs || needCompliance || needOps) && live

  // The latest options, read by the stream callbacks without resubscribing on every render.
  const latest = useRef(o)
  useEffect(() => {
    latest.current = o
  })

  const query = useQuery<T, Error, T, readonly unknown[]>({
    queryKey: o.queryKey,
    queryFn: o.queryFn,
    enabled,
    // Absent options stay absent, so the QueryClient's defaults apply.
    ...(o.retry !== undefined ? { retry: o.retry } : {}),
    ...(o.keepPrevious ? { placeholderData: keepPreviousData } : {}),
    refetchInterval: live ? false : FALLBACK_POLL_MS,
    // While a stream keeps the value current, a window focus or another
    // mounted page of the same key reads nothing.
    ...(pushed ? { staleTime: Infinity } : {}),
  })

  useEffect(() => {
    if (k8sId === '') return
    const [sovereignId, list] = [k8sId.slice(0, k8sId.indexOf('|')), kindsKey.split(',')]
    // subscribeK8s reports the current state at once.
    return subscribeK8s(sovereignId, list, {
      state: (open) => setK8sState({ id: k8sId, open }),
      reconnected: () => invalidateSoon(qc, latest.current.queryKey),
      event: (ev) => {
        const { queryKey, reduce } = latest.current
        if (reduce) {
          const current = qc.getQueryData<T>(queryKey)
          const next = reduce(current, ev)
          if (next === UNCHANGED) return
          if (next !== undefined) {
            // The same value back: the event does not concern this query.
            if (next !== current) qc.setQueryData<T>(queryKey, next)
            return
          }
        }
        invalidateSoon(qc, queryKey)
      },
    })
  }, [qc, k8sId, kindsKey])

  useEffect(() => {
    if (jobsId === '') return
    return subscribeJobs(jobsId, {
      state: (open) => setJobsState({ id: jobsId, open }),
      reconnected: () => invalidateSoon(qc, latest.current.queryKey),
      event: (h) => {
        const { queryKey, jobsHint } = latest.current
        if (h.kind === 'resync' || !jobsHint || jobsHint(h)) invalidateSoon(qc, queryKey)
      },
    })
  }, [qc, jobsId])

  useEffect(() => {
    if (compId === '') return
    const [sovereignId, sc, id] = compId.split('|')
    const mine = { scope: sc, id }
    return subscribeCompliance(sovereignId, {
      state: (open) => setCompState({ id: compId, open }),
      reconnected: () => invalidateSoon(qc, latest.current.queryKey, latest.current.complianceWindowMs),
      event: (f) => {
        if (complianceFrameConcerns(f, mine)) invalidateSoon(qc, latest.current.queryKey, latest.current.complianceWindowMs)
      },
    })
  }, [qc, compId])

  useEffect(() => {
    if (opsId === '') return
    return subscribeOps({
      state: (open) => setOpsState({ id: opsId, open }),
      reconnected: () => invalidateSoon(qc, latest.current.queryKey),
      event: (h) => {
        const { queryKey, ops } = latest.current
        if (typeof ops !== 'function' || ops(h)) invalidateSoon(qc, queryKey)
      },
    })
  }, [qc, opsId])

  return Object.assign(query, { live })
}
