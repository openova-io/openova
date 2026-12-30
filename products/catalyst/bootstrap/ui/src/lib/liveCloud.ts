/**
 * liveCloud — what an event of the Sovereign's Kubernetes state stream, or a
 * hint of the deployment's jobs stream, does to the reads of the Cloud
 * views and of the readiness chip (CTL-376). Each view reads once through
 * useLiveQuery (src/lib/useLiveQuery.ts) and reads again only for an event
 * that can change what it shows; every other event answers UNCHANGED.
 *
 *   - The reconciler graph of the Architecture page reads
 *     GET /deployments/{id}/reconciliation. Its handler
 *     (api/internal/handler/reconciliation_dag.go) builds one node per bp-*
 *     HelmRelease of flux-system, one per declarative reconciler (Certificate,
 *     CNPG Cluster, ExternalSecret, Application, Environment, Organization,
 *     Continuum) and one per Flux Kustomization reconcile leaf of the jobs
 *     store. An event of a node's object is compared with the node: the same
 *     state and message read nothing (the Application controller's periodic
 *     status rewrite is such an event); an object that is new, that goes
 *     away, or that would show another state or message reads the graph
 *     once, and so does an event of a reconciler while the graph holds no
 *     value. The Kustomization nodes are rows of the jobs store, so a hint
 *     of a reconcile leaf reads it.
 *   - A resource's events (EventsPanel) and a reconciler's controller log
 *     tail (ControllerLogsPane) have no stream of their own (Events are not
 *     cached, log lines are not objects): they read again when the object
 *     they are about changes. A kind the state stream does not carry is never
 *     asked of it (the server refuses the whole shared connection for an
 *     unknown kind); such a view depends on a stream it cannot open and stays
 *     on the hook's 60-second read.
 *   - The readiness chip reads GET /deployments/{id}. The operation in
 *     progress is a property of the deployment's jobs, so a hint of a job
 *     that changed reads it; the Degraded flag is the census of the regions'
 *     HelmReleases, so a HelmRelease event reads it, and once more when the
 *     server's census window has passed (censusFollowUpMs). Until the chip holds a
 *     snapshot of a deployment that is not provisioning, no event announces
 *     the change it waits for (the end of Phase 1), so the chip opens no
 *     state stream and the hook reads it every 60 seconds besides on every
 *     hint.
 *
 * No view keeps a stream or a scope gate of its own: the hook opens the
 * streams, and never in an Organization session.
 */

import { UNCHANGED, type JobsHint, type K8sStreamEvent } from '@/lib/useLiveQuery'
import type { ReconciliationDAG, ReconState } from '@/lib/reconciliation.api'
import { GRAPH_K8S_KINDS } from '@/widgets/architecture-graph/useK8sCacheStream'

type Reduced<T> = T | typeof UNCHANGED | undefined
type Obj = Record<string, unknown>

const READ = undefined

/** The declarative reconciler kinds of the graph: stream kind → the id prefix of its node. */
const DECLARATIVE_IDS: Readonly<Record<string, string>> = {
  certificate: 'certificate',
  cnpgcluster: 'cluster',
  externalsecret: 'externalsecret',
  application: 'application',
  environment: 'environment',
  organization: 'organization',
  continuum: 'continuum',
}

/** The kinds the reconciler graph's read depends on (the Kustomization leaves come from the jobs store). */
export const RECONCILER_GRAPH_KINDS: readonly string[] = ['helmrelease', ...Object.keys(DECLARATIVE_IDS)]

/** The kinds the readiness chip's read depends on. */
export const READINESS_KINDS: readonly string[] = ['helmrelease']

/**
 * The kinds this module knows the state stream carries: exactly those the
 * Cloud page streams (CLOUD_PAGE_K8S_KINDS of cloud-list/kinds.ts, not
 * imported: that module imports the list pages, and so this one). The Cloud
 * graph's own kinds, the reconciler graph's, the other kinds of the Cloud
 * list, and the Flux reconcilers the management tab drives that are cached
 * (OCIRepository, HelmRepository and HelmChart are not).
 */
const STREAM_KINDS: ReadonlySet<string> = new Set<string>([
  ...GRAPH_K8S_KINDS,
  ...RECONCILER_GRAPH_KINDS,
  'kustomization',
  'gitrepository',
  'cronjob',
  'secret',
  'ciliumnetworkpolicy',
  'ciliumclusterwidenetworkpolicy',
  'machine',
  'virtualmachine',
  'webapplicationfirewall',
  'storageclass',
  'policyreport',
  'clusterpolicyreport',
  'cnpgdatabase',
  'useraccess',
])

