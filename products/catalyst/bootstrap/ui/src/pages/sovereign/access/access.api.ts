/**
 * access.api.ts — the client of the access pages (ACC-122): the access routes
 * of catalyst-api (targets and grants, which write to Git and read the state
 * from the cache) and the generic list of the AccessSession kind of
 * bp-guacamole. The reads are live queries: an event of the kind invalidates
 * them, and they poll only while the stream is down.
 *
 *   GET    /api/v1/sovereigns/{id}/access/targets
 *   PUT    /api/v1/sovereigns/{id}/access/targets/{ns}/{name}      {spec} (If-Match: absent when adding)
 *   DELETE /api/v1/sovereigns/{id}/access/targets/{ns}/{name}
 *   GET    /api/v1/sovereigns/{id}/access/grants
 *   POST   /api/v1/sovereigns/{id}/access/grants                   {namespace, target, reason, ticket?, notBefore, notAfter}
 *   POST   /api/v1/sovereigns/{id}/access/grants/{ns}/{name}/approvals
 *   DELETE /api/v1/sovereigns/{id}/access/grants/{ns}/{name}       (withdraw, reject or revoke)
 *   GET    /api/v1/sovereigns/{id}/k8s/accesssession
 *   GET    /api/v1/sovereigns/{id}/k8s/accesstarget/{ns}/{name}    (the full object, read again just before an edit's save)
 *
 * A refusal shows the route's own sentence only for the refusals of a
 * caller's own mistake; every other answer a fixed sentence (refusalSentence).
 */

import { useQueryClient } from '@tanstack/react-query'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { deriveCallerTier } from '@/shared/lib/useCatalogAdmin'
import { useLiveQuery } from '@/lib/useLiveQuery'

/** The refusal code of a Sovereign whose cache has no access kinds: bp-guacamole is not installed. */
export const NOT_INSTALLED = 'access-not-installed'

export interface AccessTargetRow {
  namespace: string
  name: string
  displayName?: string
  kind: string
  selector?: Record<string, string>
  approvalRequired: boolean
  approvalCount: number
  approverMinTier: string
  requesterMinTier: string
  maxDuration: string
  ready: string
  mayRequest: boolean
  mayApprove: boolean
}

export interface AccessGrantRow {
  namespace: string
  name: string
  target: string
  subject: string
  reason: string
  ticket?: string
  notBefore: string
  notAfter: string
  approvals?: { by: string; at: string }[]
  approvalsNeeded: number
  approvalForced?: boolean
  suspended: boolean
  suspendReason?: string
  phase: string
  inForce: boolean
  message: string
  changeId?: string
}

/** An AccessSession object as the generic list returns it (the fields the page shows). */
export interface AccessSessionObject {
  metadata: { namespace?: string; name: string; uid: string; creationTimestamp?: string }
  spec?: {
    targetRef?: { name: string }
    grantRef?: { name: string }
    subject?: { email: string }
    breakGlass?: { reason: string }
    controls?: { keystrokes?: boolean }
    notAfter?: string
  }
  status?: {
    phase?: string
    startedAt?: string
    endedAt?: string
    endReason?: string
    /** end is missing where the recorder did not state its last piece: the recording is sealed as far as it is stored. */
    recording?: { state?: string; retainUntil?: string; lockedUntil?: string; end?: string }
    review?: SessionReview
  }
}

/**
 * The review of a recorded session (ACC-204), as the access-controller writes
 * it on status.review. A finding counts its offset on one of two clocks:
 * `session` from status.startedAt (a rule of the target), `recording` from the
 * first byte of the typescript (the model reviewer).
 */
export interface SessionReview {
  state?: 'off' | 'pending' | 'reviewed'
  verdict?: string
  summary?: string
  findings?: SessionFinding[]
}

export interface SessionFinding {
  id: string
  ruleId?: string
  severity?: 'low' | 'medium' | 'high' | 'critical'
  offsetSeconds: number
  clock: 'session' | 'recording'
  evidence?: string
  source?: string
  excerpt?: string
  action?: '' | 'none' | 'end-session' | 'hold'
  disposition?: FindingDisposition
}

export interface FindingDisposition {
  by: string
  at?: string
  decision: 'confirmed' | 'dismissed'
  comment?: string
}

export interface AccessTargetSpec {
  kind: string
  displayName?: string
  pod?: { selector: Record<string, string> }
  policy?: {
    approval?: { required?: boolean; count?: number; approvers?: { minTier?: string } }
    maxDuration?: string
    requesters?: { minTier?: string }
    [other: string]: unknown
  }
  [other: string]: unknown
}

