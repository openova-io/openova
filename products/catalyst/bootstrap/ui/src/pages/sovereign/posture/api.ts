/**
 * api.ts — the reads of the posture hub (CMP-052): the compliance routes of
 * a Sovereign, /api/v1/sovereigns/{id}/compliance, each a query of
 * useLiveQuery that the compliance stream invalidates (option compliance)
 * and that polls only while the stream is down.
 *
 *   R1 /posture   R2 /checks   R3 /findings   R4 /subjects   R5 /subjects/{cluster}/{namespace}/{kind}/{name}
 *   and, for the tiles of the Overview: /vulnerabilities (summary), /resilience (summary),
 *   /decisions and /runtime (route R13, the runtime view of CMP-101; a Sovereign whose API
 *   does not serve it answers 404, and the tile reads "n/a" with that answer).
 *
 * The posture of a scope (R1) reads the Sovereign scope of the stream: its
 * comparison values change with any subject of the Sovereign.
 */
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { useLiveQuery, type ComplianceScopeRef } from '@/lib/useLiveQuery'

export type Result = 'pass' | 'fail' | 'warn' | 'na' | 'waived' | 'exempt' | 'not-measured'
export const RESULTS: readonly Result[] = ['pass', 'fail', 'warn', 'na', 'waived', 'exempt', 'not-measured']

export interface Counts {
  pass: number
  fail: number
  warn: number
  na: number
  waived: number
  exempt: number
  notMeasured: number
}

export interface AxisRow {
  id: string
  title: string
  group: string
  value: number | null
  level: string
  subjects: number
  notMeasured: number
  gap: string
  gapLost: number
  reason: string
}

export interface PostureRow {
  scope: string
  id: string
  cluster: string
  overall: number | null
  level: string
  partial: boolean
  capped: boolean
  axes: AxisRow[]
  counts: Counts
  modelVersion: string
  comparison: Record<string, number | null>
  subjects: number
  subjectsFailing: number
}

export interface CheckRow {
  id: string
  title: string
  axis: string
  source: string
  severity: string
  weight: number
  mandatory: boolean
  mode: string | null
  ownerSide: string
  remediation: string
  counts: Counts
  passRate: number | null
}

export interface SubjectRef {
  cluster: string
  namespace: string
  kind: string
  name: string
}

export interface FindingRow {
  check: string
  result: Result
  reportedResult: Result
  subject: SubjectRef
  organization: string
  application: string
  message: string
  evidence: { apiVersion: string; kind: string; namespace: string; name: string } | null
  remediation: string
  ownerSide: string
  observedAt: string | null
  decision?: string
  decisionState?: string
}

export interface SubjectRow {
  subject: SubjectRef
  organization: string
  environment: string
  application: string
  exposure: string
  score: number | null
  level: string
  capped: boolean
  counts: Counts
  mandatoryFailing: number
  vulnerabilities: { critical: number; high: number; criticalOverdue: number; fixable: number; scanned: boolean }
  /** Open runtime findings; null with runtimeReason when not delivered or not known; absent while the API serves no runtime view. */
  runtimeOpen?: number | null
  runtimeReason?: string
}

export interface DecisionRow {
  name: string
  decision: string
  state: string
  organization: string
  expiresAt: string | null
}

export interface Page<T> {
  items: T[]
  nextCursor: string
}

export interface SubjectDetail {
  subject: SubjectRow
  findings: FindingRow[]
  decisions: DecisionRow[]
}

/** An answer of the routes other than 200: the status and the error body's code and detail. */
export class PostureError extends Error {
  readonly status: number
  readonly code: string
  constructor(status: number, code: string, detail: string) {
    super(`HTTP ${status}${code ? ` ${code}` : ''}${detail ? `: ${detail}` : ''}`)
    this.status = status
    this.code = code
  }
}

/** A list read page after page that holds more than its limit: its message names the limit. */
export class ListLimit extends Error {}

/** The sentence a tile or a panel shows for a read that failed. */
export function errorSentence(e: unknown): string {
  if (e instanceof ListLimit) return e.message
  if (e instanceof PostureError && e.code === 'scope-not-found') return 'No subject of the compliance model belongs to this scope.'
  // A 404 with no error body: no route of that path (a view whose package has not delivered it).
  if (e instanceof PostureError && e.status === 404 && !e.code) return 'The API of this Sovereign does not serve this view.'
  return `The route answered ${e instanceof Error ? e.message : String(e)}.`
}