/** The state-stream name of a kind, or '' when the stream does not carry it (so it is never asked for). */
export function streamKindOf(kind: string): string {
  const k = kind.trim().toLowerCase()
  return STREAM_KINDS.has(k) ? k : ''
}

function field(o: unknown, ...path: string[]): unknown {
  let at = o
  for (const p of path) {
    if (at === null || typeof at !== 'object') return undefined
    at = (at as Obj)[p]
  }
  return at
}

const text = (v: unknown): string => (typeof v === 'string' ? v : '')

function meta(ev: K8sStreamEvent): { name: string; namespace: string } {
  return { name: text(field(ev.object, 'metadata', 'name')), namespace: text(field(ev.object, 'metadata', 'namespace')) }
}

/** A condition of an object (Ready unless named), as the handler reads it. */
function readyOf(o: unknown, type = 'Ready'): { status: string; reason: string; message: string } | undefined {
  const conds = field(o, 'status', 'conditions')
  for (const c of Array.isArray(conds) ? conds : []) {
    if (field(c, 'type') === type) {
      return { status: text(field(c, 'status')), reason: text(field(c, 'reason')), message: text(field(c, 'message')) }
    }
  }
  return undefined
}

/** The graph node id of an event's object, '' when the graph holds no node for it. */
function nodeIdOf(ev: K8sStreamEvent): string {
  const { name, namespace } = meta(ev)
  if (name === '') return ''
  if (ev.kind === 'helmrelease') {
    if (namespace !== 'flux-system' || !name.startsWith('bp-')) return ''
    const app = name.slice('bp-'.length)
    return 'bp-' + (app.startsWith('bp-') ? app.slice('bp-'.length) : app)
  }
  const prefix = DECLARATIVE_IDS[ev.kind]
  return prefix === undefined ? '' : `${prefix}/${namespace}/${name}`
}

/** The state and message the handler gives a declarative reconciler. */
function declarativeNode(kind: string, o: unknown): { state: ReconState; message: string } {
  if (kind === 'cnpgcluster') {
    const phase = text(field(o, 'status', 'phase')).trim()
    const p = phase.toLowerCase()
    const state: ReconState = p.includes('healthy') ? 'Reconciled' : p.includes('failed') || p.includes('unrecoverable') ? 'Degraded' : 'Reconciling'
    return { state, message: phase === '' ? 'no phase reported yet' : phase }
  }
  const ready = readyOf(o)
  const stalled = ready?.status === 'False' && ready.reason.trim().toLowerCase() === 'stalled'
  const state: ReconState = ready?.status === 'True' ? 'Reconciled' : stalled ? 'Degraded' : 'Reconciling'
  return { state, message: ready && ready.message.trim() !== '' ? ready.message : 'no Ready condition reported' }
}

/** The helmwatch state of a HelmRelease (helmwatch.go DeriveState) → the message it gives one with no Ready message (messageFromConditions). */
const HR_STATE_MESSAGES = {
  pending: 'HelmRelease observed, waiting for first reconcile',
  installing: 'Helm install in progress',
  installed: 'Helm install complete; Ready=True',
  degraded: 'Ready=False without InstallFailed/UpgradeFailed reason',
  failed: 'Helm install failed',
} as const
const HR_FAILED_REASONS: ReadonlySet<string> = new Set(['InstallFailed', 'UpgradeFailed', 'ChartPullError', 'ChartLoadError', 'ArtifactFailed'])
const HR_WORKING_REASONS: ReadonlySet<string> = new Set(['Progressing', 'ReconcileStarted', 'DependencyNotReady'])

/**
 * The state and message the handler gives a bp-* HelmRelease: helmwatch.go
 * snapshotFromHelmRelease (DeriveState from the Ready status, reason and
 * message, the suspension, and IsStalledHelmRelease: a Stalled=True
 * condition or a RetriesExceeded reason) mapped by reconciliation_dag.go
 * reconStateForComponent. A release that runs out of retries gains
 * Stalled=True with the same Ready condition, and its node turns Degraded.
 * The live Phase-1 watcher keeps a stalled degraded release Drifted; such a
 * node reads again on each event of its release, which costs only a read.
 */
