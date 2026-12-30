/**
 * liveStream — the shared server-sent-event streams of the console (CTL-360).
 *
 * Four streams exist:
 *
 *   GET /api/v1/sovereigns/{id}/k8s/stream?kinds=<csv>   Kubernetes object events
 *   GET /api/v1/deployments/{depId}/jobs/stream          jobs hints, event name "jobs"
 *   GET /api/v1/sovereigns/{id}/compliance/stream        compliance hints, events "change" and "resync" (CMP-052)
 *   GET /api/v1/ops/stream                               operations hints, event name "incident" (AIP-228):
 *                                                        an incident or a judgement changed
 *
 * Rules:
 *   - One EventSource per stream endpoint and Sovereign (or deployment),
 *     shared by every subscriber of the tab and closed by reference count:
 *     LINGER_MS after the last subscriber leaves, so a route change that
 *     unmounts one page and mounts the next keeps the connection.
 *   - The Kubernetes stream asks for the union of the kinds its subscribers
 *     name. A subscriber that brings a kind the open connection does not carry
 *     makes the stream connect again with the wider list; the subscribers that
 *     were open see that as a reconnect.
 *   - A subscriber hears `state(open)` on every change, `event(e)` for each
 *     frame it asked for, and `reconnected()` each time the stream opens again
 *     after it had been open for this subscriber. A stream that fails (an
 *     HTTP error closes an EventSource for good) is closed and opened again
 *     after a back-off of 0.5 s doubling to 30 s.
 *   - No replay: a reconnecting subscriber refetches once (the hook does).
 *   - The console subscribes only through src/lib/useLiveQuery.ts
 *     (useLiveQuery, useK8sEvents), never from a page: that file refuses every
 *     stream to an Organization session, which catalyst-api answers with 403.
 *
 * EventSource cannot carry an Authorization header, so the OIDC access token
 * of a Sovereign session travels as ?access_token= (catalyst-api's
 * ReadSessionToken accepts it); a mothership session has no token and its
 * catalyst_session cookie is sent (withCredentials).
 */

import { API_BASE } from '@/shared/config/urls'
import { loadTokens } from '@/shared/lib/oidc'
import type { K8sEvent } from './useK8sStream'
import { openEventSource } from '@/shared/lib/sessionEnded'

/** One frame of the Kubernetes state stream. */
export type K8sStreamEvent = K8sEvent

/** The kinds of a jobs hint. */
export type JobsChangeKind = 'job-upserted' | 'execution-started' | 'execution-finished' | 'log-appended' | 'resync'

/** One frame of the jobs stream: a hint, the client refetches. */
export interface JobsHint {
  deploymentId: string
  jobId: string
  executionId: string
  kind: JobsChangeKind
  seq: number
}

/** A scope of the compliance routes: the scope and its id as the routes take them in scope and scopeId. */
export interface ComplianceScopeRef {
  scope: string
  id: string
}

/**
 * One frame of the compliance stream, a hint: a change names the scopes whose
 * rows changed and the kinds of change; a resync means "refetch everything".
 * The stream's other frames (its snapshot, the score frames) are not read.
 */
export type ComplianceFrame =
  | { type: 'change'; seq: number; cluster: string; scopes: ComplianceScopeRef[]; kinds: string[] }
  | { type: 'resync'; seq: number }

/**
 * One frame of the operations stream, a hint: kind is the action a person took
 * (acknowledge, set_severity, merge, detach, resolve), "rules" when the rules
 * decided signals into an incident, "judgement" when a judgement was answered,
 * or the kind of a note. The stream carries only the session's Organization.
 */
export interface OpsHint {
  organization: string
  incidentId?: string
  judgementId?: string
  kind: string
}

export interface StreamListener<E> {
  event(e: E): void
  state(open: boolean): void
  reconnected(): void
}

/** Time a stream stays open after its last subscriber left. */
export const LINGER_MS = 2_000
const INITIAL_BACKOFF_MS = 500
const MAX_BACKOFF_MS = 30_000

interface Sub<E> {
  listener: StreamListener<E>
  /** The Kubernetes kinds this subscriber reads; null for the jobs stream. */
  kinds: ReadonlySet<string> | null
  seenOpen: boolean
}

interface Channel<E> {
  key: string
  eventNames: readonly string[]
  url: (kinds: readonly string[]) => string
  parse: (data: string, eventName: string) => E | null
  kindOf: (e: E) => string | null
  subs: Set<Sub<E>>
  es: EventSource | null
  /** The kinds the open (or opening) connection carries. */
  connected: readonly string[]
  open: boolean
  backoff: number
  retry: ReturnType<typeof setTimeout> | null
  linger: ReturnType<typeof setTimeout> | null
  scheduled: boolean
}

const channels = new Map<string, Channel<unknown>>()

