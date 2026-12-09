/**
 * state.ts — the address of the posture hub (CMP-052).
 *
 * Every filter, list variant, tile, narrowing, drawer and table setting of
 * the hub is a key of the query of the address, read by readState and
 * written by writeState; no component of the hub keeps such state anywhere
 * else, so a reload or a shared link opens the same view. An absent key is
 * the default (''). The tab is the path: /posture (Overview),
 * /posture/readiness (Readiness), /posture/security/vulnerabilities (Vulnerabilities, CMP-093),
 * /posture/security/runtime (Runtime, CMP-101), /posture/security/hardening and
 * /posture/security/network-secrets (Hardening, Network and secrets, CMP-093),
 * /posture/frameworks and /posture/frameworks/$fid (Frameworks, one framework, CMP-123),
 * /posture/decisions (Decisions, CMP-082), /posture/clusters (Clusters, CMP-150),
 * /posture/policies (Policies, CMP-072), /posture/history (History, CMP-131) and
 * /posture/resilience (Resilience, CMP-113).
 *
 *   org env app region ns kind owner   the filter bar
 *   result                             one of the seven results
 *   q                                  free text over the subject name
 *   axis check                         the selected axis or check
 *   view                               the list variant (workloads, applications, namespaces, map; images, vulnerabilities;
 *                                      namespaces, roles, benchmark; found: the views of the Security screens;
 *                                      7d, 30d, 90d, 366d: the days the History tab shows;
 *                                      locations, schedules, continuity, regions: the views of the Resilience tab)
 *   tile                               the active tile filter
 *   wl                                 <cluster>/<namespace>/<kind>/<name>: narrows the hub to one workload
 *   open                               the record shown in the drawer
 *   sort group page cols               the table (page holds the cursor of the page shown)
 *   from to                            two snapshot dates (the History tab)
 */
import type { ComplianceScopeRef } from '@/lib/useLiveQuery'
import type { SubjectRow } from './api'

export const STATE_KEYS = [
  'org', 'env', 'app', 'region', 'ns', 'kind', 'owner', 'result', 'q', 'axis', 'check',
  'view', 'tile', 'wl', 'open', 'sort', 'group', 'page', 'cols', 'from', 'to',
] as const

export type StateKey = (typeof STATE_KEYS)[number]
export type PostureState = Record<StateKey, string>
export type PostureTab = 'overview' | 'readiness' | 'vulnerabilities' | 'runtime' | 'hardening' | 'network-secrets' | 'frameworks' | 'decisions' | 'clusters' | 'policies' | 'history' | 'resilience'

/** The keys that do not change which rows a listing holds: changing them keeps the page (a list variant reads every page). */
const TABLE_ONLY: ReadonlySet<StateKey> = new Set(['open', 'cols', 'group', 'page', 'view'])

/**
 * The state of a search: the object the router parsed, URLSearchParams or a
 * query string. A key not of the hub is dropped; a number or a boolean the
 * router parsed from the text reads as that text.
 */
export function readState(search: string | URLSearchParams | Record<string, unknown>): PostureState {
  const get: (k: string) => unknown =
    typeof search === 'string' || search instanceof URLSearchParams
      ? ((p) => (k: string) => p.get(k))(new URLSearchParams(search))
      : (k: string) => search[k]
  const out = {} as PostureState
  for (const k of STATE_KEYS) {
    const v = get(k)
    out[k] = typeof v === 'string' ? v.trim() : typeof v === 'number' || typeof v === 'boolean' ? String(v) : ''
  }
  return out
}

/** The query of a state for the router: its keys that are not empty, in the order of STATE_KEYS. */
export function writeState(s: Partial<PostureState>): Record<string, string> {
  const out: Record<string, string> = {}
  for (const k of STATE_KEYS) {
    const v = s[k]
    if (v) out[k] = v
  }
  return out
}

/** The state after a change. A change of anything but the table's own keys returns to the first page. */
export function patch(s: PostureState, change: Partial<PostureState>): PostureState {
  const next = { ...s, ...change }
  if ((Object.keys(change) as StateKey[]).some((k) => !TABLE_ONLY.has(k))) next.page = change.page ?? ''
  return next
}

