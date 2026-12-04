/**
 * appDetailLive — what an event of the Sovereign's Kubernetes state stream
 * does to the reads of the application detail page and its tabs (CTL-370).
 * Each read goes through useLiveQuery (src/lib/useLiveQuery.ts) once, and
 * again only for an event of an object its route reads; every other event
 * answers UNCHANGED. No reducer writes a value of its own: the routes build
 * their answers (synthesised from a HelmRelease, joined with the catalog,
 * derived from the Pods of every region), so what a view shows is the
 * route's to say.
 *
 *   - The detail (GET …/applications/{name}) reads the Application of that
 *     name, or in its place the HelmRelease of that name or release name,
 *     the HTTPRoutes of its target namespace (the external URL) and the
 *     Continuum `dr-<name>` (the DR state).
 *   - The status (GET …/applications/{name}/status) reads the Application of
 *     that name, in the namespace when the page names one, or the
 *     HelmRelease of that name or release name.
 *   - The instances of a Blueprint (GET /catalyst/v1/catalog/{bp}/instances)
 *     read the Applications of that Blueprint and the HelmReleases of its
 *     chart.
 *   - The endpoints (GET /catalyst/v1/apps/{uid}/endpoints) read the
 *     Application of that uid; the rest is the Blueprint's declaration.
 *   - The placement (GET …/applications/{name}/placement) is derived from
 *     where the component's Pods run: a Pod in the page's namespace, or one
 *     whose name or a label value holds the component's name, reads it.
 *   - The Logs and Resources tabs list one kind in the install namespace
 *     with the install label selector: an object there that the selector
 *     chooses, or one the list holds by name, reads it.
 *
 * The pages keep no stream and no scope gate of their own: the hook opens
 * the stream, and never in an Organization session.
 */

import { UNCHANGED, type K8sStreamEvent } from '@/lib/useLiveQuery'

type Reduced = typeof UNCHANGED | undefined
type Obj = Record<string, unknown>

/** Read the query again (the hook invalidates it once per 250 ms window). */
const READ = undefined

/** The kinds the detail read depends on. */
export const DETAIL_KINDS: readonly string[] = ['application', 'continuum', 'helmrelease', 'httproute']
/** The kinds the status read depends on. */
export const STATUS_KINDS: readonly string[] = ['application', 'helmrelease']
/** The kinds the instances read of a Blueprint depends on. */
export const INSTANCES_KINDS: readonly string[] = ['application', 'helmrelease']
/** The kinds the endpoints read depends on. */
export const ENDPOINTS_KINDS: readonly string[] = ['application']
/** The kinds the placement read depends on. */
export const PLACEMENT_KINDS: readonly string[] = ['pod']

function text(o: unknown, ...path: string[]): string {
  let at = o
  for (const p of path) {
    if (at === null || typeof at !== 'object') return ''
    at = (at as Obj)[p]
  }
  return typeof at === 'string' ? at : ''
}

interface Meta {
  name: string
  namespace: string
  uid: string
  labels: Record<string, string>
}

function metaOf(ev: K8sStreamEvent): Meta {
  const md = (ev.object as Obj | undefined)?.metadata
  const labels = md !== null && typeof md === 'object' ? (md as Obj).labels : undefined
  return {
    name: text(md, 'name'),
    namespace: text(md, 'namespace'),
    uid: text(md, 'uid'),
    labels: labels !== null && typeof labels === 'object' ? (labels as Record<string, string>) : {},
  }
}

/** The Application `name` (in `ns` when it is not ''), or the HelmRelease the route reads in its place. */
function namesApplication(ev: K8sStreamEvent, name: string, ns: string): boolean {
  const m = metaOf(ev)
  if (ev.kind === 'application') return m.name === name && (ns === '' || m.namespace === ns)
  if (ev.kind === 'helmrelease') return m.name === name || text(ev.object, 'spec', 'releaseName') === name
  return false
}