function helmReleaseNode(o: unknown): { state: ReconState; message: string } {
  const ready = readyOf(o)
  const suspended = field(o, 'spec', 'suspend') === true
  let hr: keyof typeof HR_STATE_MESSAGES = 'pending'
  if (suspended || ready?.status === 'True') hr = 'installed'
  else if (ready?.status === 'Unknown') hr = 'installing'
  else if (ready?.status === 'False') {
    const m = ready.message.toLowerCase()
    if (m.includes("dependency '") && m.includes('is not ready')) hr = 'pending'
    else if (HR_FAILED_REASONS.has(ready.reason)) hr = 'failed'
    else if (HR_WORKING_REASONS.has(ready.reason)) hr = 'installing'
    else hr = 'degraded'
  }
  const stalled =
    readyOf(o, 'Stalled')?.status === 'True' || (ready?.status === 'False' && ready.reason.trim().toLowerCase() === 'retriesexceeded')
  if (stalled && hr === 'degraded') hr = 'failed'
  const message = ready && ready.message !== '' ? ready.message : HR_STATE_MESSAGES[hr]
  if (suspended) return { state: 'Suspended', message }
  const state: ReconState =
    hr === 'installed' ? 'Reconciled' : hr === 'failed' && stalled ? 'Degraded' : hr === 'degraded' ? 'Drifted' : 'Reconciling'
  return { state, message }
}

/**
 * The reconciler graph of the Architecture page. While it holds no value (a
 * first read that failed or has not answered) an event of a reconciler it
 * would show reads it: the graph depends on that object, and no fallback
 * read comes while the streams are open.
 */
export function reduceReconcilers(current: ReconciliationDAG | undefined, ev: K8sStreamEvent): Reduced<ReconciliationDAG> {
  const id = nodeIdOf(ev)
  if (id === '') return UNCHANGED
  if (current === undefined) return READ
  const held = current.nodes.find((n) => n.id === id)
  if (ev.type === 'DELETED') return held ? READ : UNCHANGED
  if (!held) return ev.type === 'ADDED' ? READ : UNCHANGED
  const now = ev.kind === 'helmrelease' ? helmReleaseNode(ev.object) : declarativeNode(ev.kind, ev.object)
  return now.state === held.state && now.message === (held.message ?? '') ? UNCHANGED : READ
}

function jobNameOf(h: JobsHint): string {
  const at = h.jobId.indexOf(':')
  return at < 0 ? h.jobId : h.jobId.slice(at + 1)
}

/** A hint of a Kustomization reconcile leaf of the jobs store (job id `<deployment>:reconcile-<name>`). */
export function isReconcileLeafHint(h: JobsHint): boolean {
  return h.kind === 'job-upserted' && jobNameOf(h).startsWith('reconcile-')
}

/** The object `kind` `ns`/`name` a view is about ('' namespace for a cluster-scoped one): any event of it reads the view. */
export function reduceObjectOf<T>(kind: string, ns: string, name: string) {
  return (_current: T | undefined, ev: K8sStreamEvent): Reduced<T> => {
    const m = meta(ev)
    return ev.kind === kind && m.namespace === ns && m.name === name ? READ : UNCHANGED
  }
}

/** The readiness chip: a HelmRelease event reads the census, once the chip holds a snapshot. */
export function reduceReadiness<T>(current: T | undefined, ev: K8sStreamEvent): Reduced<T> {
  return ev.kind === 'helmrelease' && current != null ? READ : UNCHANGED
}

/**
 * The server derives the region census by a live list at most once in 30
 * seconds (region_health_live.go liveRegionCensusTTL, stamped on the
 * attempt) and answers every other read with the census it holds, the
 * frozen Phase-1 census included; only the census of the live watchers is
 * derived on each read.
 */
export const CENSUS_WINDOW_MS = 31_000
const HELD_CENSUS: ReadonlySet<string> = new Set(['live-list', 'phase1-snapshot'])

/**
 * How long after the answer of a read that a HelmRelease event started the
 * chip reads once more, 0 for none. A census the server holds may be from
 * before the event; a read after the window gets one listed after it. That
 * read starts no further one, so it is no clock.
 */
export function censusFollowUpMs(snap: { regionCensusSource?: string } | null | undefined): number {
  return HELD_CENSUS.has(snap?.regionCensusSource ?? '') ? CENSUS_WINDOW_MS : 0
}

/** A hint of a job that changed (not a log line, not an execution of a job whose row did not change). */
export function isReadinessHint(h: JobsHint): boolean {
  return h.kind === 'job-upserted'
}