async function getJSON<T>(url: string): Promise<T> {
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) {
    const body = (await res.json().catch(() => null)) as { error?: string; detail?: string } | null
    throw new PostureError(res.status, body?.error ?? '', body?.detail ?? '')
  }
  return (await res.json()) as T
}

const base = (sov: string) => `${API_BASE}/v1/sovereigns/${encodeURIComponent(sov)}/compliance`

function url(sov: string, path: string, scope: ComplianceScopeRef, region: string, extra: Record<string, string | number> = {}): string {
  const p = new URLSearchParams()
  if (scope.scope !== 'sovereign') {
    p.set('scope', scope.scope)
    p.set('scopeId', scope.id)
  }
  if (region) p.set('region', region)
  for (const [k, v] of Object.entries(extra)) if (v !== '') p.set(k, String(v))
  const qs = p.toString()
  return `${base(sov)}${path}${qs ? `?${qs}` : ''}`
}

/** The id of a subject in wl= and in a workload scope; a cluster-scoped subject has the namespace "_". */
export function workloadId(s: SubjectRef): string {
  return `${s.cluster}/${s.namespace || '_'}/${s.kind}/${s.name}`
}

export const SOVEREIGN: ComplianceScopeRef = { scope: 'sovereign', id: '' }

/** A scope that is not known yet (a namespace before its cluster) disables the query. */
type Scope = ComplianceScopeRef | null

function useRoute<T>(sov: string, key: readonly unknown[], scope: Scope, fn: () => Promise<T>, comp: boolean | ComplianceScopeRef | null, windowMs?: number) {
  return useLiveQuery<T>({
    queryKey: ['posture', sov, ...key, scope?.scope ?? '', scope?.id ?? ''],
    queryFn: fn,
    sovereignId: sov,
    compliance: comp ?? true,
    complianceWindowMs: windowMs,
    enabled: !!sov && scope !== null,
    retry: false,
  })
}

/** R1: the posture of the scope. */
export function usePosture(sov: string, scope: Scope, region: string) {
  return useRoute(sov, ['posture', region], scope, () => getJSON<PostureRow>(url(sov, '/posture', scope ?? SOVEREIGN, region)), true)
}

/** R2: the checks of the model counted over the scope, of one axis when axis is not ''. */
export function useChecks(sov: string, scope: Scope, region: string, axis = '') {
  return useRoute(sov, ['checks', region, axis], scope, async () => (await getJSON<{ items: CheckRow[] }>(url(sov, '/checks', scope ?? SOVEREIGN, region, { axis }))).items, scope)
}

/** R3: one page of the findings of the scope. */
export function useFindings(sov: string, scope: Scope, region: string, f: { check?: string; result?: string; cursor?: string; limit?: number }, enabled = true) {
  const extra = { check: f.check ?? '', result: f.result ?? '', cursor: f.cursor ?? '', limit: f.limit ?? 100 }
  return useRoute(sov, ['findings', region, extra], enabled ? scope : null, () => getJSON<Page<FindingRow>>(url(sov, '/findings', scope ?? SOVEREIGN, region, extra)), scope)
}

/** R4: one page of the subjects of the scope, sorted by the server: a column, '-' before it for the descending order. */
export function useSubjects(sov: string, scope: Scope, region: string, f: { sort?: string; result?: string; cursor?: string; limit?: number }) {
  const extra = { sort: f.sort ?? '', result: f.result ?? '', cursor: f.cursor ?? '', limit: f.limit ?? 100 }
  return useRoute(sov, ['subjects', region, extra], scope, () => getJSON<Page<SubjectRow>>(url(sov, '/subjects', scope ?? SOVEREIGN, region, extra)), scope)
}

/** The most pages of 500 subjects one read of every page follows; a scope with more is an error that names the limit. */
const ALL_PAGES = 200

/**
 * The floor of a read of every page after change frames: the frames of this
 * window make one such read, and it never starts over one in flight. Ten
 * seconds: on a large Sovereign that read is up to 200 requests and lasts
 * seconds, and the views it feeds (the filter choices, Applications,
 * Namespaces, Map) are summaries; the page a user reads keeps its 250 ms window.
 */
