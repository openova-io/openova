/**
 * ops.api.ts — the client of the operations pages (AIP-228): the incidents
 * and the judgements of ops-records, read through the operations routes of
 * catalyst-api, which name the Organization and the tier of the session.
 *
 *   GET  /api/v1/ops/incidents?state=&limit=             {items: Incident[]}, the newest first
 *   GET  /api/v1/ops/incidents/{id}                      the incident with its timeline and its signals
 *   POST /api/v1/ops/incidents/{id}/actions              {action, severity?, otherIncidentId?, signalId?}: the incident after the action
 *   GET  /api/v1/ops/judgements?judge=&outcome=&limit=   {items: Judgement[]}, the newest first
 *   GET  /api/v1/ops/stream                              the hints that make these reads read again
 *
 * The reads are live queries on the operations stream: a hint reads them
 * again, and they poll only while the stream is down. A refusal shows the
 * service's own sentence only for the caller's own mistake (a request the
 * service cannot take, an action the incident's state refuses); every other
 * answer a fixed sentence (refusalSentence).
 */

import { useQueryClient } from '@tanstack/react-query'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { useLiveQuery, type OpsHint } from '@/lib/useLiveQuery'

export type IncidentState = 'open' | 'mitigated' | 'resolved'

export interface Incident {
  id: string
  organization: string
  title: string
  /** 1 is the highest, 4 the lowest. */
  severity: number
  /** "rules", "agent" or "person": who set the severity last. */
  severitySetBy: string
  state: IncidentState
  openedBy: string
  openedAt: string
  resolvedAt?: string
  /** The incident this one was merged into. */
  parentId?: string
  problemId?: string
}

/** One entry of an incident's timeline. */
export interface IncidentEvent {
  id: number
  at: string
  actorKind: string
  actor: string
  kind: string
  data?: unknown
}

export interface Signal {
  id: string
  organization: string
  source: string
  kind: string
  /** "<kind>/<reference>" */
  entity: string
  cluster?: string
  severityFloor: number
  title: string
  body?: unknown
  state: string
  firstSeen: string
  lastSeen: string
  incidentId?: string
}

export interface IncidentDetail extends Incident {
  events: IncidentEvent[]
  signals: Signal[]
}

export interface Judgement {
  id: string
  organization: string
  judge: string
  subjectKind: string
  subjectId: string
  offered?: unknown
  ruleResult?: unknown
  answer?: unknown
  /** "undecided" until the judge answers or its deadline passes. */
  outcome: string
  askedAt: string
  deadlineAt: string
  answeredAt?: string
}

export type IncidentAction =
  | { action: 'acknowledge' }
  | { action: 'resolve' }
  | { action: 'set_severity'; severity: number }
  | { action: 'merge'; otherIncidentId: string }
  | { action: 'detach'; signalId: string }

/** The outcomes the judgements list can be narrowed to ('' is every one). */
export const OUTCOMES = ['undecided', 'applied', 'rejected_invalid', 'late_applied', 'late_rejected', 'timeout', 'unavailable'] as const

/**
 * The session tiers that may act on an incident. catalyst-api passes these on
 * (opsproxy.go sessionTiers, and an Organization's own org-admin as admin) and
 * turns every other tier, the empty one included, into viewer, which
 * ops-records refuses (403 tier_too_low).
 */
export const ACTING_TIERS: readonly string[] = ['developer', 'operator', 'admin', 'owner', 'org-admin']

/** How many rows a list page reads; a page that gets this many says it shows only the newest. */
export const LIST_LIMIT = 200

/**
 * How many incidents of one state the merge dialog reads: the most ops-records
 * gives. Its list route takes only `state` and `limit` (api.go listIncidents
 * and limitOf), clamps `limit` to `MaxLimit` = 1000 (store.go), and orders by
 * `opened_at DESC, id DESC` with no cursor (postgres.go). It takes no
 * Organization filter: a sovereign-admin reads every Organization. So a list
 * shorter than this is complete, and a full one holds only the newest.
 */
export const MERGE_LIMIT = 1000

