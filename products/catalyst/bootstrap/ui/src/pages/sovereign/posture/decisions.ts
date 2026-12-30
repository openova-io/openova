/**
 * decisions.ts — the decisions of the posture hub (CMP-082), apart from the
 * components that draw them:
 *
 *   R8  GET  .../compliance/decisions, ?mine=true, ?toDecide=true   the lists of screen S10, pushed by the compliance stream
 *   R9  POST .../compliance/decisions                               a waiver request (RequestWaiverDialog), a remediation request (RequestFixDialog, CMP-085)
 *   R10 POST .../compliance/decisions/{name}/approvals              a verdict (DecisionDrawer)
 *   R11 POST .../compliance/decisions/{name}/revocation             a withdrawal or a revocation; a remediation request resolved by hand (DecisionDrawer)
 *   GET  /api/v1/whoami                                             the session: whose request a decision is, whether it gives verdicts
 *   GET  .../k8s/compliancemodel                                    the waivers block of each region's compliance model
 *   GET  /api/v1/org/compliance/decisions/policy                    the same, read by an Organization session, which reads no k8s route (CMP-141)
 *
 * The API decides every write. What a screen offers reflects /whoami and the
 * model; a refusal of the API is shown as a sentence, and the screen changes
 * only when the compliance stream says the regions applied the commit.
 */
import { useQuery } from '@tanstack/react-query'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { ORGANIZATION_HUB } from '@/lib/liveStream'
import { useLiveQuery } from '@/lib/useLiveQuery'
import { base, errorSentence, getJSON, PostureError, type DecisionRow, type Person, type SubjectRef } from './api'
import type { PostureState } from './state'

export const DAY_MS = 86_400_000

const sameEmail = (a: string, b: string) => a.trim().toLowerCase() === b.trim().toLowerCase()

// ---------------------------------------------------------------- reads

/** Route R8 narrowed by the API to the session: its own requests (mine) or those that wait for its verdict (toDecide). */
export function useDecisionsFor(sov: string, list: 'mine' | 'toDecide') {
  return useLiveQuery<DecisionRow[]>({
    queryKey: ['posture', sov, 'decisions', list],
    queryFn: async () => (await getJSON<{ items: DecisionRow[] }>(`${base(sov)}/decisions?${list}=true`)).items,
    sovereignId: sov,
    compliance: true,
    enabled: !!sov,
    retry: false,
  })
}

/** The session as the decision routes judge it: its address, and whether it gives verdicts. */
export interface Me {
  email: string
  approver: boolean
}

interface Whoami {
  email?: string
  tier?: string
  orgScoped?: boolean
  realm_access?: { roles?: string[] }
}

/**
 * Whether a session gives verdicts: the rule of the decision routes (a
 * sovereign-admin of tier admin or owner, never an Organization session),
 * read from /whoami. It only decides what a screen offers; the API decides
 * the write.
 */
export function approverOf(w: Whoami): boolean {
  if (w.orgScoped) return false
  const tier = (w.tier ?? '').trim().toLowerCase()
  const roles = w.realm_access?.roles ?? []
  return tier === 'admin' || tier === 'owner' || roles.includes('catalyst-admin') || roles.includes('catalyst-owner')
}

/** GET /whoami: the session of this page. */
export function useMe() {
  return useQuery<Me, Error>({
    queryKey: ['posture', 'whoami'],
    queryFn: async () => {
      const w = await getJSON<Whoami>(`${API_BASE}/v1/whoami`)
      const email = (w.email ?? '').trim()
      if (!email) throw new Error('the session names no e-mail address')
      return { email, approver: approverOf(w) }
    },
    retry: false,
  })
}

/** The sentence of a session that is not read. */
export function meSentence(e: unknown): string {
  if (e instanceof PostureError && e.status === 401) return 'Your session has expired: sign in again.'
  return errorSentence(e)
}

/** The waivers block of the compliance model of one region, and the waivable flag of each of its checks. */
export interface WaiverPolicy {
  cluster: string
  /** The model has a waivers block: without one no waiver is ever active, and the API refuses a request. */
  configured: boolean
  requiredApprovals: number
  maxDays: number
  reasonCodes: string[]
  /** waivable of each check of the model; a check whose model does not say is waivable. */
  waivable: Record<string, boolean>
}

/** The models the cache of catalyst-api holds: by region, and the region of catalyst-api, whose model judges a request (route R9). */
export interface ModelRead {
  requestCluster: string
  byCluster: Record<string, WaiverPolicy>
}

