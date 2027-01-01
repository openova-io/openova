/**
 * machineOps.api.ts — the client of the Machine operations pages (INF-490):
 * the maintenance windows, patch and scan policies, hardening baselines, runs,
 * sources and workers of bp-machine-operations. The lists are the generic list of each
 * kind, live queries an event of the kind invalidates; a change is a commit of
 * the object's file into the folder of every region, through the intent routes
 * of catalyst-api:
 *
 *   GET    /api/v1/sovereigns/{id}/k8s/{kind}?namespace=catalyst-infra
 *   GET    /api/v1/sovereigns/{cluster}/k8s/{kind}/{ns}/{name}       (the row's own region copy, read again just before an edit's save)
 *   PUT    /api/v1/sovereign/machine-ops/{plural}/{ns}/{name}       {spec} as the body; If-Match: absent when adding,
 *                                                                    the change-id of the copy read when editing
 *   DELETE /api/v1/sovereign/machine-ops/{plural}/{ns}/{name}
 *
 * An edit's If-Match is the change-id the region applied: a change committed
 * to Git and not yet applied carries another, so the route answers 409
 * conflict instead of overwriting it. A refusal shows the route's own sentence
 * only for the refusals of a caller's own mistake; every other answer a fixed
 * sentence (refusalSentence).
 */

import { useQueryClient } from '@tanstack/react-query'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { useLiveQuery } from '@/lib/useLiveQuery'

/** The namespace every object of bp-machine-operations lives in; the routes refuse any other. */
export const NAMESPACE = 'catalyst-infra'

/** The label Helm writes on the objects the chart creates: those are changed through the chart's values. */
const MANAGED_BY = 'app.kubernetes.io/managed-by'

/** The annotation the intent routes write on every object they commit: the change that wrote it. */
export const CHANGE_ID = 'catalyst.openova.io/change-id'

export type TabId = 'windows' | 'patch-policies' | 'scan-policies' | 'baselines' | 'runs' | 'sources' | 'workers'

/** One object of a list, with the cluster that holds the copy when more than one cluster answered. */
export interface OpsObject {
  metadata: { name: string; namespace?: string; labels?: Record<string, string>; annotations?: Record<string, string> }
  spec?: Record<string, unknown>
  status?: Record<string, unknown>
  cluster?: string
}

export interface Column {
  head: string
  value: (o: OpsObject) => string
}

export interface Tab {
  id: TabId
  label: string
  path: string
  /** The kind of the generic list. */
  kind: string
  /** The plural of the intent routes; null for a kind the console only reads. */
  plural: string | null
  /** What the page calls one object of the tab. */
  noun: string
  empty: string
  columns: Column[]
  /** The spec a new object starts from, and what to change in it. */
  template?: { spec: Record<string, unknown>; hint: string }
}

/** The value a cell shows for a field that is not set. */
export const NONE = '—'

function at(o: unknown, ...path: string[]): unknown {
  let v: unknown = o
  for (const p of path) {
    if (v === null || typeof v !== 'object' || Array.isArray(v)) return undefined
    v = (v as Record<string, unknown>)[p]
  }
  return v
}

function text(v: unknown): string {
  if (typeof v === 'string') return v === '' ? NONE : v
  if (typeof v === 'number' || typeof v === 'boolean') return String(v)
  return NONE
}

function time(v: unknown): string {
  return typeof v === 'string' && v !== '' ? when(v) : NONE
}

/** The Ready condition of an object: ready, unknown, or not ready with its reason. */
function ready(o: OpsObject): string {
  const list = at(o, 'status', 'conditions')
  const c = Array.isArray(list) ? (list as Array<{ type?: string; status?: string; reason?: string }>).find((x) => x?.type === 'Ready') : undefined
  if (!c) return NONE
  if (c.status === 'True') return 'ready'
  const state = c.status === 'False' ? 'not ready' : 'unknown'
  return c.reason ? `${state}: ${c.reason}` : state
}

/** The sentence of the Ready condition: what is missing, or that nothing is. */
function readyMessage(o: OpsObject): string {
  const list = at(o, 'status', 'conditions')
  const c = Array.isArray(list) ? (list as Array<{ type?: string; message?: string }>).find((x) => x?.type === 'Ready') : undefined
  return text(c?.message)
}