function withToken(params: URLSearchParams): string {
  const tokens = loadTokens()
  if (tokens?.accessToken) params.set('access_token', tokens.accessToken)
  const qs = params.toString()
  return qs ? `?${qs}` : ''
}

/** The URL of the Kubernetes state stream of a Sovereign for a list of kinds. */
export function k8sStreamURL(sovereignId: string, kinds: readonly string[]): string {
  const params = new URLSearchParams()
  if (kinds.length > 0) params.set('kinds', kinds.join(','))
  return `${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/k8s/stream${withToken(params)}`
}

/** The URL of the jobs stream of a deployment. */
export function jobsStreamURL(deploymentId: string): string {
  return `${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}/jobs/stream${withToken(new URLSearchParams())}`
}

/**
 * The id that stands for the Organization of the session where a Sovereign's
 * id goes (CMP-141): its compliance routes are under /api/v1/org/compliance,
 * and the API takes the Organization from the session, never from the URL.
 */
export const ORGANIZATION_HUB = '@organization'

/** The base of the compliance routes of a Sovereign, or of the Organization of the session for ORGANIZATION_HUB. */
export function complianceBase(sovereignId: string): string {
  return sovereignId === ORGANIZATION_HUB ? `${API_BASE}/v1/org/compliance` : `${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/compliance`
}

/** The URL of the compliance stream of a Sovereign, or of the Organization of the session. */
export function complianceStreamURL(sovereignId: string): string {
  return `${complianceBase(sovereignId)}/stream${withToken(new URLSearchParams())}`
}

/** The URL of the operations stream of the session. */
export function opsStreamURL(): string {
  return `${API_BASE}/v1/ops/stream${withToken(new URLSearchParams())}`
}

function parseOps(data: string): OpsHint | null {
  try {
    const h = JSON.parse(data) as OpsHint
    return h && typeof h.kind === 'string' ? h : null
  } catch {
    return null
  }
}

function parseCompliance(data: string, eventName: string): ComplianceFrame | null {
  try {
    const f = JSON.parse(data) as { seq?: unknown; cluster?: unknown; scopes?: unknown; kinds?: unknown }
    if (!f || typeof f.seq !== 'number') return null
    if (eventName === 'resync') return { type: 'resync', seq: f.seq }
    if (!Array.isArray(f.scopes) || !Array.isArray(f.kinds)) return null
    return { type: 'change', seq: f.seq, cluster: String(f.cluster ?? ''), scopes: f.scopes as ComplianceScopeRef[], kinds: f.kinds as string[] }
  } catch {
    return null
  }
}

function parseK8s(data: string): K8sStreamEvent | null {
  try {
    const ev = JSON.parse(data) as K8sStreamEvent
    // The "ready" frame of the connect and any frame without an object are not object events.
    if (!ev || typeof ev.kind !== 'string' || !ev.object || typeof ev.object !== 'object') return null
    if (ev.type !== 'ADDED' && ev.type !== 'MODIFIED' && ev.type !== 'DELETED') return null
    return ev
  } catch {
    return null
  }
}

function parseJobs(data: string): JobsHint | null {
  try {
    const h = JSON.parse(data) as JobsHint
    return h && typeof h.kind === 'string' ? h : null
  } catch {
    return null
  }
}

/** The union of the kinds of a channel's subscribers, sorted. */
function wanted<E>(ch: Channel<E>): string[] {
  const all = new Set<string>()
  for (const s of ch.subs) for (const k of s.kinds ?? []) all.add(k)
  return [...all].sort()
}

function covers(have: readonly string[], want: readonly string[]): boolean {
  return want.every((k) => have.includes(k))
}

function setOpen<E>(ch: Channel<E>, open: boolean): void {
  if (ch.open === open) return
  ch.open = open
  for (const s of [...ch.subs]) {
    if (open) {
      const again = s.seenOpen
      s.seenOpen = true
      s.listener.state(true)
      if (again) s.listener.reconnected()
    } else {
      s.listener.state(false)
    }
  }
}

function disconnect<E>(ch: Channel<E>): void {
  if (ch.es) {
    const es = ch.es
    ch.es = null
    es.onopen = null
    es.onerror = null
    try {
      es.close()
    } catch {
      /* already closed */
    }
  }
  setOpen(ch, false)
}