export interface GrantRequest {
  namespace: string
  target: string
  reason: string
  ticket?: string
  notBefore?: string
  notAfter: string
}

/** A refusal of the API: the HTTP status, its code (the route's, else http-<status>) and the sentence the page shows (refusalSentence). */
export class AccessError extends Error {
  readonly status: number
  readonly code: string
  constructor(status: number, code: string, message: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

const TIERS = ['viewer', 'developer', 'operator', 'admin', 'owner']

/**
 * Whether a tier is at least another (viewer < developer < operator < admin < owner); an unknown tier is not.
 * An empty or unknown minimum is admin, as the route reads it.
 */
export function atLeast(tier: string, min: string): boolean {
  const have = TIERS.indexOf(tier.toLowerCase())
  const need = TIERS.indexOf((min || '').toLowerCase())
  return have >= 0 && have >= (need >= 0 ? need : TIERS.indexOf('admin'))
}

/**
 * The tier the access routes give a session (caller.go callerOf): a Sovereign
 * session has the highest of its tier claim and its catalyst-<tier> realm
 * roles; any other tier claim (an Organization session) is taken as it is.
 */
export function callerTier(tier: string, roles: string[]): string {
  const claim = tier.trim().toLowerCase()
  if (claim !== '' && !TIERS.includes(claim)) return claim
  const fromRoles = deriveCallerTier('', roles)
  return TIERS.indexOf(fromRoles) > TIERS.indexOf(claim) ? fromRoles : claim
}

function base(id: string): string {
  return `${API_BASE}/v1/sovereigns/${encodeURIComponent(id)}`
}

function named(ns: string, name: string): string {
  return `${encodeURIComponent(ns)}/${encodeURIComponent(name)}`
}

/**
 * The refusals of the access routes that are the caller's own mistake, by
 * status (catalyst-api internal/accessintent: doc.go lists them per route,
 * targets.go, grants.go and state.go write them): their message is the
 * route's own sentence for the person, so the page shows it as it is.
 */
const OWN_MISTAKES: Record<number, readonly string[]> = {
  409: ['target-not-in-git', 'grant-not-in-git', 'target-in-use', 'grant-suspended', 'not-pending', 'already-approved', 'not-suspendable', 'not-suspended', 'disposed'],
  422: [
    'decision-invalid',
    'comment-invalid',
    'schema-invalid',
    'account-not-allowed',
    'email-invalid',
    'reason-invalid',
    'ticket-invalid',
    'window-invalid',
    'window-too-long',
    'window-in-past',
    'window-too-far',
  ],
}

export const NOT_ALLOWED = 'You are not allowed to do this.'
/** The 409 conflict of a file that changed between the route's read and its commit: its message names repository paths. */
export const CHANGED = 'This was changed by someone else. Reload and try again.'

/**
 * The sentence a refusal shows: the route's message for a refusal of the
 * caller's own mistake, a fixed sentence for 401 and 403, and for every other
 * answer (another status, another code, a body that is not the route's shape,
 * plain text) a fixed sentence with the status. A raw body is never shown.
 */
export function refusalSentence(status: number, code: string, message: unknown): string {
  if (status === 401 || status === 403) return NOT_ALLOWED
  if (status === 409 && code === 'conflict') return CHANGED
  if ((OWN_MISTAKES[status] ?? []).includes(code) && typeof message === 'string' && message.trim() !== '') return message.trim()
  return `The server answered ${status}.`
}

async function call<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await authedFetch(url, init)
  const text = await res.text()
  let body: unknown = null
  try {
    body = text ? JSON.parse(text) : null
  } catch {
    body = null
  }
  if (!res.ok) {
    // The route's shape is an object with its code in error and its sentence in message.
    const b = (body !== null && typeof body === 'object' && !Array.isArray(body) ? body : {}) as { error?: unknown; message?: unknown }
    const code = typeof b.error === 'string' && b.error !== '' ? b.error : `http-${res.status}`
    throw new AccessError(res.status, code, refusalSentence(res.status, code, b.message))
  }
  return body as T
}

function send<T>(url: string, method: string, body?: unknown, extra?: Record<string, string>): Promise<T> {
  const headers = { ...(body === undefined ? {} : { 'Content-Type': 'application/json' }), ...(extra ?? {}) }
  return call<T>(url, {
    method,
    headers: Object.keys(headers).length > 0 ? headers : undefined,
    body: body === undefined ? undefined : JSON.stringify(body),
  })
}

export async function getTargets(id: string): Promise<AccessTargetRow[]> {
  return (await call<{ items?: AccessTargetRow[] }>(`${base(id)}/access/targets`)).items ?? []
}

export async function getGrants(id: string): Promise<AccessGrantRow[]> {
  return (await call<{ items?: AccessGrantRow[] }>(`${base(id)}/access/grants`)).items ?? []
}

/** Every AccessSession of the Sovereign, page after page of the generic list. */
export async function getAccessSessions(id: string): Promise<AccessSessionObject[]> {
  const out: AccessSessionObject[] = []
  let next = ''
  do {
    const q = new URLSearchParams({ limit: '5000' })
    if (next) q.set('continue', next)
    const page = await call<{ items?: AccessSessionObject[]; continue?: string }>(`${base(id)}/k8s/accesssession?${q.toString()}`)
    out.push(...(page.items ?? []))
    next = page.continue ?? ''
  } while (next)
  return out
}

/** The full AccessTarget, so an edit keeps the fields its dialog does not show. */
export function getTargetObject(id: string, ns: string, name: string): Promise<{ spec: AccessTargetSpec }> {
  return call<{ spec: AccessTargetSpec }>(`${base(id)}/k8s/accesstarget/${named(ns, name)}`)
}

/**
 * Writes a target. An add sends If-Match: absent, so the route answers 409
 * conflict instead of replacing the whole spec of a target that exists.
 */
export function putTarget(id: string, ns: string, name: string, spec: AccessTargetSpec, add = false): Promise<unknown> {
  return send(`${base(id)}/access/targets/${named(ns, name)}`, 'PUT', { spec }, add ? { 'If-Match': 'absent' } : undefined)
}

export function deleteTarget(id: string, ns: string, name: string): Promise<unknown> {
  return send(`${base(id)}/access/targets/${named(ns, name)}`, 'DELETE')
}

export function requestGrant(id: string, r: GrantRequest): Promise<{ grant?: AccessGrantRow }> {
  return send(`${base(id)}/access/grants`, 'POST', r)
}

export function approveGrant(id: string, ns: string, name: string): Promise<unknown> {
  return send(`${base(id)}/access/grants/${named(ns, name)}/approvals`, 'POST', {})
}

/** Withdraws (the subject), rejects (a pending grant) or revokes (an approved one). */
export function deleteGrant(id: string, ns: string, name: string): Promise<unknown> {
  return send(`${base(id)}/access/grants/${named(ns, name)}`, 'DELETE')
}

/**
 * A reviewer's disposition of one finding (ACC-204). catalyst-api checks the
 * reviewer and forwards it to the access-controller, which commits it on the
 * session; the page never calls the broker itself.
 */
export function disposeFinding(
  id: string,
  ns: string,
  name: string,
  finding: string,
  decision: 'confirmed' | 'dismissed',
  comment: string,
): Promise<{ disposition?: FindingDisposition }> {
  return send(`${base(id)}/access/sessions/${named(ns, name)}/findings/${encodeURIComponent(finding)}/disposition`, 'POST', { decision, comment })
}

/** The address of the access client of bp-guacamole for a grant. */
export function clientURL(fqdn: string, ns: string, grant: string): string {
  return `https://guacamole.${fqdn}/connect?${new URLSearchParams({ namespace: ns, grant }).toString()}`
}

/** The address of the player of bp-guacamole that observes a session still recording, by its UID. */
export function watchURL(fqdn: string, uid: string): string {
  return `https://guacamole.${fqdn}/replay/${encodeURIComponent(uid)}?follow=true`
}

/** Whether the keeping time of a session's recording has ended: replay ends then, and the removal follows (ACC-643). */
export function keepingTimeEnded(s: AccessSessionObject): boolean {
  return Date.parse(s.status?.recording?.retainUntil ?? '') <= Date.now()
}

/**
 * When the removal of a recording is due at the latest, the later of two ends:
 * the object locks of its chunks end up to a day after its keeping time, and
 * the lock of its seal ends at lockedUntil, which is later still for a
 * recording that was sealed late (ACC-651).
 */
export function removalDue(s: AccessSessionObject): string {
  const end = Date.parse(s.status?.recording?.retainUntil ?? '')
  if (Number.isNaN(end)) return ''
  const locked = Date.parse(s.status?.recording?.lockedUntil ?? '') || 0
  return when(new Date(Math.max(end + 24 * 60 * 60 * 1000, locked)).toISOString())
}

/** The recording player, opened at a moment on the recording's clock (ACC-204). */
export function replayAt(fqdn: string, uid: string, seconds: number): string {
  const t = String(Math.max(0, Math.floor(seconds)))
  return `https://guacamole.${fqdn}/replay/${encodeURIComponent(uid)}?${new URLSearchParams({ t }).toString()}`
}

/** m:ss, or h:mm:ss from one hour. */
export function offsetText(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds))
  const h = Math.floor(s / 3600)
  const m = Math.floor((s % 3600) / 60)
  const ss = String(s % 60).padStart(2, '0')
  return h > 0 ? `${h}:${String(m).padStart(2, '0')}:${ss}` : `${m}:${ss}`
}

