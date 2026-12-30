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

export interface RequestsFact extends AccessFact {
  since?: string
  coveredFrom?: string
  coveredTo?: string
  count: number
  last?: string
}

export interface RegionAccess {
  region: string
  account: AccessFact
  addresses?: AccessFact // the first region only
  pullSecrets: AccessFact & { names: string[] }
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

function regionOf(v: unknown): RegionAccess {
  const r = obj(v)
  const requests = obj(r.requests)
  const rows = obj(r.rows)
  const known = rows.state === 'current' || rows.state === 'behind'
  return {
    region: text(r.region) ?? 'without a name',
    account: factOf(r.account),
    addresses: r.primary === true || r.addresses !== undefined ? factOf(r.addresses) : undefined,
    pullSecrets: { ...factOf(r.pullSecrets), names: texts(obj(r.pullSecrets).names) },
    requests: {
      ...factOf(requests),
      since: text(requests.since),
      coveredFrom: text(requests.coveredFrom),
      coveredTo: text(requests.coveredTo),
      count: typeof requests.count === 'number' ? requests.count : 0,
      last: text(requests.last),
    },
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
  const states = regions.flatMap((g) => [g.account, g.addresses, g.pullSecrets, g.requests].flatMap((f) => (f ? [f.state] : [])))
  const readAt = text(r.readAt)
  let state: AccessState = 'not-read'
  if (r.state === 'in' || states.includes('in')) state = 'in'
  else if (r.state === 'out' && readAt && regions.length > 0 && notRead.length === 0 && states.every((s) => s === 'out')) state = 'out'
  return { state, readAt, ageSeconds: typeof r.ageSeconds === 'number' ? Math.max(0, r.ageSeconds) : 0, regions, notRead }
}
