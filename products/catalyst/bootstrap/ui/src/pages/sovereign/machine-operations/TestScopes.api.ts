/**
 * TestScopes.api.ts — the reads and writes of the tab Test scopes of
 * /machine-operations (INF-520): every TestScope and every MachineRun of kind
 * test of the Sovereign, in every namespace (a scope lives in the namespace of
 * the machines it lets an agent test, and its runs beside it), the kill of a
 * scope (INF-515's route, as it is) and the approval of a test run.
 *
 * What a row offers mirrors the API's own rules (operations.KillState, and the
 * refusals of the approval route in the order the route checks them); it only
 * decides what the screen offers: the API decides every write.
 */

import { useQueryClient } from '@tanstack/react-query'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { useLiveQuery } from '@/lib/useLiveQuery'
import { MachineOpsError, NOT_ALLOWED, type OpsObject } from './machineOps.api'

/** The annotation the kill route writes on a TestScope: when the kill was asked for. */
export const KILL_REQUESTED_AT = 'machines.openova.io/kill-requested-at'

/** The phases after which a run takes no approval any more (runs.go finished, and Killed). */
const ENDED: readonly string[] = ['Succeeded', 'PartiallyFailed', 'Failed', 'Cancelled', 'Killed']

/**
 * The sentence of each refusal of the kill and approval routes, by status and
 * code: a fixed sentence, never the raw body.
 */
const SENTENCES: Record<string, string> = {
  '403 self-approval': 'You asked for this run; another sovereign-admin approves it.',
  '403 not-an-approver': 'The test scope does not name you among its approvers.',
  '403 cluster-forbidden': 'The cluster does not let the platform change this.',
  '404 scope-not-found': 'The test scope is gone.',
  '404 run-not-found': 'The test run is gone.',
  '404 cluster-not-found': 'The cluster that holds this is not known.',
  '404 machines-not-installed': 'Machine operations are not installed on this cluster.',
  '409 run-finished': 'The test run has ended.',
  '409 run-started': 'The test run has started; an approval no longer changes it.',
  '409 run-cancelled': 'The cancellation of the test run was asked for.',
  '409 approvals-full': 'The test run holds the most approvals it may.',
  '409 scope-disabled': 'The test scope is switched off.',
  '409 scope-killed': 'The test scope is killed until a sovereign-admin re-arms it.',
  '409 scope-expired': 'The test scope has expired.',
  '409 conflict': 'This changed since it was read. Try again.',
  '422 scope-invalid': 'The test scope is not valid; correct it first.',
  '422 run-invalid': 'The cluster refused the change of the test run.',
  '502 cluster-failed': 'The cluster could not be reached. Try again in a moment.',
}

/** The sentence of a refusal of these routes. */
export function testRefusal(status: number, code: string): string {
  const s = SENTENCES[`${status} ${code}`]
  if (s) return s
  if (status === 401 || status === 403) return NOT_ALLOWED
  if (status === 503) return 'The Sovereign cannot be read right now. Try again in a moment.'
  return `The server answered ${status}.`
}

async function call<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await authedFetch(url, init)
  const raw = await res.text()
  let body: unknown = null
  try {
    body = raw ? JSON.parse(raw) : null
  } catch {
    body = null
  }
  if (!res.ok) {
    const b = (body !== null && typeof body === 'object' && !Array.isArray(body) ? body : {}) as { error?: unknown }
    const code = typeof b.error === 'string' && b.error !== '' ? b.error : `http-${res.status}`
    throw new MachineOpsError(res.status, code, testRefusal(res.status, code))
  }
  return body as T
}

const sovereign = (id: string) => `${API_BASE}/v1/sovereigns/${encodeURIComponent(id)}`

/** Every object of a kind in every namespace, page after page of the generic list. */
export async function listAll(id: string, kind: string): Promise<OpsObject[]> {
  const items: OpsObject[] = []
  let next = ''
  do {
    const q = new URLSearchParams({ limit: '5000' })
    if (next) q.set('continue', next)
    const page = await call<{ items?: OpsObject[]; continue?: string }>(`${sovereign(id)}/k8s/${encodeURIComponent(kind)}?${q.toString()}`)
    items.push(...(page.items ?? []))
    next = page.continue ?? ''
  } while (next)
  return items
}

/** The answer of the kill route. */
export interface Killed {
  namespace: string
  name: string
  requestedAt: string
  rearmAfter?: string
}

/** The answer of the approval route. */
export interface Approval {
  namespace: string
  name: string
  scope: string
  phase?: string
  approvers?: string[]
  approved?: boolean
  cancelRequested: boolean
}

/** The path id of a write: the cluster that holds the row's copy, else the Sovereign. */
const pathId = (id: string, o: OpsObject) => o.cluster || id

const nsName = (o: OpsObject) => `${encodeURIComponent(o.metadata.namespace ?? '')}/${encodeURIComponent(o.metadata.name)}`

/** Kills a TestScope: INF-515's route, as it is. */
export function killScope(id: string, scope: OpsObject): Promise<Killed> {
  return call<Killed>(`${sovereign(pathId(id, scope))}/test-scopes/${nsName(scope)}/kill`, { method: 'POST' })
}

