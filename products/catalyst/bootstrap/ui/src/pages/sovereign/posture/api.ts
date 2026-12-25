/**
 * api.ts — the reads of the posture hub (CMP-052): the compliance routes of
 * a Sovereign, /api/v1/sovereigns/{id}/compliance, each a query of
 * useLiveQuery that the compliance stream invalidates (option compliance)
 * and that polls only while the stream is down.
 *
 *   R1 /posture   R2 /checks   R3 /findings   R4 /subjects   R5 /subjects/{cluster}/{namespace}/{kind}/{name}
 *   and, for the tiles of the Overview: /vulnerabilities (summary), /resilience (summary),
 *   /decisions and /runtime (route R13, the runtime view of CMP-101; a Sovereign whose API
 *   does not serve it answers 404, and the tile reads "n/a" with that answer);
 *   R18 /clusters, the regions and their producers (CMP-150), for the Clusters tab and the header;
 *   R14 /resilience, the storage locations, the backup schedules and the Continuums (CMP-113), for the Resilience tab.
 *
 * Routes R1 to R4 sum every region of the Sovereign, or read the one region=
 * names; each answer lists the regions in view with the answer of their
 * findings, and a region named by the filter whose findings are not
 * delivered answers 503 with its reason (CMP-150).
 *
 * The posture of a scope (R1) reads the Sovereign scope of the stream: its
 * comparison values change with any subject of the Sovereign.
 */
import { complianceBase, ORGANIZATION_HUB } from '@/lib/liveStream'
import { authedFetch } from '@/shared/lib/authedFetch'
import { UNCHANGED, useLiveQuery, type ComplianceScopeRef, type K8sStreamEvent } from '@/lib/useLiveQuery'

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
  speaksFor?: SpeaksFor | null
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
  /** The regions in view with the answer of their findings (CMP-150); absent from an API before it. */
  regions?: RegionAnswer[]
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
  /** Why mode is null when it is not known: only the request cluster's engine is read, so a row of another region has none (CMP-150). */
  modeReason?: string
  ownerSide: string
  remediation: string
  counts: Counts
  passRate: number | null
  speaksFor?: SpeaksFor | null
}

/** Set on a check or an axis that a region's model does not hold (CMP-150): the figure sums `regions` of `of`; each of `notHeld` is not known, with the reason. */
export interface SpeaksFor {
  regions: number
  of: number
  notHeld: RegionAnswer[]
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

/** A person as the session names them. */
export interface Person {
  email: string
  name: string
}

/**
 * One row of route R8 (CMP-081): a decision, its state at the time of the
 * read, derived by the model of the region it was read from (cluster). A
 * waiver (decision waive) is pending, rejected, active, expired or revoked;
 * a remediation request (remediate, CMP-085) is open, overdue from dueAt on
 * by the server's clock, or resolved: measured gone in that region, or by a
 * person with a reason (revoked).
 */
export interface DecisionRow {
  name: string
  decision: string
  state: string
  organization: string
  /** What the decision waives: a check, in a namespace ('' with no Organization: every namespace), of one workload when kind and name are set. */
  target: { check: string; namespace: string; kind?: string; name?: string }
  reason: { code: string; text: string }
  requestedBy: Person
  requestedAt: string
  expiresAt: string | null
  /** The instant a remediation request is due (UTC); null on a waiver, absent from an API before CMP-085. */
  dueAt?: string | null
  approvals: Array<{ by: Person; at: string; verdict: string; note?: string }>
  revoked: { by: Person; at: string; note?: string } | null
  subjectsCovered: number
  /** The change identifier of the latest commit that changed the decision. */
  changeId: string
  /** The region R8 read the decision and its state from: the first in name order that holds it. */
  cluster: string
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
  readonly detail: string
  constructor(status: number, code: string, detail: string) {
    super(`HTTP ${status}${code ? ` ${code}` : ''}${detail ? `: ${detail}` : ''}`)
    this.status = status
    this.code = code
    this.detail = detail
  }
}

/** A list read page after page that holds more than its limit: its message names the limit. */
export class ListLimit extends Error {}

/** The sentence a tile or a panel shows for a read that failed. */
export function errorSentence(e: unknown): string {
  if (e instanceof ListLimit) return e.message
  if (e instanceof PostureError && e.code === 'scope-not-found') return 'No subject of the compliance model belongs to this scope.'
  // A region the filter names whose findings are not delivered or not known (CMP-150): its reason, never an empty view.
  if (e instanceof PostureError && (e.code === 'region-not-delivered' || e.code === 'region-not-known')) return `${e.detail}.`
  // A 404 with no error body: no route of that path (a view whose package has not delivered it).
  if (e instanceof PostureError && e.status === 404 && !e.code) return 'The API of this Sovereign does not serve this view.'
  return `The route answered ${e instanceof Error ? e.message : String(e)}.`
}

/** The error of an answer other than 200: the decision routes (R8 to R11) write their text as message, the others as detail. */
async function failure(res: Response): Promise<PostureError> {
  const body = (await res.json().catch(() => null)) as { error?: string; detail?: string; message?: string } | null
  return new PostureError(res.status, body?.error ?? '', body?.detail ?? body?.message ?? '')
}

export async function getJSON<T>(url: string): Promise<T> {
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) throw await failure(res)
  return (await res.json()) as T
}