/** The moment of a finding, with its clock named. */
export function momentOf(f: SessionFinding): string {
  return f.clock === 'recording'
    ? `${offsetText(f.offsetSeconds)} on the recording's clock`
    : `${offsetText(f.offsetSeconds)} on the session's clock`
}

/** Rule findings (session clock) first, then model findings (recording clock); each by its offset. */
export function orderedFindings(findings: SessionFinding[]): SessionFinding[] {
  const rank = (f: SessionFinding) => (f.clock === 'session' ? 0 : 1)
  return [...findings].sort((a, b) => rank(a) - rank(b) || a.offsetSeconds - b.offsetSeconds)
}

export type FindingState = 'pending' | 'committed' | 'reviewed'

/** The state of a finding: reviewed once the controller wrote its disposition, committed once the route answered. */
export function findingState(f: SessionFinding, committed: boolean): FindingState {
  if (f.disposition) return 'reviewed'
  return committed ? 'committed' : 'pending'
}

/** What the controller did on the finding: ended the session, held the subject's grants, or nothing. */
export function actionText(f: SessionFinding): string {
  if (f.action === 'end-session') return 'ended the session'
  if (f.action === 'hold') return "held: the subject's grants are suspended"
  return ''
}

/** Whether a grant waits for approvals: fewer than it needs, not suspended, not ended. */
export function isPending(g: AccessGrantRow): boolean {
  const ended = g.phase === 'Expired' || g.phase === 'Invalid'
  return !g.suspended && !ended && (g.approvals?.length ?? 0) < g.approvalsNeeded
}

