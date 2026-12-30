/**
 * parentAccess.ts: the field `parentAccess` of GET /sovereign/cutover/status
 * (docs/contracts/sovereign-parent-access.schema.json): what the installation
 * reports about its parent's access.
 *
 * Fail closed: a fact, a region or a value that is missing or not known here
 * becomes `not-read`. Nothing but an explicit `out` reads as "the parent is
 * out", and the report as a whole is `out` only when its parts say so too.
 */

export type AccessState = 'in' | 'out' | 'not-read'

export interface AccessFact {
  state: AccessState
  why?: string
}

export interface RequestsFact {
  state: AccessState | 'no-api' // no-api: the region runs no API that the parent could call
  why?: string
  since?: string
  coveredFrom?: string
  coveredTo?: string
  count: number // the parent's signed calls, also those refused or not served
  last?: string
  called?: { last?: string; count: number; accepted: number } // the first call on record; it outlives the log
  proof?: { until: string; count: number } // the silence as it is on record
  sinceThen?: AccessFact // beside proof: the time after it
}

export interface RegionAccess {
  region: string
  account: AccessFact
  handoverAccount?: AccessFact // each further region
  addresses?: AccessFact & { setAt?: string } // the first region only
  pullSecrets: AccessFact & { names: string[]; secret?: string }
  requests: RequestsFact
  rows: { state: 'current' | 'behind' | 'not-read'; why?: string }
}

export interface ParentAccess {
  state: AccessState
  readAt?: string // absent while the first reading runs
  ageSeconds: number
  regions: RegionAccess[]
  notRead: string[]
}

type Obj = Record<string, unknown>

const obj = (v: unknown): Obj => (v !== null && typeof v === 'object' && !Array.isArray(v) ? (v as Obj) : {})
const text = (v: unknown): string | undefined => (typeof v === 'string' && v !== '' ? v : undefined)
const texts = (v: unknown): string[] => (Array.isArray(v) ? v.filter((s): s is string => typeof s === 'string') : [])

function factOf(v: unknown): AccessFact {
  const f = obj(v)
  const why = text(f.why)
  return f.state === 'in' || f.state === 'out' ? { state: f.state, why } : { state: 'not-read', why: why ?? 'the report does not say' }
}

function requestsOf(v: unknown): RequestsFact {
  const q = obj(v)
  const called = obj(q.called)
  const n = (v: unknown): number => (typeof v === 'number' ? v : 0)
  const fact = q.state === 'no-api' ? { state: 'no-api' as const, why: text(q.why) } : factOf(q)
  const proof = obj(q.proof)
  const until = text(proof.until)
  const proven = until !== undefined && typeof proof.count === 'number' ? { until, count: proof.count } : undefined
  return {
    ...(n(called.accepted) > 0 && fact.state !== 'in' ? { state: 'in' as const } : fact),
    since: text(q.since),
    coveredFrom: text(q.coveredFrom),
    coveredTo: text(q.coveredTo),
    count: typeof q.count === 'number' ? q.count : 0,
    last: text(q.last),
    called: q.called === undefined || q.called === null ? undefined : { last: text(called.last), count: n(called.count), accepted: n(called.accepted) },
    proof: proven,
    sinceThen: proven && factOf(q.sinceThen),
  }
}

function regionOf(v: unknown): RegionAccess {
  const r = obj(v)
  const rows = obj(r.rows)
  const known = rows.state === 'current' || rows.state === 'behind'
  return {
    region: text(r.region) ?? 'without a name',
    account: factOf(r.account),
    handoverAccount: r.primary !== true || r.handoverAccount !== undefined ? factOf(r.handoverAccount) : undefined,
    addresses: r.primary === true || r.addresses !== undefined ? { ...factOf(r.addresses), setAt: text(obj(r.addresses).setAt) } : undefined,
    pullSecrets: { ...factOf(r.pullSecrets), names: texts(obj(r.pullSecrets).names), secret: text(obj(r.pullSecrets).secret) },
    requests: requestsOf(r.requests),
    rows: { state: known ? (rows.state as 'current' | 'behind') : 'not-read', why: text(rows.why) },
  }
}

/** The report in a status answer; undefined where the answer carries none. */
export function parseParentAccess(status: unknown): ParentAccess | undefined {
  const raw = obj(status).parentAccess
  if (raw === undefined || raw === null) return undefined
  const r = obj(raw)
  const regions = Array.isArray(r.regions) ? r.regions.map(regionOf) : []
  const notRead = texts(r.notRead)
  // A region without an API of its own says nothing about the calls: another one has to.
  const heard = regions.some((g) => g.requests.state !== 'no-api')
  const states = regions.flatMap((g) => [g.account, g.handoverAccount, g.addresses, g.pullSecrets, g.requests].flatMap((f) => (f && f.state !== 'no-api' ? [f.state] : [])))
  const readAt = text(r.readAt)
  let state: AccessState = 'not-read'
  if (r.state === 'in' || states.includes('in')) state = 'in'
  else if (r.state === 'out' && readAt && heard && notRead.length === 0 && states.every((s) => s === 'out')) state = 'out'
  return { state, readAt, ageSeconds: typeof r.ageSeconds === 'number' ? Math.max(0, r.ageSeconds) : 0, regions, notRead }
}