/** A refusal: the HTTP status, its code (the service's, else http-<status>) and the sentence the page shows. */
export class OpsError extends Error {
  readonly status: number
  readonly code: string
  constructor(status: number, code: string, message: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

export const NOT_ALLOWED = 'You are not allowed to do this.'
export const SIGNED_OUT = 'Your session has ended; sign in again.'
export const NO_NETWORK = 'The server cannot be reached from this browser.'
export const READ_ONLY = 'Your role may read incidents but not act on them.'
export const NO_SUCH_INCIDENT = 'No such incident.'
export const UNREACHABLE = 'The operations records service cannot be reached.'
export const UNCONFIGURED = 'The operations records service is not set up on this Sovereign.'
export const STORE_FAILED = 'The records cannot be read or written now.'

/** The service's sentence as a sentence: a capital first letter and a full stop. */
function asSentence(text: string): string {
  const t = text.trim()
  const s = t.charAt(0).toUpperCase() + t.slice(1)
  return /[.!?]$/.test(s) ? s : `${s}.`
}

/**
 * The sentence a refusal shows. The detail of the service is shown only for
 * the caller's own mistake: 400 invalid_request and 409 invalid_state. A raw
 * body is never shown.
 */
export function refusalSentence(status: number, code: string, detail: unknown): string {
  const own = (status === 400 && code === 'invalid_request') || (status === 409 && code === 'invalid_state')
  if (own && typeof detail === 'string' && detail.trim() !== '') return asSentence(detail)
  if (status === 403 && code === 'tier_too_low') return READ_ONLY
  if (status === 401) return SIGNED_OUT
  if (status === 403) return NOT_ALLOWED
  if (status === 404 && code === 'not_found') return NO_SUCH_INCIDENT
  if (status === 503 && code === 'ops-records-unconfigured') return UNCONFIGURED
  if (status === 502 || status === 503) return UNREACHABLE
  if (status === 500 && code === 'store_failed') return STORE_FAILED
  return `The server answered ${status}.`
}

export function sentenceOf(e: unknown): string {
  if (e instanceof Error && e.message) return e.message
  return 'The request failed.'
}

async function call<T>(url: string, init?: RequestInit): Promise<T> {
  let res: Response
  try {
    res = await authedFetch(url, init)
  } catch {
    // The request never got an answer (the network is down): a fixed sentence, not the browser's own text.
    throw new OpsError(0, 'network', NO_NETWORK)
  }
  const text = await res.text()
  let body: unknown = null
  try {
    body = text ? JSON.parse(text) : null
  } catch {
    body = null
  }
  if (!res.ok) {
    // The shape of the service and of the proxy: an object with its code in error and its sentence in detail.
    const b = (body !== null && typeof body === 'object' && !Array.isArray(body) ? body : {}) as { error?: unknown; detail?: unknown }
    const code = typeof b.error === 'string' && b.error !== '' ? b.error : `http-${res.status}`
    throw new OpsError(res.status, code, refusalSentence(res.status, code, b.detail))
  }
  if (body === null || typeof body !== 'object') throw new OpsError(res.status, 'not-json', `The server answered ${res.status} without a record.`)
  return body as T
}

const BASE = `${API_BASE}/v1/ops`

function query(params: Record<string, string>): string {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) if (v !== '') q.set(k, v)
  const s = q.toString()
  return s ? `?${s}` : ''
}

/** The list of an answer. The service always sends an array; any other answer is not its record, never an empty list. */
function items<T>(b: { items?: unknown }): T[] {
  if (!Array.isArray(b.items)) throw new OpsError(200, 'not-a-list', 'The server answered without a list.')
  return b.items as T[]
}

/** An incident with its timeline and its signals. The service always sends both as arrays; any other answer is not its record. */
function detail(d: IncidentDetail): IncidentDetail {
  if (!Array.isArray(d.events) || !Array.isArray(d.signals)) throw new OpsError(200, 'not-a-record', 'The server answered without the timeline and the signals of the incident.')
  return d
}

export async function getIncidents(state: string, limit: number = LIST_LIMIT): Promise<Incident[]> {
  return items(await call<{ items?: unknown }>(`${BASE}/incidents${query({ state, limit: String(limit) })}`))
}

export async function getIncident(id: string): Promise<IncidentDetail> {
  return detail(await call<IncidentDetail>(`${BASE}/incidents/${encodeURIComponent(id)}`))
}

export async function getJudgements(outcome: string, judge: string): Promise<Judgement[]> {
  return items(await call<{ items?: unknown }>(`${BASE}/judgements${query({ outcome, judge, limit: String(LIST_LIMIT) })}`))
}

export async function postAction(id: string, body: IncidentAction): Promise<IncidentDetail> {
  return detail(
    await call<IncidentDetail>(`${BASE}/incidents/${encodeURIComponent(id)}/actions`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    }),
  )
}