/** The body of a JSON route as the bytes it writes (the OSCAL export, route R17: the file is the document as served). */
export async function getText(url: string): Promise<string> {
  const res = await authedFetch(url, { headers: { Accept: 'application/json' } })
  if (!res.ok) throw await failure(res)
  return res.text()
}

/** The base of the compliance routes: the Sovereign's, or the Organization's of the session on ORGANIZATION_HUB (CMP-141). */
export const base = complianceBase

export function url(sov: string, path: string, scope: ComplianceScopeRef, region: string, extra: Record<string, string | number> = {}): string {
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
export type Scope = ComplianceScopeRef | null

export function useRoute<T>(sov: string, key: readonly unknown[], scope: Scope, fn: () => Promise<T>, comp: boolean | ComplianceScopeRef | null, windowMs?: number) {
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

/** A run of a backup schedule on route R14: its name, its phase and when it finished (absent while it runs). */
export interface ResilienceRun {
  name: string
  phase: string
  finished?: string
}

/** A row of the view schedules of route R14: a schedule of the backup tool or of the database operator, judged by rule B. */
export interface ResilienceSchedule {
  engine: string
  namespace: string
  name: string
  expression: string
  paused: boolean
  intervalSeconds: number
  result: Result
  message: string
  lastSuccess: ResilienceRun | null
  newestRun: ResilienceRun | null
  /** The instant the schedule fails rule B without a new success; absent when it is not known. */
  deadline?: string
  /** The subjects of the scope the schedule covers. */
  subjects: number
}

/** A row of the view locations of route R14: a storage location of the backup tool. */
export interface ResilienceLocation {
  namespace: string
  name: string
  provider: string
  bucket: string
  default: boolean
  phase: string
  lastValidated?: string
}

/** The transition a Continuum's controller reports: the move in progress or last concluded, and the outcome of its group. */
export interface ContinuityTransition {
  id?: string
  from?: string
  to?: string
  startedAt?: string
  /** true when the region of the old Primary was lost and the move promotes without a demotion token. */
  lossMode?: boolean
  outcome?: string
  message?: string
}

/** A row of the view continuity of route R14: a Continuum, what its controller reports, and rule C on it (CMP-113). */
export interface ContinuityRow {
  namespace: string
  name: string
  /** "<namespace>/<name>" of the Application it governs; '' when it names none. */
  application: string
  /** Its transition group; "<namespace>/<name>" when none is stated. */
  group: string
  regions: string[]
  /** The committed Primary; '' when none is committed. */
  primaryRegion: string
  desiredPrimaryRegion: string
  phase: string
  converged: boolean
  leaseHolder: string
  transition: ContinuityTransition
  result: Result
  message: string
}

/**
 * The summary of route R14 over the scope; continuityUnread names the Continuum kind while the API does not hold it.
 * The route always answers it as a list (empty when every kind is read); only an API that predates the Continuums
 * leaves it out.
 */
export interface ResilienceSummary {
  subjects: number
  declared: number
  recent: number
  schedules: number
  schedulesFailing: number
  locations: number
  locationsAvailable: number
  continuums: number
  groups: number
  groupsHealthy: number
  groupsFailing: number
  unread: string[] | null
  continuityUnread?: string[]
}

export type ResilienceView = 'locations' | 'schedules' | 'continuity'

export interface ResilienceAnswer<R> {
  items: R[]
  summary: ResilienceSummary
}

/** R14: one view of the resilience of the scope, its rows and the summary (CMP-113). */
export function useResilienceView<R>(sov: string, scope: Scope, region: string, view: ResilienceView) {
  return useRoute(sov, ['resilience-view', region, view], scope, () => getJSON<ResilienceAnswer<R>>(url(sov, '/resilience', scope ?? SOVEREIGN, region, { view })), scope)
}

/** The decisions of the Sovereign (route R8, every decision once). */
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

/** The answer of the findings of a region: delivered, or left out of the figures with the reason (CMP-150). */
export interface RegionAnswer {
  cluster: string
  state: 'delivered' | 'not-delivered' | 'not-known'
  reason: string
}

/** The answer of a producer: reporting; stale (ready and silent for 24 hours); not reporting or not known, with the reason. */
export type ProducerState = 'reporting' | 'stale' | 'not-reporting' | 'not-known'

/** One producer of a region on route R18. */
export interface ProducerRow {
  producer: 'engine' | 'scanner' | 'sensor' | 'backup' | 'machines'
  state: ProducerState
  /** null: the workload is not read or not installed. */
  ready: boolean | null
  version: string
  /** null: never reported, or not known. */
  lastReport: string | null
  reason: string
}

/** One result of the conformance report of the suite: its own group, never scored. */
export interface ConformanceResult {
  check: string
  result: Result
  severity: string
  message: string
  report: string
  /** The time of the result, else of its report's creation; null when neither is known. */
  observedAt: string | null
}

/** One region of route R18: the answer of its findings, its producers, the lock violations, the group Platform conformance and the exemptions of its model. */
export interface ClusterRow extends RegionAnswer {
  producers: ProducerRow[]
  /** null: not known, with lockReason. */
  lockViolations: number | null
  lockReason: string
  conformance: { group: string; state: ProducerState; reason: string; counts: Counts | null; results: ConformanceResult[] | null }
  /** null unless the region is delivered. */
  exemptions: Array<{ namespace: string; checks: string[]; reason: string; owner: string }> | null
  /** The uses of the console's break-glass write in this region (CMP-152); never scored. Absent from an API older than it. */
  breakGlass?: BreakGlassAnswer
  /** The access signals of this region (CMP-155); shown, never scored. Absent from an API older than it. */
  access?: AccessAnswer
  /** The secrets signals of this region (CMP-154); shown, never scored. Absent from an API older than it. */
  secrets?: SecretsAnswer
}

/** One secrets signal: a count with its limit; or none, because the region serves no such kind or because it cannot be read, with the reason. */
export interface SecretCount {
  state: 'counted' | 'not-installed' | 'not-known'
  count?: number
  limit?: number
  over?: boolean
  /** Of the static secrets: those whose kind has no stated rotation period, so not in the count. */
  withoutPeriod?: number
  reason?: string
}

/** The secrets signals of a region: Secrets no register entry matches, register entries with an overdue review, static secrets older than their rotation period. */
export interface SecretsAnswer {
  unregistered: SecretCount
  reviewsOverdue: SecretCount
  staticOverAge: SecretCount
}

/** One access signal: a count; or none, because the region serves no such kind or because it cannot be read, with the reason. */
export interface AccessCount {
  state: 'counted' | 'not-installed' | 'not-known'
  count: number | null
  reason: string
}

/** The grants active now, the targets whose policy requires no approval, and the session findings without a disposition. */
export interface AccessAnswer {
  grantsActive: AccessCount
  targetsNoApproval: AccessCount
  findingsUndisposed: AccessCount
}

/** A number of break-glass uses: null when not known, with the reason. */
export interface BreakGlassAnswer {
  uses: number | null
  reason: string
}

/** Route R18: the regions, and beside them the time the break-glass uses are counted from (null: not known) and the uses whose region is not known. */
export interface ClustersAnswer {
  items: ClusterRow[]
  /** Absent from an API older than CMP-152. */
  breakGlass?: { since: string | null; regionNotKnown: BreakGlassAnswer }
}

/** The workloads of the producers on the state stream, by their label app.kubernetes.io/name; bp-machine-operations is the machine controller's (CMP-156). */
const PRODUCER_LABELS: ReadonlySet<string> = new Set(['kyverno-admission-controller', 'trivy-operator', 'falco', 'velero', 'bp-machine-operations'])

/** The access kinds route R18 counts (CMP-155). */
const ACCESS_KINDS: ReadonlySet<string> = new Set(['accessgrant', 'accesstarget', 'accesssession'])

/** The group of the access kinds: a definition of it decides whether a region serves them. */
const ACCESS_GROUP = '.access.openova.io'

/** The kinds of the state stream route R18 reads: the producers' workloads, the runs of the backup tool, the access kinds and their definitions. */
export const PRODUCER_KINDS = ['deployment', 'daemonset', 'velerobackup', 'accessgrant', 'accesstarget', 'accesssession', 'customresourcedefinition'] as const

/**
 * An event of the state stream concerns route R18 when it is a run of the
 * backup tool, an access object, a definition of an access kind (a region that
 * loses it answers "Not installed in this region") or a producer's workload;
 * any other leaves it alone.
 */
export function producerEvent(_: ClustersAnswer | undefined, ev: K8sStreamEvent): typeof UNCHANGED | undefined {
  if (ev.kind === 'velerobackup' || ACCESS_KINDS.has(ev.kind)) return undefined
  if (ev.kind === 'customresourcedefinition') {
    return (ev.object?.metadata as { name?: string } | undefined)?.name?.endsWith(ACCESS_GROUP) ? undefined : UNCHANGED
  }
  const labels = (ev.object?.metadata as { labels?: Record<string, string> } | undefined)?.labels
  return PRODUCER_LABELS.has(labels?.['app.kubernetes.io/name'] ?? '') ? undefined : UNCHANGED
}

/**
 * Route R18: every region of the Sovereign. Pushed by the compliance stream
 * (the change frames of every region, and a frame of kind producer at the
 * instant a producer turns stale, a frame of kind break-glass at a use) and
 * by the state stream of the producers' workloads; it polls only while a
 * stream is down.
 */
export function useClusters(sov: string) {
  return useLiveQuery<ClustersAnswer>({
    queryKey: ['posture', sov, 'clusters'],
    queryFn: () => getJSON<ClustersAnswer>(`${base(sov)}/clusters`),
    sovereignId: sov,
    compliance: true,
    kinds: PRODUCER_KINDS,
    reduce: producerEvent,
    // The regions are the Sovereign's: not read for an Organization (CMP-141).
    enabled: !!sov && sov !== ORGANIZATION_HUB,
    retry: false,
  })
}

/** One region of a policy on route R6 (CMP-072): every answer read from that region. */
export interface ModeRegion {
  region: string
  /** The mode the region's engine carries: the only source of "in force"; null: modeReason. */
  mode: 'enforce' | 'audit' | null
  modeReason?: string
  state: 'in-force' | 'requested' | 'default' | 'not-known'
  pendingChangeId?: string
  /** The region's subjects whose finding fails: refused on their next change under enforce; null: failingReason. */
  failing: number | null
  failingReason?: string
  subjects: SubjectRef[]
}

/** A policy of route R6 with the mode the values document in Git requests. */
export interface PolicyRow {
  name: string
  title?: string
  valuesKey: string
  switchable: boolean
  requested: 'enforce' | 'audit' | null
  requestedReason?: string
  changeId?: string
  etag?: string
  regions: ModeRegion[] | null
}

/** R6: the policies, pushed by the compliance stream (a frame of kind policy when an engine's policy object changes). */
export function usePolicies(sov: string) {
  // The modes are the Sovereign's: not read for an Organization (CMP-141).
  return useRoute(sov, ['policies'], sov === ORGANIZATION_HUB ? null : SOVEREIGN, async () => (await getJSON<{ items: PolicyRow[] }>(`${base(sov)}/policies`)).items, true)
}

/** R7: one commit of the mode to every region, compare-and-swap on the document read (etag). */
export async function putMode(sov: string, name: string, mode: 'enforce' | 'audit', etag: string): Promise<{ changeId: string; noop: boolean }> {
  const res = await authedFetch(`${base(sov)}/policies/${encodeURIComponent(name)}/mode`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json', ...(etag ? { 'If-Match': `"${etag}"` } : {}) },
    body: JSON.stringify({ mode }),
  })
  const body = (await res.json().catch(() => null)) as { error?: string; detail?: string; changeId?: string; noop?: boolean } | null
  if (!res.ok) throw new PostureError(res.status, body?.error ?? '', body?.detail ?? '')
  return { changeId: body?.changeId ?? '', noop: body?.noop === true }
}

/** The mode a switch sets: the other of what the document requests, or of the first region's engine. */
export function targetOf(p: PolicyRow): 'enforce' | 'audit' {
  return (p.requested ?? p.regions?.[0]?.mode) === 'enforce' ? 'audit' : 'enforce'
}