/** Adds the session's approval to a test run; the route takes no body. */
export function approveRun(id: string, run: OpsObject): Promise<Approval> {
  return call<Approval>(`${sovereign(pathId(id, run))}/test-runs/${nsName(run)}/approvals`, { method: 'POST' })
}

const RFC3339 = /^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]\d{2}:\d{2})$/

/** The time of an RFC 3339 text in milliseconds, or null. */
function timeOf(v: unknown): number | null {
  if (typeof v !== 'string' || !RFC3339.test(v)) return null
  const t = Date.parse(v)
  return Number.isNaN(t) ? null : t
}

/**
 * Whether a TestScope is killed, as operations.KillState reads it: the later
 * of status.killedAt and the kill annotation, which holds until spec.rearmAfter
 * when that comes after it; an annotation that is not a time kills the scope.
 */
export function killState(o: OpsObject, now: number): { at: number | null; killed: boolean; unreadable: boolean } {
  let at = timeOf(o.status?.killedAt)
  const rearm = timeOf(o.spec?.rearmAfter)
  const holds = () => rearm === null || (at !== null && rearm <= at) || now < rearm
  const text = o.metadata.annotations?.[KILL_REQUESTED_AT]
  if (text !== undefined) {
    const requested = timeOf(text.trim())
    if (requested === null) {
      if (at === null || !holds()) at = now
      return { at, killed: true, unreadable: true }
    }
    if (at === null || requested > at) at = requested
  }
  if (at === null) return { at: null, killed: false, unreadable: false }
  return { at, killed: holds(), unreadable: false }
}

export type ScopeState = 'Switched off' | 'Killed' | 'Expired' | 'Armed'

/** The state of a TestScope, in the order the API bars a run: switched off, killed, expired. */
export function scopeState(o: OpsObject, now: number): ScopeState {
  if (o.spec?.enabled !== true) return 'Switched off'
  if (killState(o, now).killed) return 'Killed'
  const expires = timeOf(o.spec?.expiresAt)
  if (expires === null || now >= expires) return 'Expired'
  return 'Armed'
}

const strings = (v: unknown): string[] => (Array.isArray(v) ? v.filter((s): s is string => typeof s === 'string') : [])

const same = (a: string, b: string) => a.trim().toLowerCase() === b.trim().toLowerCase()

/** The approvers a TestScope names. */
export const approversOf = (o: OpsObject): string[] => strings(o.spec?.approvers)

/** The people who approved a run. */
export function approvalsOf(run: OpsObject): string[] {
  const list = run.spec?.approvals
  return (Array.isArray(list) ? (list as Array<{ by?: unknown }>) : []).flatMap((a) => (typeof a?.by === 'string' ? [a.by] : []))
}

/** The name of the TestScope a test run runs under. */
export const scopeNameOf = (run: OpsObject): string => {
  const ref = run.spec?.policyRef as { name?: unknown } | undefined
  return typeof ref?.name === 'string' ? ref.name : ''
}

/** The key that joins a run to its scope: the cluster, the namespace and the scope's name. */
export const scopeKey = (cluster: string | undefined, namespace: string | undefined, name: string) => `${cluster ?? ''}|${namespace ?? ''}|${name}`

/**
 * Why the session cannot approve a test run, in the order the approval route
 * refuses; '' when it may.
 */
export function approveBlock(run: OpsObject, scope: OpsObject | undefined, me: { email: string; approver: boolean }, now: number): string {
  const phase = typeof run.status?.phase === 'string' ? run.status.phase : ''
  if (ENDED.includes(phase)) return 'The run has ended.'
  if (run.status?.startedAt) return 'The run has started.'
  if (run.spec?.cancelRequested === true) return 'Its cancellation was asked for.'
  if (!me.approver) return 'Approving needs a sovereign-admin of tier admin or owner.'
  if (same(String(run.spec?.requestedBy ?? ''), me.email)) return 'You asked for it; another sovereign-admin approves it.'
  if (!scope) return 'Its test scope is gone.'
  const state = scopeState(scope, now)
  if (state !== 'Armed') return `Its test scope is ${state.toLowerCase()}.`
  if (!approversOf(scope).some((a) => same(a, me.email))) return 'The test scope does not name you among its approvers.'
  if (approvalsOf(run).some((a) => same(a, me.email))) return 'You approved it.'
  return ''
}

export interface TestScopesData {
  scopes: OpsObject[]
  runs: OpsObject[]
}

const KEY = ['live', 'machine-ops', 'test-scopes'] as const

/** Every TestScope and every test run of the Sovereign, read live on both kinds. */
export function useTestScopes(id: string) {
  return useLiveQuery<TestScopesData>({
    queryKey: [...KEY, id],
    queryFn: async () => {
      const [scopes, runs] = await Promise.all([listAll(id, 'testscope'), listAll(id, 'machinerun')])
      return { scopes, runs: runs.filter((r) => r.spec?.kind === 'test') }
    },
    sovereignId: id,
    kinds: ['testscope', 'machinerun'],
    retry: false,
  })
}

/** Reads both lists again after a write; the stream brings the state the write leads to. */
export function useTestScopesRefresh(): () => void {
  const qc = useQueryClient()
  return () => void qc.invalidateQueries({ queryKey: [...KEY] })
}