const KEY = ['ops'] as const

/**
 * Whether a hint concerns the incident id: a change of it, and a hint that
 * names no incident (a judgement's outcome, which may change any incident).
 * A merge sends one hint for each incident it touches, so it needs no rule.
 */
export function concernsIncident(id: string): (h: OpsHint) => boolean {
  return (h) => h.incidentId === id || !h.incidentId
}

// The reads do not retry: a refusal shows at once with its own "Read again" (the app's default is one retry).
export function useIncidents(state: string, limit: number = LIST_LIMIT) {
  return useLiveQuery({ queryKey: [...KEY, 'incidents', state, limit], queryFn: () => getIncidents(state, limit), sovereignId: '', ops: true, retry: false })
}

export function useIncident(id: string) {
  return useLiveQuery({ queryKey: [...KEY, 'incident', id], queryFn: () => getIncident(id), sovereignId: '', ops: concernsIncident(id), enabled: id !== '', retry: false })
}

export function useJudgements(outcome: string, judge: string) {
  return useLiveQuery({ queryKey: [...KEY, 'judgements', outcome, judge], queryFn: () => getJudgements(outcome, judge), sovereignId: '', ops: true, retry: false })
}

/**
 * An action on the incident id. The answer is the incident after the action:
 * it replaces the cached incident at once, and the lists read again. A
 * refusal of the incident's state (another person acted first) reads the
 * incident again, so the page shows the state that refused it.
 */
export function useIncidentAction(id: string): (body: IncidentAction) => Promise<IncidentDetail> {
  const qc = useQueryClient()
  return async (body) => {
    let d: IncidentDetail
    try {
      d = await postAction(id, body)
    } catch (e) {
      if (e instanceof OpsError && (e.status === 409 || e.status === 404)) void qc.invalidateQueries({ queryKey: [...KEY, 'incident', id] })
      throw e
    }
    // A read of the incident still in flight would overwrite the answer with the state before the action.
    await qc.cancelQueries({ queryKey: [...KEY, 'incident', id] })
    qc.setQueryData([...KEY, 'incident', id], d)
    void qc.invalidateQueries({ queryKey: [...KEY, 'incidents'] })
    if (body.action === 'merge') {
      void qc.invalidateQueries({ queryKey: [...KEY, 'incident', body.otherIncidentId] })
      // ops-records follows a target that was itself merged to the incident it went into; the answer's parent names it.
      if (d.parentId && d.parentId !== body.otherIncidentId) void qc.invalidateQueries({ queryKey: [...KEY, 'incident', d.parentId] })
    }
    return d
  }
}

/** A time as YYYY-MM-DD HH:MM UTC ('' for none). */
export function when(t?: string): string {
  if (!t) return ''
  const d = new Date(t)
  if (Number.isNaN(d.getTime())) return t
  return `${d.toISOString().slice(0, 16).replace('T', ' ')} UTC`
}

/** The severity as the pages show it: S1 is the highest. */
export function severityLabel(n: number): string {
  return Number.isInteger(n) && n >= 1 && n <= 4 ? `S${n}` : `S?`
}

/** The details of a timeline entry: the change of a severity, else the entry's fields. */
export function eventText(e: IncidentEvent): string {
  const d = e.data
  if (d === null || typeof d !== 'object' || Array.isArray(d)) return ''
  const f = d as Record<string, unknown>
  if (e.kind === 'severity' && typeof f.from === 'number' && typeof f.to === 'number') return `${severityLabel(f.from)} → ${severityLabel(f.to)}`
  return Object.entries(f)
    .map(([k, v]) => `${k}: ${Array.isArray(v) ? v.join(', ') : typeof v === 'object' && v !== null ? JSON.stringify(v) : String(v)}`)
    .join('; ')
}

/** An outcome or a state as words. */
export function words(v: string): string {
  return v.replace(/_/g, ' ')
}