/** A tile is a filter: a click sets it, a second click clears it. */
export function toggleTile(s: PostureState, tile: string): Partial<PostureState> {
  return { tile: s.tile === tile ? '' : tile }
}

/**
 * The scope the routes read: the narrowest filter of the bar wins (workload,
 * Application, namespace, Environment, Organization), else the Sovereign. A
 * namespace is named in its cluster: the region of the bar, else `cluster`;
 * null while neither is known.
 */
export function scopeOf(s: PostureState, cluster: string): ComplianceScopeRef | null {
  if (s.wl) return { scope: 'workload', id: s.wl }
  if (s.app) return { scope: 'application', id: `${s.org}/${s.app}` }
  if (s.ns) {
    const c = s.region || cluster
    return c ? { scope: 'namespace', id: `${c}/${s.ns}` } : null
  }
  if (s.env) return { scope: 'environment', id: s.env }
  if (s.org) return { scope: 'organization', id: s.org }
  return { scope: 'sovereign', id: '' }
}

/** Splits "a/b" at its first "/". */
const pair = (v: string): [string, string] => {
  const i = v.indexOf('/')
  return i < 0 ? ['', v] : [v.slice(0, i), v.slice(i + 1)]
}

/** A filter of the bar that names a scope of the routes. */
export type ScopeFilter = 'org' | 'env' | 'app' | 'ns'

/**
 * The change that chooses a scope filter of the bar: an Organization, an
 * Environment, an Application `<org>/<app>` or a namespace `<region>/<ns>`;
 * '' clears it. The routes read one scope (scopeOf), so a choice leaves
 * behind every scope filter that would win over it or that it need not lie
 * in, and the bar never shows as chosen a filter the reads do not honour: a
 * namespace chosen after an Application leaves the Application and its
 * Organization, an Application chosen in a namespace leaves the namespace.
 * Clearing the Organization clears the Application named in it. An
 * Environment keeps the Organization beside it: the bar offers the
 * Environments of that Organization only.
 */
export function chooseScope(key: ScopeFilter, value: string): Partial<PostureState> {
  const [outer, inner] = pair(value)
  switch (key) {
    case 'org':
      return value ? { org: value, env: '', app: '', ns: '' } : { org: '', app: '' }
    case 'env':
      return value ? { env: value, app: '', ns: '' } : { env: '' }
    case 'app':
      return value ? { org: outer, app: inner, env: '', ns: '' } : { app: '' }
    case 'ns':
      return value ? { region: outer, ns: inner, org: '', env: '', app: '' } : { ns: '' }
  }
}

/** The columns the chooser shows ('' : every column). */
export function colsOf(s: PostureState): string[] {
  return s.cols ? s.cols.split(',').filter(Boolean) : []
}

/**
 * The workloads of the subjects route that the hub lists: the route filters
 * by scope and result; the tile filters (mandatory, critical-overdue), the
 * kind and the free text apply to the rows read (one page of the Workloads
 * table, every subject of the other variants). Every scope filter the bar
 * shows keeps the rows that lie in it too, so no row is listed outside a
 * filter shown as chosen, also in an address written by hand that names two
 * scopes (scopeOf reads one).
 */
export function keptRows(rows: SubjectRow[], s: PostureState): SubjectRow[] {
  const q = s.q.toLowerCase()
  return rows.filter(
    (r) =>
      (!s.org || r.organization === s.org) &&
      (!s.env || r.environment === s.env) &&
      (!s.app || (r.organization === s.org && r.application === s.app)) &&
      (!s.ns || r.subject.namespace === s.ns) &&
      (s.tile !== 'mandatory' || r.mandatoryFailing > 0) &&
      (s.tile !== 'critical-overdue' || r.vulnerabilities.criticalOverdue > 0) &&
      (!s.kind || r.subject.kind.toLowerCase() === s.kind.toLowerCase()) &&
      (!q || r.subject.name.toLowerCase().includes(q)),
  )
}