/** The detail of the Application `name`; `current` names the target namespace of its HTTPRoutes. */
export function reduceApplicationDetail(name: string) {
  return (current: { namespace?: string; targetNamespace?: string } | null | undefined, ev: K8sStreamEvent): Reduced => {
    if (namesApplication(ev, name, '')) return READ
    const m = metaOf(ev)
    if (ev.kind === 'continuum') return m.name === `dr-${name}` ? READ : UNCHANGED
    if (ev.kind === 'httproute') {
      const ns = current?.targetNamespace || current?.namespace || ''
      return ns !== '' && m.namespace === ns ? READ : UNCHANGED
    }
    return UNCHANGED
  }
}

/** The status of the Application `name`, in `ns` when it is not ''. */
export function reduceApplicationStatus(name: string, ns: string) {
  return (_current: unknown, ev: K8sStreamEvent): Reduced => (namesApplication(ev, name, ns) ? READ : UNCHANGED)
}

/** The instances of the Blueprint `blueprint` (with or without its bp- prefix). */
export function reduceInstances(blueprint: string) {
  const bare = blueprint.replace(/^bp-/, '')
  return (_current: unknown, ev: K8sStreamEvent): Reduced => {
    if (ev.kind === 'application') {
      return text(ev.object, 'spec', 'blueprintRef', 'name').replace(/^bp-/, '') === bare ? READ : UNCHANGED
    }
    if (ev.kind === 'helmrelease') return text(ev.object, 'spec', 'chart', 'spec', 'chart') === `bp-${bare}` ? READ : UNCHANGED
    return UNCHANGED
  }
}

/** The endpoints of the Application of uid `uid`. */
export function reduceEndpoints(uid: string) {
  return (_current: unknown, ev: K8sStreamEvent): Reduced =>
    ev.kind === 'application' && uid !== '' && metaOf(ev).uid === uid ? READ : UNCHANGED
}

/** The placement of the component `name`, whose Pods run in `ns` when it is not '' or carry its name. */
export function reducePlacement(name: string, ns: string) {
  const needle = name.replace(/^bp-/, '').toLowerCase()
  return (_current: unknown, ev: K8sStreamEvent): Reduced => {
    if (ev.kind !== 'pod' || needle === '') return UNCHANGED
    const m = metaOf(ev)
    if (ns !== '' && m.namespace === ns) return READ
    const values = [m.name, ...Object.values(m.labels)]
    return values.some((v) => typeof v === 'string' && v.toLowerCase().includes(needle)) ? READ : UNCHANGED
  }
}

/**
 * Whether `labels` satisfy `selector`. Equality terms are evaluated
 * (`k=v`, `k==v`, `k!=v`, `k`, `!k`); a selector with a set term
 * (`in`, `notin`) is taken as choosing every object, so its list reads for
 * any object of its namespace rather than miss one.
 */
export function selects(selector: string, labels: Record<string, string>): boolean {
  if (selector.includes('(')) return true
  for (const raw of selector.split(',')) {
    const t = raw.trim()
    if (t === '') continue
    const ne = t.indexOf('!=')
    if (ne >= 0) {
      if (labels[t.slice(0, ne).trim()] === t.slice(ne + 2).trim()) return false
      continue
    }
    const eq = t.indexOf('=')
    if (eq >= 0) {
      const value = t.slice(t[eq + 1] === '=' ? eq + 2 : eq + 1).trim()
      if (labels[t.slice(0, eq).trim()] !== value) return false
      continue
    }
    if (t.startsWith('!')) {
      if (t.slice(1).trim() in labels) return false
      continue
    }
    if (!(t in labels)) return false
  }
  return true
}

/**
 * A list of the stream kind `kind` in the namespace `ns` chosen by
 * `selector`. `held` names the objects the list holds, so an object that
 * stops matching (its labels changed) still reads it.
 */
export function reduceSelection<T>(kind: string, ns: string, selector: string, held: (current: T) => readonly string[]) {
  return (current: T | undefined, ev: K8sStreamEvent): Reduced => {
    const m = metaOf(ev)
    if (ev.kind !== kind || m.namespace !== ns) return UNCHANGED
    if (selects(selector, m.labels)) return READ
    return current !== undefined && held(current).includes(m.name) ? READ : UNCHANGED
  }
}
