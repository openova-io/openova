/**
 * resourcesLive — what an event of the Sovereign's Kubernetes state stream
 * does to the reads of the Resources pages (CTL-372). Each page reads once
 * through useLiveQuery (src/lib/useLiveQuery.ts) and then:
 *
 *   - the kind list (ResourcesListPage) takes a change or a deletion of an
 *     object it shows in place, matched by uid, and reads again only for an
 *     object it does not hold yet (ADDED): where a new row falls (order,
 *     first page, the server's shaping) is the list route's to say;
 *   - the Pod of the log page (PodLogsPage) takes a change of itself in
 *     place; its deletion, or a new Pod of that name, reads it again;
 *   - a search (ResourcesSearchPage) is a list of kind, namespace and name,
 *     so a change never concerns it; an object of a searched kind that
 *     appears or goes away with a name that matches reads it again.
 *
 * Every other event answers UNCHANGED, so it never reads. While a read
 * holds no value (it failed or has not answered yet) the list takes no
 * event and the Pod page reads only for a new Pod of its name; a search
 * reads for a matching name either way. The pages keep no stream and no
 * scope gate of their own: the hook opens the stream, and never in an
 * Organization session.
 */

import { UNCHANGED, type K8sStreamEvent } from '@/lib/useLiveQuery'
import type { K8sObject } from '@/widgets/architecture-graph/useK8sCacheStream'
import type { K8sListResponse, K8sSearchResponse } from './resources.api'

/** The kinds the Search page searches and groups, so the kinds its read depends on. */
export const SEARCH_KINDS = ['pod', 'deployment', 'service', 'configmap', 'secret', 'ingress'] as const

type Reduced<T> = T | typeof UNCHANGED | undefined

function metaOf(ev: K8sStreamEvent): NonNullable<K8sObject['metadata']> {
  return (ev.object as K8sObject).metadata ?? {}
}

/** The list of one stream kind, in namespace `ns` when it is not ''. */
export function reduceList(kind: string, ns: string) {
  return (current: K8sListResponse | undefined, ev: K8sStreamEvent): Reduced<K8sListResponse> => {
    const m = metaOf(ev)
    if (ev.kind !== kind || (ns !== '' && m.namespace !== ns) || current === undefined) return UNCHANGED
    const at = m.uid ? current.items.findIndex((it) => it.metadata?.uid === m.uid) : -1
    if (at < 0) return ev.type === 'ADDED' ? undefined : UNCHANGED
    const items =
      ev.type === 'DELETED'
        ? current.items.filter((_, i) => i !== at)
        : current.items.map((it, i) => (i === at ? (ev.object as K8sObject) : it))
    return { ...current, items }
  }
}

/** The Pod `ns`/`name` of the log page, read by its name as the URL names it. */
export function reducePod(ns: string, name: string) {
  return (current: K8sObject | undefined, ev: K8sStreamEvent): Reduced<K8sObject> => {
    const m = metaOf(ev)
    if (ev.kind !== 'pod' || m.namespace !== ns || m.name !== name) return UNCHANGED
    if (current !== undefined && current.metadata?.uid === m.uid) {
      return ev.type === 'DELETED' ? undefined : (ev.object as K8sObject)
    }
    // Another Pod of that name: a new one is read; the same name in another
    // region's cluster changing is not this page's Pod.
    return ev.type === 'ADDED' ? undefined : UNCHANGED
  }
}

/** The search for `q`: the search route matches the name, case-insensitive. */
export function reduceSearch(q: string) {
  const needle = q.trim().toLowerCase()
  return (_current: K8sSearchResponse | undefined, ev: K8sStreamEvent): Reduced<K8sSearchResponse> => {
    if (!(SEARCH_KINDS as readonly string[]).includes(ev.kind) || ev.type === 'MODIFIED') return UNCHANGED
    return (metaOf(ev).name ?? '').toLowerCase().includes(needle) ? undefined : UNCHANGED
  }
}