function connect<E>(ch: Channel<E>): void {
  ch.scheduled = false
  if (ch.subs.size === 0 || typeof EventSource === 'undefined') return
  const kinds = wanted(ch)
  if (ch.es && covers(ch.connected, kinds)) return
  disconnect(ch)
  if (ch.retry) {
    clearTimeout(ch.retry)
    ch.retry = null
  }
  ch.connected = kinds
  const es = openEventSource(ch.url(kinds), { withCredentials: true })
  ch.es = es
  es.onopen = () => {
    if (ch.es !== es) return
    ch.backoff = INITIAL_BACKOFF_MS
    setOpen(ch, true)
  }
  es.onerror = () => {
    if (ch.es !== es) return
    disconnect(ch)
    const wait = ch.backoff
    ch.backoff = Math.min(ch.backoff * 2, MAX_BACKOFF_MS)
    ch.retry = setTimeout(() => {
      ch.retry = null
      connect(ch)
    }, wait)
  }
  for (const name of ch.eventNames) {
    es.addEventListener(name, (msg) => {
      if (ch.es !== es) return
      const e = ch.parse((msg as MessageEvent).data as string, name)
      if (e === null) return
      const kind = ch.kindOf(e)
      for (const s of [...ch.subs]) {
        if (kind === null || s.kinds === null || s.kinds.has(kind)) s.listener.event(e)
      }
    })
  }
}

/** Connects once the current render's subscriptions are all in, so one commit opens one connection. */
function schedule<E>(ch: Channel<E>): void {
  if (ch.scheduled) return
  ch.scheduled = true
  queueMicrotask(() => connect(ch))
}

function subscribe<E>(
  key: string,
  make: () => Omit<Channel<E>, 'subs' | 'es' | 'connected' | 'open' | 'backoff' | 'retry' | 'linger' | 'scheduled'>,
  kinds: readonly string[] | null,
  listener: StreamListener<E>,
): () => void {
  let ch = channels.get(key) as Channel<E> | undefined
  if (!ch) {
    ch = { ...make(), subs: new Set(), es: null, connected: [], open: false, backoff: INITIAL_BACKOFF_MS, retry: null, linger: null, scheduled: false }
    channels.set(key, ch as Channel<unknown>)
  }
  const c = ch
  if (c.linger) {
    clearTimeout(c.linger)
    c.linger = null
  }
  const sub: Sub<E> = { listener, kinds: kinds === null ? null : new Set(kinds), seenOpen: false }
  c.subs.add(sub)
  if (c.open && (kinds === null || covers(c.connected, kinds))) {
    sub.seenOpen = true
    listener.state(true)
  } else {
    listener.state(false)
  }
  if (!c.retry) schedule(c)
  return () => {
    c.subs.delete(sub)
    if (c.subs.size > 0) return
    c.linger = setTimeout(() => {
      c.linger = null
      if (c.subs.size > 0) return
      if (c.retry) clearTimeout(c.retry)
      c.retry = null
      disconnect(c)
      channels.delete(c.key)
    }, LINGER_MS)
  }
}

/** Subscribes to the Kubernetes state stream of a Sovereign for some kinds. Returns the unsubscribe. */
export function subscribeK8s(sovereignId: string, kinds: readonly string[], listener: StreamListener<K8sStreamEvent>): () => void {
  const key = `k8s:${sovereignId}`
  return subscribe<K8sStreamEvent>(
    key,
    () => ({ key, eventNames: ['message'], url: (k) => k8sStreamURL(sovereignId, k), parse: parseK8s, kindOf: (e) => e.kind }),
    kinds,
    listener,
  )
}

/** Subscribes to the jobs stream of a deployment. Returns the unsubscribe. */
export function subscribeJobs(deploymentId: string, listener: StreamListener<JobsHint>): () => void {
  const key = `jobs:${deploymentId}`
  return subscribe<JobsHint>(
    key,
    () => ({ key, eventNames: ['jobs'], url: () => jobsStreamURL(deploymentId), parse: parseJobs, kindOf: () => null }),
    null,
    listener,
  )
}

/** Subscribes to the compliance stream of a Sovereign: every subscriber hears every frame. Returns the unsubscribe. */
export function subscribeCompliance(sovereignId: string, listener: StreamListener<ComplianceFrame>): () => void {
  const key = `compliance:${sovereignId}`
  return subscribe<ComplianceFrame>(
    key,
    () => ({ key, eventNames: ['change', 'resync'], url: () => complianceStreamURL(sovereignId), parse: parseCompliance, kindOf: () => null }),
    null,
    listener,
  )
}

/** Subscribes to the operations stream of the session: every subscriber hears every hint. Returns the unsubscribe. */
export function subscribeOps(listener: StreamListener<OpsHint>): () => void {
  const key = 'ops'
  return subscribe<OpsHint>(
    key,
    () => ({ key, eventNames: ['incident'], url: () => opsStreamURL(), parse: parseOps, kindOf: () => null }),
    null,
    listener,
  )
}

/** The number of open or opening connections (for tests). */
export function connectionCount(): number {
  let n = 0
  for (const ch of channels.values()) if (ch.es) n++
  return n
}

/** Closes every stream and forgets it (for tests). */
export function resetLiveStreams(): void {
  for (const ch of channels.values()) {
    if (ch.retry) clearTimeout(ch.retry)
    if (ch.linger) clearTimeout(ch.linger)
    ch.subs.clear()
    disconnect(ch)
  }
  channels.clear()
}