/** The waiver policy of a model object's spec, by the rule of the decision routes. */
export function policyOf(cluster: string, spec: unknown): WaiverPolicy {
  const sp = (spec ?? {}) as { waivers?: { requiredApprovals?: number; maxDays?: number; reasonCodes?: string[] }; checks?: Array<{ id?: string; waivable?: boolean }> }
  const w = sp.waivers
  const waivable: Record<string, boolean> = {}
  for (const c of sp.checks ?? []) if (c.id) waivable[c.id] = c.waivable !== false
  const configured = !!w && (w.requiredApprovals ?? 0) >= 1 && (w.maxDays ?? 0) >= 1
  return {
    cluster,
    configured,
    requiredApprovals: configured ? (w?.requiredApprovals ?? 0) : 0,
    maxDays: configured ? (w?.maxDays ?? 0) : 0,
    reasonCodes: configured ? [...(w?.reasonCodes ?? [])] : [],
    waivable,
  }
}

/** The name of the model object the decision routes read in each region. */
const MODEL_OBJECT = 'default'

/** One region's waiver policy as the route of the Organization answers it, by the same rule as policyOf. */
interface PolicyItem {
  cluster?: string
  configured?: boolean
  requiredApprovals?: number
  maxDays?: number
  reasonCodes?: string[] | null
  waivable?: Record<string, boolean> | null
}

/**
 * The waiver policy of each region the route of the Organization reads
 * (CMP-141): an Organization session reads no k8s route, so the API answers
 * the waivers block of each region's model itself. A region whose model the
 * cache does not hold is absent, as from the k8s read.
 */
export async function readOrgPolicy(): Promise<ModelRead> {
  const r = await getJSON<{ cluster?: string; items?: PolicyItem[] | null }>(`${base(ORGANIZATION_HUB)}/decisions/policy`)
  const requestCluster = r.cluster ?? ''
  const byCluster: Record<string, WaiverPolicy> = {}
  for (const it of r.items ?? []) {
    const cluster = it.cluster ?? ''
    if (!cluster) continue
    const configured = it.configured === true
    byCluster[cluster] = {
      cluster,
      configured,
      requiredApprovals: configured ? (it.requiredApprovals ?? 0) : 0,
      maxDays: configured ? (it.maxDays ?? 0) : 0,
      reasonCodes: configured ? [...(it.reasonCodes ?? [])] : [],
      waivable: { ...(it.waivable ?? {}) },
    }
  }
  return { requestCluster, byCluster }
}

/**
 * The compliance model of every region the cache holds, pushed by the state
 * stream when a model changes. On the hub of an Organization (ORGANIZATION_HUB)
 * it is the route of the Organization, which no stream pushes: the query
 * polls (useLiveQuery).
 */
export function useWaiverModel(sov: string) {
  return useLiveQuery<ModelRead>({
    queryKey: ['posture', sov, 'waiver-model'],
    queryFn: async () => {
      if (sov === ORGANIZATION_HUB) return readOrgPolicy()
      const r = await getJSON<{ cluster?: string; items?: Array<Record<string, unknown>> | null }>(`${API_BASE}/v1/sovereigns/${encodeURIComponent(sov)}/k8s/compliancemodel`)
      const requestCluster = r.cluster ?? ''
      const byCluster: Record<string, WaiverPolicy> = {}
      for (const it of r.items ?? []) {
        if ((it.metadata as { name?: string } | undefined)?.name !== MODEL_OBJECT) continue
        // A row carries its region when the list holds more than one; else it is the region of the answer.
        const cluster = typeof it.cluster === 'string' && it.cluster ? it.cluster : requestCluster
        byCluster[cluster] = policyOf(cluster, it.spec)
      }
      return { requestCluster, byCluster }
    },
    sovereignId: sov,
    kinds: ['compliancemodel'],
    enabled: !!sov,
    retry: false,
  })
}

/** The policy of one region: known, not known with the reason, or undefined while the model is read. */
export type PolicyAnswer = { policy: WaiverPolicy; reason: '' } | { policy: null; reason: string }

/** The policy of a region ('' : the region of catalyst-api, which judges a request), from a read of the models. */
export function policyFor(q: { data?: ModelRead; error: Error | null }, cluster = ''): PolicyAnswer | undefined {
  if (q.error) return { policy: null, reason: `the compliance model is not read: ${errorSentence(q.error)}` }
  if (!q.data) return undefined
  const c = cluster || q.data.requestCluster
  if (!c) return { policy: null, reason: 'catalyst-api names no region of its own.' }
  const p = q.data.byCluster[c]
  if (!p) return { policy: null, reason: `the compliance model of region ${c} is not in the cache of catalyst-api.` }
  if (!p.configured) return { policy: null, reason: `the compliance model of region ${c} has no waivers block, so no waiver is requested or given.` }
  return { policy: p, reason: '' }
}