export const ALL_SUBJECTS_WINDOW_MS = 10_000

/** R4: every subject of the scope, read page after page (null scope: reads nothing), at most once a window after change frames. */
export function useAllSubjects(sov: string, scope: Scope, region: string, f: { sort?: string; result?: string }) {
  const extra = { sort: f.sort ?? '', result: f.result ?? '' }
  return useRoute(sov, ['subjects-all', region, extra], scope, async () => {
    const items: SubjectRow[] = []
    let cursor = ''
    for (let n = 0; n < ALL_PAGES; n++) {
      const p = await getJSON<Page<SubjectRow>>(url(sov, '/subjects', scope ?? SOVEREIGN, region, { ...extra, cursor, limit: 500 }))
      items.push(...p.items)
      if (!(cursor = p.nextCursor)) return items
    }
    throw new ListLimit(`This scope holds more than ${(ALL_PAGES * 500).toLocaleString('en')} workloads; narrow it to list them all.`)
  }, scope, ALL_SUBJECTS_WINDOW_MS)
}

/** R5: one subject with one finding row per check of the model ('' reads nothing). */
export function useSubject(sov: string, wl: string) {
  const scope = wl ? { scope: 'workload', id: wl } : null
  const path = wl.split('/').map(encodeURIComponent).join('/')
  return useRoute(sov, ['subject'], scope, () => getJSON<SubjectDetail>(`${base(sov)}/subjects/${path}`), scope)
}

export interface VulnSummary {
  criticalOverdue: number
  highOverdue: number
  fixable: number
  notScanned: number
}

/** The summary of the vulnerability view of the scope. */
export function useVulnSummary(sov: string, scope: Scope, region: string) {
  return useRoute(sov, ['vulnerabilities', region], scope, async () => (await getJSON<{ summary: VulnSummary }>(url(sov, '/vulnerabilities', scope ?? SOVEREIGN, region, { view: 'workloads', limit: 1 }))).summary, scope)
}

/** The summary of the resilience view of the scope. */
export function useResilienceSummary(sov: string, scope: Scope, region: string) {
  type Summary = { schedules: number; schedulesFailing: number; unread: string[] | null }
  return useRoute(sov, ['resilience', region], scope, async () => (await getJSON<{ summary: Summary }>(url(sov, '/resilience', scope ?? SOVEREIGN, region, { view: 'schedules' }))).summary, scope)
}

/** The decisions of the Sovereign. */
export function useDecisions(sov: string) {
  return useRoute(sov, ['decisions'], SOVEREIGN, async () => (await getJSON<{ items: DecisionRow[] }>(`${base(sov)}/decisions`)).items, true)
}

/** The runtime findings of the scope (the runtime view). */
export function useRuntime(sov: string, scope: Scope, region: string) {
  return useRoute(sov, ['runtime', region], scope, () => getJSON<RuntimeAnswer>(url(sov, '/runtime', scope ?? SOVEREIGN, region, { state: 'open' })), scope)
}

/** One event of a runtime finding: the kept fields route R13 shows. */
export interface RuntimeEvent {
  time: string
  procName: string
  evtType: string
  fdName: string
}

/** One runtime finding of route R13: the events of one rule of the sensor on one workload. */
export interface RuntimeRow {
  rule: string
  priority: string
  subject: SubjectRef
  organization: string
  runsAs: string
  events: number
  firstSeen: string
  lastSeen: string
  state: 'open' | 'expected'
  last: RuntimeEvent[]
  /** The subject is the Pod the events name, which the cluster cache did not hold: its workload is not known. */
  unattributed: boolean
}

/** Route R13: the runtime findings, the sensor's last event and the regions whose detections do not reach the API. While known is false the rows are those known last (null: none was ever known) and reason says why. */
export interface RuntimeAnswer {
  items: RuntimeRow[] | null
  known: boolean
  reason: string
  sensor: { reporting: boolean; lastEvent: string | null }
  notDelivered: string[]
}

/** R13: the runtime findings of the scope, open and expected (the runtime view, CMP-101). */
export function useRuntimeView(sov: string, scope: Scope, region: string) {
  return useRoute(sov, ['runtime-view', region], scope, () => getJSON<RuntimeAnswer>(url(sov, '/runtime', scope ?? SOVEREIGN, region)), scope)
}