const SELECT_MACHINES = { matchExpressions: [{ key: 'machines.openova.io/class', operator: 'Exists' }] }

export const TABS: readonly Tab[] = [
  {
    id: 'windows',
    label: 'Windows',
    path: '/machine-operations',
    kind: 'maintenancewindow',
    plural: 'maintenancewindows',
    noun: 'maintenance window',
    empty: 'No maintenance window is defined.',
    columns: [
      { head: 'Time zone', value: (o) => text(at(o, 'spec', 'timeZone')) },
      {
        head: 'Open',
        value: (o) => {
          const v = at(o, 'status', 'open')
          return v === true ? 'open' : v === false ? 'closed' : NONE
        },
      },
      { head: 'Next open', value: (o) => time(at(o, 'status', 'nextOpen')) },
      { head: 'Next close', value: (o) => time(at(o, 'status', 'nextClose')) },
    ],
    template: {
      spec: { timeZone: 'UTC', spans: [{ days: ['sa'], start: '02:00', duration: '4h' }] },
      hint: 'A span opens on its days at its start, in the time zone, for its duration.',
    },
  },
  {
    id: 'patch-policies',
    label: 'Patch policies',
    path: '/machine-operations/patch-policies',
    kind: 'patchpolicy',
    plural: 'patchpolicies',
    noun: 'patch policy',
    empty: 'No patch policy is defined.',
    columns: [
      { head: 'Window', value: (o) => text(at(o, 'spec', 'windowRef', 'name')) },
      { head: 'Suspended', value: (o) => (at(o, 'spec', 'suspended') === true ? 'yes' : 'no') },
      { head: 'Current ring', value: (o) => text(at(o, 'status', 'currentRing')) },
      { head: 'Last run', value: (o) => text(at(o, 'status', 'lastRunName')) },
    ],
    template: {
      spec: { machineSelector: SELECT_MACHINES, windowRef: { name: '' }, rings: [{ name: 'all', matchLabels: {} }] },
      hint: 'Set windowRef.name to a window of the Windows tab: a run starts its targets only while that window is open.',
    },
  },
  {
    id: 'scan-policies',
    label: 'Scan policies',
    path: '/machine-operations/scan-policies',
    kind: 'scanpolicy',
    plural: 'scanpolicies',
    noun: 'scan policy',
    empty: 'No scan policy is defined.',
    columns: [
      {
        head: 'Profiles',
        value: (o) => {
          const p = at(o, 'spec', 'profiles')
          return Array.isArray(p) && p.length > 0 ? p.map(String).join(', ') : NONE
        },
      },
      { head: 'Schedule', value: (o) => text(at(o, 'spec', 'schedule')) },
      { head: 'Next scan', value: (o) => time(at(o, 'status', 'nextScheduleAt')) },
      { head: 'Last run', value: (o) => text(at(o, 'status', 'lastRunName')) },
    ],
    template: {
      spec: { machineSelector: SELECT_MACHINES, profiles: ['inventory'] },
      hint: 'Add a schedule (cron) to scan on a timetable; without one a scan runs only when it is started.',
    },
  },
  {
    id: 'baselines',
    label: 'Hardening baselines',
    path: '/machine-operations/baselines',
    kind: 'hardeningbaseline',
    plural: 'hardeningbaselines',
    noun: 'hardening baseline',
    empty: 'No hardening baseline is defined.',
    columns: [
      { head: 'Content', value: (o) => text(at(o, 'spec', 'content', 'source')) },
      { head: 'Release', value: (o) => text(at(o, 'spec', 'content', 'release')) },
      {
        head: 'Profiles',
        value: (o) => {
          const p = at(o, 'spec', 'profiles')
          return Array.isArray(p) ? String(p.length) : NONE
        },
      },
    ],
    template: {
      spec: {
        content: { source: 'complianceascode', release: '0.1.82' },
        profiles: [{ osFamily: 'ubuntu', osVersion: '24.04', profileId: 'xccdf_org.ssgproject.content_profile_cis_level1_server' }],
      },
      hint: 'One profile per operating system the baseline judges.',
    },
  },
  {
    id: 'runs',
    label: 'Runs',
    path: '/machine-operations/runs',
    kind: 'machinerun',
    plural: null,
    noun: 'run',
    empty: 'No run has been started.',
    columns: [
      { head: 'Kind', value: (o) => text(at(o, 'spec', 'kind')) },
      { head: 'Policy', value: (o) => text(at(o, 'spec', 'policyRef', 'name')) },
      { head: 'Phase', value: (o) => text(at(o, 'status', 'phase')) },
      { head: 'Started', value: (o) => time(at(o, 'status', 'startedAt')) },
      { head: 'Finished', value: (o) => time(at(o, 'status', 'finishedAt')) },
    ],
  },
  {
    id: 'sources',
    label: 'Sources',
    path: '/machine-operations/sources',
    kind: 'machinesource',
    plural: 'machinesources',
    noun: 'machine source',
    empty: 'No machine source is defined.',
    columns: [
      { head: 'Type', value: (o) => text(at(o, 'spec', 'type')) },
      { head: 'Ready', value: ready },
      { head: 'Sightings', value: (o) => text(at(o, 'status', 'lastEnumeration', 'sightings')) },
    ],
    template: {
      spec: { type: 'declared' },
      hint:
        'A declared source holds the machines you list in it. A hypervisor source lists the virtual machines of a migration source provider of its namespace, named in its provider field: {"type": "hypervisor", "hypervisor": {"provider": "<name>"}}; the provider never changes.',
    },
  },
  {
    id: 'workers',
    label: 'Workers',
    path: '/machine-operations/workers',
    kind: 'machineworker',
    plural: 'machineworkers',
    noun: 'worker',
    empty: 'No machine joins this Sovereign as a worker.',
    columns: [
      { head: 'Machine', value: (o) => text(at(o, 'spec', 'machineRef', 'name')) },
      { head: 'Architecture', value: (o) => text(at(o, 'status', 'facts', 'architecture')) },
      { head: 'Phase', value: (o) => text(at(o, 'status', 'phase')) },
      { head: 'State', value: readyMessage },
    ],
    template: {
      spec: { machineRef: { namespace: NAMESPACE, name: '' } },
      hint:
        'Set machineRef.name to an enrolled machine; it never changes. The machine is read first and nothing is changed on one that does not fit. Only a workload that tolerates machines.openova.io/joined runs on it. Removing the worker moves its workloads away and takes the machine out of the cluster.',
    },
  },
]