// ---------------------------------------------------------------- writes

/** The answer 202 of a write: the decision it wrote, the change, the commit; noop when the commit changed nothing. */
export interface Written {
  name: string
  changeId: string
  commit: string
  noop: boolean
}

/** A write the API refused (status and its error body) or that did not reach it (status 0, code network). */
export class WriteError extends Error {
  readonly status: number
  readonly code: string
  readonly detail: string
  readonly parameter: string
  readonly extra: Record<string, unknown>
  constructor(status: number, code: string, detail: string, parameter = '', extra: Record<string, unknown> = {}) {
    super(`HTTP ${status}${code ? ` ${code}` : ''}${detail ? `: ${detail}` : ''}`)
    this.status = status
    this.code = code
    this.detail = detail
    this.parameter = parameter
    this.extra = extra
  }
}

const text = (v: unknown) => (typeof v === 'string' ? v : '')

async function post(url: string, body: unknown): Promise<Written> {
  let res: Response
  try {
    res = await authedFetch(url, { method: 'POST', headers: { Accept: 'application/json', 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
  } catch (e) {
    throw new WriteError(0, 'network', e instanceof Error ? e.message : String(e))
  }
  const out = ((await res.json().catch(() => null)) ?? {}) as Record<string, unknown>
  if (!res.ok) throw new WriteError(res.status, text(out.error), text(out.message), text(out.parameter), out)
  const targets = Array.isArray(out.targets) ? (out.targets as Array<Record<string, unknown>>) : []
  return { name: text(targets[0]?.name), changeId: text(out.changeId), commit: text(out.commit), noop: out.noop === true }
}

/** The body of route R9 for a waiver: the server sets the requester and the time. */
export interface WaiverRequest {
  organization: string
  target: { check: string; namespace: string; kind?: string; name?: string }
  reason: { code: string; text: string }
  expiresAt: string
}

export const requestWaiver = (sov: string, r: WaiverRequest) => post(`${base(sov)}/decisions`, { decision: 'waive', ...r })

export const giveVerdict = (sov: string, name: string, verdict: 'approve' | 'reject', note: string) =>
  post(`${base(sov)}/decisions/${encodeURIComponent(name)}/approvals`, { verdict, note })

export const revokeDecision = (sov: string, name: string, note: string) => post(`${base(sov)}/decisions/${encodeURIComponent(name)}/revocation`, { note })

/** The body of route R9 for a remediation request (CMP-085): no approval, no end; the server sets the requester and the time. */
export interface FixRequest {
  organization: string
  target: { check: string; namespace: string; kind?: string; name?: string }
  reason: { code: 'remediation'; text: string }
  dueAt: string
}

export const requestFix = (sov: string, r: FixRequest) => post(`${base(sov)}/decisions`, { decision: 'remediate', ...r })

/** The instant a fix due on a day is due: the last second of that day, UTC. The server judges it against its own clock. */
export const dueAtOf = (day: string) => `${day}T23:59:59Z`

const KEPT = ' What you typed is kept.'

/**
 * The sentence of a write that failed. Each says what happened and that
 * nothing changed; the dialog keeps what was typed: the write did not reach
 * the API or failed there, the session expired, or someone else decided the
 * waiver in the meantime.
 */
export function writeSentence(e: unknown): string {
  if (!(e instanceof WriteError)) return `The write failed: ${e instanceof Error ? e.message : String(e)}. Nothing was changed.${KEPT}`
  const state = text(e.extra.state)
  if (e.code === 'network') return `The write did not reach catalyst-api (${e.detail}). Nothing was changed.${KEPT}`
  if (e.status === 401) return `Your session has expired: sign in again, then send once more. Nothing was changed.${KEPT}`
  switch (e.code) {
    case 'self-approval':
      return 'You asked for this waiver: a second person gives its verdict. Nothing was changed.'
    case 'not-pending':
      return `Someone else decided this waiver in the meantime: it is now ${state || 'decided'}. Nothing was changed.${KEPT}`
    case 'already-final':
      return `The waiver ended in the meantime: it is now ${state || 'final'}. Nothing was changed.${KEPT}`
    case 'already-decided':
      return 'You gave your verdict on this waiver already. Nothing was changed.'
    case 'conflict':
      return `The waiver changed while this was written: read it again and send once more. Nothing was changed.${KEPT}`
    case 'decision-not-found':
      return 'The waiver no longer exists. Nothing was changed.'
    case 'duplicate':
      return `${e.detail ? `${e.detail[0].toUpperCase()}${e.detail.slice(1)}` : 'A waiver holds the same subjects'}: ${text(e.extra.existing) || 'another decision'}. Nothing was sent.${KEPT}`
  }
  return `catalyst-api refused the write: HTTP ${e.status}${e.code ? ` ${e.code}` : ''}${e.detail ? `, ${e.detail}` : ''}. Nothing was changed.${KEPT}`
}

/**
 * The sentence of a write of a remediation request that failed (CMP-085):
 * the server's own sentence of the refusal, as it gave it; a write that did
 * not reach the API or a session that expired as for a waiver.
 */
export function fixSentence(e: unknown): string {
  if (!(e instanceof WriteError) || e.code === 'network' || e.status === 401 || !e.detail) return writeSentence(e)
  return `catalyst-api refused it: ${e.detail}. Nothing was changed.${KEPT}`
}

// ---------------------------------------------------------------- the request

/** A request being typed; expiry is a date YYYY-MM-DD. */
export interface Draft {
  code: string
  text: string
  expiry: string
}

export type Field = 'code' | 'text' | 'expiry'

/** The date of an instant, YYYY-MM-DD in UTC. */
export const dateOf = (ms: number) => new Date(ms).toISOString().slice(0, 10)

/** The days a waiver may end on, from a time and the model's maxDays: the next day, to the day maxDays later. */
export function dateLimits(now: number, maxDays: number): { min: string; max: string } {
  return { min: dateOf(now + DAY_MS), max: dateOf(now + maxDays * DAY_MS) }
}

/** The instant a waiver ending on a day ends: the start of that day, UTC. */
export const expiresAtOf = (day: string) => `${day}T00:00:00Z`

/** The length of a reason as the API counts it: characters, after the spaces at both ends. */
export const reasonLength = (t: string) => [...t.trim()].length

/** The sentence of each field the API would refuse, by the rules of route R9; an empty object when the draft may be sent. */
export function validate(d: Draft, codes: string[], limits: { min: string; max: string }): Partial<Record<Field, string>> {
  const out: Partial<Record<Field, string>> = {}
  if (!d.code) out.code = 'Choose a reason code.'
  else if (!codes.includes(d.code)) out.code = `The reason code ${d.code} is not one of the model: ${codes.join(', ')}.`
  const n = reasonLength(d.text)
  if (n < 20) out.text = `The reason has 20 characters or more; it has ${n}.`
  else if (n > 2000) out.text = `The reason has at most 2000 characters; it has ${n}.`
  if (!/^\d{4}-\d{2}-\d{2}$/.test(d.expiry)) out.expiry = `Choose the day the waiver ends, from ${limits.min} to ${limits.max}.`
  else if (d.expiry < limits.min || d.expiry > limits.max) out.expiry = `The waiver ends from ${limits.min} to ${limits.max}; ${d.expiry} is outside.`
  return out
}

/** The field of a refusal of route R9, or '' for one that concerns the whole request. */
export function fieldOf(e: unknown): Field | '' {
  if (!(e instanceof WriteError)) return ''
  if (e.code === 'reason-code-unknown') return 'code'
  if (e.code === 'expiry-too-far') return 'expiry'
  if (e.code === 'invalid-parameter' && e.parameter === 'reason.text') return 'text'
  if (e.code === 'invalid-parameter' && e.parameter === 'expiresAt') return 'expiry'
  return ''
}

/** The sentence of a refusal of route R9 that names a field. */
export function fieldSentence(e: WriteError): string {
  if (e.code === 'expiry-too-far' && typeof e.extra.maxDays === 'number') return `A waiver ends at most ${e.extra.maxDays} days after its request.`
  return `catalyst-api refused it: ${e.detail || e.code}.`
}

/** Where a draft is kept while it is typed, so that a closed dialog, a failed write or a new sign-in loses nothing. */
export function draftKey(sov: string, check: string, s: SubjectRef): string {
  return `posture.waiver-draft:${sov}:${check}:${s.cluster}/${s.namespace || '_'}/${s.kind}/${s.name}`
}

export function loadDraft(key: string): Draft {
  try {
    const d = JSON.parse(sessionStorage.getItem(key) ?? 'null') as Partial<Draft> | null
    return { code: text(d?.code), text: text(d?.text), expiry: text(d?.expiry) }
  } catch {
    return { code: '', text: '', expiry: '' }
  }
}

export function saveDraft(key: string, d: Draft | null): void {
  try {
    if (d) sessionStorage.setItem(key, JSON.stringify(d))
    else sessionStorage.removeItem(key)
  } catch {
    // A browser that keeps no session storage keeps the draft in the open dialog only.
  }
}

// ---------------------------------------------------------------- the screen

/** What a session may do with a decision: the rules of routes R10 and R11. */
export type Action = 'approve' | 'reject' | 'withdraw' | 'revoke' | 'resolve'

/**
 * The actions a decision offers a session. A pending request: its requester
 * withdraws it; another approver who gave no verdict approves or rejects it;
 * an approver revokes it. An active waiver: an approver revokes it. An open
 * or overdue remediation request (CMP-085): its requester or an approver
 * marks it resolved, with a reason. A final decision (rejected, expired,
 * revoked, resolved) and any other state: nothing.
 */
export function actionsFor(d: Pick<DecisionRow, 'state' | 'requestedBy' | 'approvals'>, me: Me): Action[] {
  const requester = !!me.email && sameEmail(d.requestedBy.email, me.email)
  const decided = !!me.email && d.approvals.some((a) => sameEmail(a.by.email, me.email))
  switch (d.state) {
    case 'open':
    case 'overdue':
      return requester || me.approver ? ['resolve'] : []
    case 'pending':
      if (requester) return ['withdraw']
      if (!me.approver) return []
      return decided ? ['revoke'] : ['approve', 'reject', 'revoke']
    case 'active':
      return me.approver ? ['revoke'] : []
    default:
      return []
  }
}

/** The state of a decision as the screen writes it: a request revoked by its own requester was withdrawn. */
export function stateLabel(d: Pick<DecisionRow, 'state' | 'requestedBy' | 'revoked'>): string {
  if (d.state === 'revoked' && d.revoked && sameEmail(d.revoked.by.email, d.requestedBy.email)) return 'withdrawn'
  return d.state || 'not known'
}

/** The type of a decision, in words. */
export const typeLabel = (d: Pick<DecisionRow, 'decision'>) => (d.decision === 'waive' ? 'Waiver' : d.decision === 'remediate' ? 'Remediation request' : d.decision)

/**
 * The state of a decision with how it was reached, for the drawer. A
 * remediation request resolved without a person was measured gone: no
 * covered workload of the region fails or warns on its check any more; it
 * opens again if the finding returns.
 */
export function stateLine(d: Pick<DecisionRow, 'decision' | 'state' | 'requestedBy' | 'revoked' | 'cluster' | 'dueAt'>): string {
  const region = d.cluster || 'not named'
  if (d.decision !== 'remediate') return `${stateLabel(d)}, read from region ${region}`
  if (d.state === 'resolved' && d.revoked) return `resolved by hand, read from region ${region}`
  if (d.state === 'resolved') return `resolved: the finding is measured gone in region ${region}; the request opens again if it returns`
  if (d.state === 'overdue') return `overdue since ${d.dueAt ?? 'not known'} by the clock of catalyst-api, read from region ${region}`
  return `${stateLabel(d)}, read from region ${region}`
}

/** The subjects a decision waives, in words. */
export function scopeText(d: Pick<DecisionRow, 'organization' | 'target'>): string {
  const t = d.target
  const what = t.kind && t.name ? `${t.kind} ${t.namespace ? `${t.namespace}/` : ''}${t.name}` : t.namespace ? `namespace ${t.namespace}` : 'every namespace'
  return `${what} (${d.organization ? `Organization ${d.organization}` : 'the Sovereign'})`
}

/** One step of a decision: the request, each verdict, the withdrawal or revocation. */
export interface Step {
  what: string
  by: Person
  at: string
  note: string
}

export function stepsOf(d: DecisionRow): Step[] {
  const out: Step[] = [{ what: 'Requested', by: d.requestedBy, at: d.requestedAt, note: `${d.reason.code}: ${d.reason.text}` }]
  for (const a of d.approvals) out.push({ what: a.verdict === 'approve' ? 'Approved' : a.verdict === 'reject' ? 'Rejected' : a.verdict, by: a.by, at: a.at, note: a.note ?? '' })
  if (d.revoked) {
    const what = d.decision === 'remediate' ? 'Resolved by hand' : stateLabel(d) === 'withdrawn' ? 'Withdrawn' : 'Revoked'
    out.push({ what, by: d.revoked.by, at: d.revoked.at, note: d.revoked.note ?? '' })
  }
  return out
}

/** The filters of the bar a decision cannot answer: it names an Organization, a namespace and a workload, never an Environment, an Application, a result or an owner side. */
export function filtersNotApplied(s: PostureState): string[] {
  const out: string[] = []
  if (s.env) out.push('Environment')
  if (s.app) out.push('Application')
  if (s.result) out.push('Result')
  if (s.owner) out.push('Owner side')
  return out
}

/** The parts of wl=: <cluster>/<namespace or _>/<kind>/<name>. */
function workloadOf(wl: string): SubjectRef | null {
  const p = wl.split('/')
  return p.length === 4 ? { cluster: p[0], namespace: p[1] === '_' ? '' : p[1], kind: p[2], name: p[3] } : null
}

/** Whether a decision's target holds the workload (any check): the rule of the read model. */
export function holdsWorkload(d: Pick<DecisionRow, 'organization' | 'target'>, w: SubjectRef): boolean {
  const t = d.target
  if ((t.namespace || d.organization) && w.namespace !== t.namespace) return false
  if (t.kind && (t.kind.toLowerCase() !== w.kind.toLowerCase() || t.name !== w.name)) return false
  return true
}

/**
 * The decisions of a list that the filters of the bar keep. A decision is
 * listed for the scope it was made for: the Organization and the namespace
 * of its target, the kind of its workload, and wl= keeps those whose target
 * holds the workload. Its state was derived by the model of the region R8
 * read it from; under a region (the filter, or the region of wl=) a decision
 * read from another region is left out and counted in otherRegion, never
 * shown with a state of a region it was not read from.
 */
export function keptDecisions(rows: DecisionRow[], s: PostureState): { rows: DecisionRow[]; otherRegion: number } {
  const w = s.wl ? workloadOf(s.wl) : null
  const region = s.region || w?.cluster || ''
  const q = s.q.toLowerCase()
  let otherRegion = 0
  const kept = rows.filter((d) => {
    const t = d.target
    const match =
      (!s.org || d.organization === s.org) &&
      (!s.ns || t.namespace === s.ns) &&
      (!s.kind || (t.kind ?? '').toLowerCase() === s.kind.toLowerCase()) &&
      (!w || holdsWorkload(d, w)) &&
      (!q || `${t.name ?? ''} ${t.namespace} ${t.check}`.toLowerCase().includes(q))
    if (!match) return false
    if (region && d.cluster !== region) {
      otherRegion++
      return false
    }
    return true
  })
  return { rows: kept, otherRegion }
}

/** What a finding row of S2 or S3 offers for a waiver: its check, its result, and the decision R3 or R5 names for it. */
export interface WaiverRow {
  check: string
  result: string
  decision?: string
  decisionState?: string
}

/** The text of a row's waiver cell (sort and export): the waiver that holds it, else what a failing row offers. */
export function waiverText(f: WaiverRow, policy: PolicyAnswer | undefined): string | null {
  if (f.decision && (f.decisionState === 'pending' || f.decisionState === 'active')) return `waiver ${f.decisionState}`
  if (f.result !== 'fail') return f.decision ? `last waiver ${f.decisionState ?? ''}`.trim() : null
  if (policy?.policy && policy.policy.waivable[f.check] === false) return 'not waivable'
  return 'request waiver'
}

/** The open or overdue remediation request of a check among the decisions route R5 lists for a workload (CMP-085), if any. */
export function fixOf(decisions: DecisionRow[], check: string): DecisionRow | undefined {
  return decisions.find((d) => d.decision === 'remediate' && d.target.check === check && (d.state === 'open' || d.state === 'overdue'))
}

/** The text of a row's fix cell (sort and export): the request that holds it, else what a failing or warning row offers. */
export function fixText(f: WaiverRow, held: DecisionRow | undefined): string | null {
  if (held) return `fix ${held.state}, due ${(held.dueAt ?? '').slice(0, 10)}`
  return f.result === 'fail' || f.result === 'warn' ? 'request fix' : null
}

/** An active waiver that ends within 14 days of now. */
export function expiringSoon(d: Pick<DecisionRow, 'decision' | 'state' | 'expiresAt'>, now: number): boolean {
  return d.decision === 'waive' && d.state === 'active' && !!d.expiresAt && Date.parse(d.expiresAt) - now <= 14 * DAY_MS
}