/** Parses a duration of the form 1h30m, 45m or 90s into milliseconds (0 when it is not one). */
export function durationMs(d: string): number {
  const m = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/.exec(d.trim())
  if (!m || d.trim() === '') return 0
  return ((Number(m[1] ?? 0) * 60 + Number(m[2] ?? 0)) * 60 + Number(m[3] ?? 0)) * 1000
}

const KEY = ['live', 'access'] as const

export function useAccessTargets(id: string) {
  return useLiveQuery({ queryKey: [...KEY, 'targets', id], queryFn: () => getTargets(id), sovereignId: id, kinds: ['accesstarget'], enabled: id !== '', retry: false })
}

export function useAccessGrants(id: string) {
  return useLiveQuery({
    queryKey: [...KEY, 'grants', id],
    queryFn: () => getGrants(id),
    sovereignId: id,
    kinds: ['accessgrant', 'accesstarget'],
    enabled: id !== '',
    retry: false,
  })
}

export function useAccessSessionList(id: string) {
  return useLiveQuery({ queryKey: [...KEY, 'session-list', id], queryFn: () => getAccessSessions(id), sovereignId: id, kinds: ['accesssession'], enabled: id !== '', retry: false })
}

/** Reads every access query again after a write; the stream brings the state the write leads to. */
export function useAccessRefresh(): () => void {
  const qc = useQueryClient()
  return () => void qc.invalidateQueries({ queryKey: [...KEY] })
}

/** The sentence of a failed read or write. */
export function sentenceOf(e: unknown): string {
  if (e instanceof Error && e.message) return e.message
  return 'The request failed.'
}

/** A time as YYYY-MM-DD HH:MM UTC ('' for none). */
export function when(t?: string): string {
  if (!t) return ''
  const d = new Date(t)
  if (Number.isNaN(d.getTime())) return t
  return `${d.toISOString().slice(0, 16).replace('T', ' ')} UTC`
}