export function tabOf(id: TabId): Tab {
  const t = TABS.find((x) => x.id === id)
  if (!t) throw new Error(`no tab ${id}`)
  return t
}

/** Whether the chart of bp-machine-operations created the object: the routes refuse to change it. */
export function isChartDefault(o: OpsObject): boolean {
  return o.metadata.labels?.[MANAGED_BY] === 'Helm'
}

/**
 * Whether the intent routes wrote the object into the region folders: it
 * carries the change-id of the change that wrote it. Only such an object is
 * edited or removed here; any other copy (applied by hand) is in no region
 * folder, so the routes could not change it.
 */
export function isIntent(o: OpsObject): boolean {
  return !isChartDefault(o) && typeof o.metadata.annotations?.[CHANGE_ID] === 'string' && o.metadata.annotations[CHANGE_ID] !== ''
}

/** The change-id an object's copy carries, '' when none. */
export function changeIdOf(o: OpsObject | undefined): string {
  return o?.metadata.annotations?.[CHANGE_ID] ?? ''
}

/**
 * One row of a tab: the copy of an object one cluster holds. Every region
 * holds its own copy and its own status (each region runs its own patch
 * cycle), so a Sovereign of two regions shows an object once per region.
 */
export interface Row {
  object: OpsObject
  /** The cell of each column. */
  cells: string[]
}

/** The rows of a list, by name and then by cluster. */
export function rowsOf(tab: Tab, items: OpsObject[]): Row[] {
  const key = (o: OpsObject) => `${o.metadata.name}\u0000${o.cluster ?? ''}`
  return [...items]
    .sort((a, b) => (key(a) < key(b) ? -1 : key(a) > key(b) ? 1 : 0))
    .map((object) => ({ object, cells: tab.columns.map((col) => col.value(object)) }))
}

