/**
 * resourcesLive.test.ts — CTL-372: what an event of the state stream does to
 * the reads of the Resources pages. A reducer answers a new value (taken in
 * place, no read), undefined (read again) or UNCHANGED (nothing happens);
 * an event it does not know is UNCHANGED, never undefined.
 */
import { describe, expect, it } from 'vitest'
import { UNCHANGED, type K8sStreamEvent } from '@/lib/useLiveQuery'
import type { K8sListResponse, K8sSearchResponse } from './resources.api'
import { SEARCH_KINDS, reduceList, reducePod, reduceSearch } from './resourcesLive'

type Meta = { name: string; namespace?: string; uid?: string }

const ev = (kind: string, type: K8sStreamEvent['type'], metadata: Meta, status?: Record<string, unknown>): K8sStreamEvent => ({
  cluster: 'c1',
  kind,
  type,
  object: { metadata, ...(status ? { status } : {}) },
  at: 'now',
})

const pod = (name: string, uid: string, phase = 'Running') => ({ metadata: { name, namespace: 'shop', uid }, status: { phase } })

const list = (cont?: string): K8sListResponse => ({
  kind: 'pod',
  cluster: 'c1',
  items: [pod('web-1', 'u1'), pod('web-2', 'u2')],
  ...(cont ? { continue: cont } : {}),
})

describe('resourcesLive — the kind list', () => {
  it('takes a change or a deletion of a shown object in place by uid; the same name with another uid is not that row', () => {
    const r = reduceList('pod', 'shop')
    const cur = list()
    const changed = r(cur, ev('pod', 'MODIFIED', { name: 'web-1', namespace: 'shop', uid: 'u1' }, { phase: 'Failed' })) as K8sListResponse
    expect(changed.items.map((it) => [it.metadata?.name, it.status?.['phase']])).toEqual([['web-1', 'Failed'], ['web-2', 'Running']])
    expect(changed.kind).toBe('pod')
    const gone = r(cur, ev('pod', 'DELETED', { name: 'web-2', namespace: 'shop', uid: 'u2' })) as K8sListResponse
    expect(gone.items.map((it) => it.metadata?.name)).toEqual(['web-1'])
    expect(r(cur, ev('pod', 'MODIFIED', { name: 'web-1', namespace: 'shop', uid: 'other-region' }))).toBe(UNCHANGED)
  })

  it('reads again only for an object it does not hold that is ADDED, also when the list is a first page', () => {
    const r = reduceList('pod', '')
    expect(r(list(), ev('pod', 'ADDED', { name: 'web-3', namespace: 'shop', uid: 'u3' }))).toBeUndefined()
    expect(r(list('NTAw'), ev('pod', 'ADDED', { name: 'web-3', namespace: 'shop', uid: 'u3' }))).toBeUndefined()
    expect(r(list(), ev('pod', 'MODIFIED', { name: 'web-3', namespace: 'shop', uid: 'u3' }))).toBe(UNCHANGED)
    expect(r(list(), ev('pod', 'DELETED', { name: 'web-3', namespace: 'shop', uid: 'u3' }))).toBe(UNCHANGED)
  })

  it('leaves it UNCHANGED for another kind, another namespace, or while the list holds no value', () => {
    const r = reduceList('pod', 'shop')
    expect(r(list(), ev('deployment', 'ADDED', { name: 'web', namespace: 'shop', uid: 'd1' }))).toBe(UNCHANGED)
    expect(r(list(), ev('pod', 'ADDED', { name: 'db-0', namespace: 'data', uid: 'u9' }))).toBe(UNCHANGED)
    expect(r(undefined, ev('pod', 'ADDED', { name: 'web-3', namespace: 'shop', uid: 'u3' }))).toBe(UNCHANGED)
    expect(r(undefined, ev('pod', 'MODIFIED', { name: 'web-1', namespace: 'shop', uid: 'u1' }))).toBe(UNCHANGED)
  })
})

describe('resourcesLive — the Pod of the log page', () => {
  it('takes a change of its Pod in place; the deletion of its Pod reads it again', () => {
    const r = reducePod('shop', 'web-1')
    const next = ev('pod', 'MODIFIED', { name: 'web-1', namespace: 'shop', uid: 'u1' }, { phase: 'Succeeded' })
    expect(r(pod('web-1', 'u1'), next)).toBe(next.object)
    expect(r(pod('web-1', 'u1'), ev('pod', 'DELETED', { name: 'web-1', namespace: 'shop', uid: 'u1' }))).toBeUndefined()
  })

  it('reads a new Pod of its name, also while it holds no value; that name changing in another cluster is not its Pod', () => {
    const r = reducePod('shop', 'web-1')
    expect(r(pod('web-1', 'u1'), ev('pod', 'ADDED', { name: 'web-1', namespace: 'shop', uid: 'u7' }))).toBeUndefined()
    expect(r(undefined, ev('pod', 'ADDED', { name: 'web-1', namespace: 'shop', uid: 'u7' }))).toBeUndefined()
    expect(r(pod('web-1', 'u1'), ev('pod', 'MODIFIED', { name: 'web-1', namespace: 'shop', uid: 'u7' }))).toBe(UNCHANGED)
    expect(r(pod('web-1', 'u1'), ev('pod', 'DELETED', { name: 'web-1', namespace: 'shop', uid: 'u7' }))).toBe(UNCHANGED)
  })

  it('leaves it UNCHANGED for another Pod, another kind, or a change while it holds no value', () => {
    const r = reducePod('shop', 'web-1')
    expect(r(pod('web-1', 'u1'), ev('pod', 'MODIFIED', { name: 'web-2', namespace: 'shop', uid: 'u2' }))).toBe(UNCHANGED)
    expect(r(pod('web-1', 'u1'), ev('pod', 'MODIFIED', { name: 'web-1', namespace: 'data', uid: 'u8' }))).toBe(UNCHANGED)
    expect(r(pod('web-1', 'u1'), ev('service', 'MODIFIED', { name: 'web-1', namespace: 'shop', uid: 's1' }))).toBe(UNCHANGED)
    expect(r(undefined, ev('pod', 'MODIFIED', { name: 'web-1', namespace: 'shop', uid: 'u1' }))).toBe(UNCHANGED)
  })
})

describe('resourcesLive — the search', () => {
  const found: K8sSearchResponse = { items: [{ kind: 'pod', name: 'web-1', namespace: 'shop' }], total: 1 }

  it('reads again when an object of a searched kind with a matching name appears or goes away, also while it holds no value', () => {
    const r = reduceSearch(' WEB ')
    expect(r(found, ev('pod', 'ADDED', { name: 'web-2', namespace: 'shop' }))).toBeUndefined()
    expect(r(found, ev('ingress', 'DELETED', { name: 'my-Web', namespace: 'shop' }))).toBeUndefined()
    expect(r(undefined, ev('secret', 'ADDED', { name: 'web-tls', namespace: 'shop' }))).toBeUndefined()
  })

  it('leaves it UNCHANGED for a change, a name that does not match, or a kind it does not search', () => {
    const r = reduceSearch('web')
    expect(r(found, ev('pod', 'MODIFIED', { name: 'web-1', namespace: 'shop' }))).toBe(UNCHANGED)
    expect(r(found, ev('pod', 'ADDED', { name: 'db-0', namespace: 'shop' }))).toBe(UNCHANGED)
    expect(r(found, ev('node', 'ADDED', { name: 'web-node' }))).toBe(UNCHANGED)
    expect(SEARCH_KINDS).toEqual(['pod', 'deployment', 'service', 'configmap', 'secret', 'ingress'])
  })
})