/** A refusal of the API: the HTTP status, its code (the route's, else http-<status>) and the sentence the page shows. */
export class MachineOpsError extends Error {
  readonly status: number
  readonly code: string
  constructor(status: number, code: string, message: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

/**
 * The refusals that are the caller's own mistake, by status (intent.go of
 * catalyst-api's machines routes writes them with a detail for the person).
 */
const OWN_MISTAKES: Record<number, readonly string[]> = {
  400: ['bad-request'],
  404: ['not-found'],
  // still-removing: an add of a name a region cluster still holds while its Flux prunes the earlier object; the detail names the region.
  409: ['chart-default', 'referenced', 'still-removing'],
  422: ['namespace-not-allowed', 'invalid-name', 'expiry-invalid', 'expiry-too-far', 'reserved-label-key', 'reference-missing'],
}

/**
 * The 503 refusals of a dependency the API reads before a commit: the same
 * request may pass a moment later (region-not-read: a region cluster's cache
 * could not be read, so the route does not know whether the name is free).
 */
const TRY_LATER: readonly string[] = ['intent-not-ready', 'intent-unavailable', 'git-unavailable', 'region-not-read']

export const NOT_ALLOWED = 'You are not allowed to do this.'
/**
 * An edit whose object changed or went away between the dialog's read and the
 * save, or whose last change is committed and not yet applied by the region.
 */
export const CHANGED = 'This was changed since you opened it, or its last change is not applied yet. Reload and try again in a moment.'
export const TRY_AGAIN = 'The change cannot be committed right now. Try again in a moment.'

interface RefusalBody {
  error?: unknown
  detail?: unknown
  fields?: unknown
}

/**
 * The sentence a refusal shows: the route's detail for a refusal of the
 * caller's own mistake, the fields a schema refused, a fixed sentence for 401,
 * 403 and a dependency to try again, and for every other answer a fixed
 * sentence with the status. A raw body is never shown. (A 409 conflict is an
 * If-Match the route refused, which the dialog words: an add's absent, an
 * edit's change-id.)
 */
export function refusalSentence(status: number, code: string, b: RefusalBody): string {
  if (status === 401 || status === 403) return NOT_ALLOWED
  if (status === 503 && TRY_LATER.includes(code)) return TRY_AGAIN
  if (status === 422 && code === 'schema-invalid' && Array.isArray(b.fields)) {
    const parts = (b.fields as Array<{ path?: unknown; message?: unknown }>)
      .filter((f) => typeof f?.path === 'string' && typeof f?.message === 'string')
      .map((f) => `${String(f.path)}: ${String(f.message)}`)
    if (parts.length > 0) return `The spec does not match the schema of the kind: ${parts.join('; ')}.`
  }
  if ((OWN_MISTAKES[status] ?? []).includes(code) && typeof b.detail === 'string' && b.detail.trim() !== '') return b.detail.trim()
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
    const b = (body !== null && typeof body === 'object' && !Array.isArray(body) ? body : {}) as RefusalBody
    const code = typeof b.error === 'string' && b.error !== '' ? b.error : `http-${res.status}`
    throw new MachineOpsError(res.status, code, refusalSentence(res.status, code, b))
  }
  return body as T
}

function objects(id: string, kind: string): string {
  return `${API_BASE}/v1/sovereigns/${encodeURIComponent(id)}/k8s/${encodeURIComponent(kind)}`
}

function route(plural: string, name: string): string {
  return `${API_BASE}/v1/sovereign/machine-ops/${encodeURIComponent(plural)}/${NAMESPACE}/${encodeURIComponent(name)}`
}

/**
 * Every object of a kind in the namespace of bp-machine-operations, page
 * after page of the generic list. On a Sovereign of more than one region each
 * item names the cluster that holds it.
 */
export async function listObjects(id: string, kind: string): Promise<OpsObject[]> {
  const items: OpsObject[] = []
  let next = ''
  do {
    const q = new URLSearchParams({ limit: '5000', namespace: NAMESPACE })
    if (next) q.set('continue', next)
    const page = await call<{ items?: OpsObject[]; continue?: string }>(`${objects(id, kind)}?${q.toString()}`)
    for (const it of page.items ?? []) if (it.metadata?.namespace === NAMESPACE) items.push(it)
    next = page.continue ?? ''
  } while (next)
  return items
}

/**
 * One object as one cluster holds it. The id is the Sovereign's, or the id of
 * one of its clusters (the cluster a row of a list names) to read that
 * region's own copy.
 */
export function getObject(id: string, kind: string, name: string): Promise<OpsObject> {
  return call<OpsObject>(`${objects(id, kind)}/${NAMESPACE}/${encodeURIComponent(name)}`)
}

/** The answer of a change: committed to Git; each region applies it on its next reconcile. */
export interface Committed {
  changeId: string
  commit: string
  state: string
}

/** The If-Match of an add: the route answers 409 conflict when any region folder holds the name. */
export const ABSENT = 'absent'

/**
 * Writes the spec of an object into the folder of every region, on the
 * condition of ifMatch: ABSENT for an add, so the route answers 409 conflict
 * instead of replacing an object that exists; the change-id of the copy an
 * edit read, so the route answers 409 conflict when a region folder holds
 * another change.
 */
export function putSpec(plural: string, name: string, spec: Record<string, unknown>, ifMatch: string): Promise<Committed> {
  return call<Committed>(route(plural, name), {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', 'If-Match': ifMatch },
    body: JSON.stringify(spec),
  })
}

/** Removes the object's file from the folder of every region. */
export function deleteObject(plural: string, name: string): Promise<Committed> {
  return call<Committed>(route(plural, name), { method: 'DELETE' })
}

/** '' when a name is a DNS-1123 subdomain, else why not. */
export function nameProblem(name: string): string {
  if (name === '') return 'Give the object a name.'
  if (name.length > 253) return 'A name has at most 253 characters.'
  if (!/^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$/.test(name)) {
    return 'A name holds lower-case letters, digits, "-" and ".", and starts and ends with a letter or a digit.'
  }
  return ''
}

/** The spec a text holds, or why it holds none: the spec is one JSON object. */
export function parseSpec(raw: string): { spec?: Record<string, unknown>; problem: string } {
  let v: unknown
  try {
    v = JSON.parse(raw)
  } catch (e) {
    return { problem: `The spec is not JSON: ${e instanceof Error ? e.message : String(e)}` }
  }
  if (v === null || typeof v !== 'object' || Array.isArray(v)) return { problem: 'The spec is one JSON object.' }
  return { spec: v as Record<string, unknown>, problem: '' }
}

/** A JSON text with the keys of every object sorted, so two reads of one spec compare equal. */
export function canonical(v: unknown): string {
  if (Array.isArray(v)) return `[${v.map(canonical).join(',')}]`
  if (v !== null && typeof v === 'object') {
    const o = v as Record<string, unknown>
    return `{${Object.keys(o)
      .sort()
      .map((k) => `${JSON.stringify(k)}:${canonical(o[k])}`)
      .join(',')}}`
  }
  return JSON.stringify(v)
}

const KEY = ['live', 'machine-ops'] as const

export function useMachineOps(tab: Tab, id: string) {
  return useLiveQuery({
    queryKey: [...KEY, tab.id, id],
    queryFn: () => listObjects(id, tab.kind),
    sovereignId: id,
    kinds: [tab.kind],
    retry: false,
  })
}

/** Reads every list again after a write; the stream brings the state the write leads to. */
export function useMachineOpsRefresh(): () => void {
  const qc = useQueryClient()
  return () => void qc.invalidateQueries({ queryKey: [...KEY] })
}

/** The sentence of a failed read or write. */
export function sentenceOf(e: unknown): string {
  if (e instanceof Error && e.message) return e.message
  return 'The request failed.'
}

/** A time as YYYY-MM-DD HH:MM UTC. */
export function when(t: string): string {
  const d = new Date(t)
  if (Number.isNaN(d.getTime())) return t
  return `${d.toISOString().slice(0, 16).replace('T', ' ')} UTC`
}
