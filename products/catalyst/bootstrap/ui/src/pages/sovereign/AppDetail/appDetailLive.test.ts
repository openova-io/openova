/**
 * appDetailLive.test.ts — CTL-370: which events of the state stream read the
 * application detail page's queries again. A reducer answers undefined (read
 * once more) only for an object its route reads, and UNCHANGED for every
 * other event, also while the query holds no value.
 */
import { describe, expect, it } from 'vitest'
import { UNCHANGED, type K8sStreamEvent } from '@/lib/useLiveQuery'
import {
  reduceApplicationDetail,
  reduceApplicationStatus,
  reduceEndpoints,
  reduceInstances,
  reducePlacement,
  reduceSelection,
  selects,
} from './appDetailLive'

type Type = K8sStreamEvent['type']

function ev(
  kind: string,
  namespace: string,
  name: string,
  rest: { uid?: string; labels?: Record<string, string>; spec?: Record<string, unknown>; type?: Type } = {},
): K8sStreamEvent {
  return {
    cluster: 'd1',
    kind,
    type: rest.type ?? 'MODIFIED',
    object: { metadata: { name, namespace, uid: rest.uid ?? `uid-${name}`, labels: rest.labels ?? {} }, spec: rest.spec ?? {} },
    at: 'now',
  }
}

const detail = { name: 'blog', namespace: 'acme', targetNamespace: 'blog-web' }

describe('appDetailLive — the reducers', () => {
  it('the detail reads for its Application, the HelmRelease of its name or release name, its Continuum and an HTTPRoute of its target namespace, and nothing else', () => {
    const r = reduceApplicationDetail('blog')
    expect(r(detail, ev('application', 'acme', 'blog'))).toBeUndefined()
    expect(r(detail, ev('helmrelease', 'flux-system', 'blog'))).toBeUndefined()
    expect(r(detail, ev('helmrelease', 'acme', 'blog-acme', { spec: { releaseName: 'blog' } }))).toBeUndefined()
    expect(r(detail, ev('continuum', 'acme', 'dr-blog'))).toBeUndefined()
    expect(r(detail, ev('httproute', 'blog-web', 'web'))).toBeUndefined()
    expect(r(detail, ev('application', 'acme', 'shop'))).toBe(UNCHANGED)
    expect(r(detail, ev('helmrelease', 'flux-system', 'shop', { spec: { releaseName: 'shop' } }))).toBe(UNCHANGED)
    expect(r(detail, ev('continuum', 'acme', 'dr-shop'))).toBe(UNCHANGED)
    expect(r(detail, ev('httproute', 'acme', 'web'))).toBe(UNCHANGED)
  })

  it('every reducer answers UNCHANGED, never undefined, for a kind it does not read, also while it holds no value; the detail takes no HTTPRoute then', () => {
    const reducers: Array<(current: undefined, e: K8sStreamEvent) => unknown> = [
      reduceApplicationDetail('blog'),
      reduceApplicationStatus('blog', 'acme'),
      reduceInstances('bp-wordpress'),
      reduceEndpoints('uid-blog'),
      reducePlacement('blog', 'acme'),
      reduceSelection<string[]>('deployment', 'acme', 'app=blog', (names) => names),
    ]
    for (const r of reducers) {
      expect(r(undefined, ev('configmap', 'acme', 'blog', { uid: 'uid-blog', labels: { app: 'blog' } }))).toBe(UNCHANGED)
    }
    expect(reduceApplicationDetail('blog')(undefined, ev('httproute', 'blog-web', 'web'))).toBe(UNCHANGED)
    expect(reduceApplicationDetail('blog')(null, ev('httproute', 'blog-web', 'web'))).toBe(UNCHANGED)
  })

  it('the status reads for its Application in its namespace and for its HelmRelease, not for the same name in another namespace', () => {
    const r = reduceApplicationStatus('blog', 'acme')
    expect(r(undefined, ev('application', 'acme', 'blog'))).toBeUndefined()
    expect(r(undefined, ev('application', 'other', 'blog'))).toBe(UNCHANGED)
    expect(r(undefined, ev('helmrelease', 'flux-system', 'bp-blog', { spec: { releaseName: 'blog' } }))).toBeUndefined()
    expect(r(undefined, ev('helmrelease', 'flux-system', 'bp-shop'))).toBe(UNCHANGED)
    expect(reduceApplicationStatus('blog', '')(undefined, ev('application', 'other', 'blog'))).toBeUndefined()
  })

  it('the instances read for an Application of the Blueprint, with or without its bp- prefix, and a HelmRelease of its chart', () => {
    const r = reduceInstances('bp-wordpress')
    expect(r(undefined, ev('application', 'acme', 'blog', { spec: { blueprintRef: { name: 'bp-wordpress' } } }))).toBeUndefined()
    expect(r(undefined, ev('application', 'acme', 'blog', { spec: { blueprintRef: { name: 'wordpress' } }, type: 'DELETED' }))).toBeUndefined()
    expect(r(undefined, ev('helmrelease', 'flux-system', 'bp-wordpress', { spec: { chart: { spec: { chart: 'bp-wordpress' } } } }))).toBeUndefined()
    expect(r(undefined, ev('application', 'acme', 'shop', { spec: { blueprintRef: { name: 'bp-ghost' } } }))).toBe(UNCHANGED)
    expect(r(undefined, ev('helmrelease', 'flux-system', 'bp-ghost', { spec: { chart: { spec: { chart: 'bp-ghost' } } } }))).toBe(UNCHANGED)
  })

  it('the endpoints read only for the Application of their uid', () => {
    const r = reduceEndpoints('uid-blog')
    expect(r(undefined, ev('application', 'acme', 'blog', { uid: 'uid-blog' }))).toBeUndefined()
    expect(r(undefined, ev('application', 'acme', 'blog', { uid: 'uid-other' }))).toBe(UNCHANGED)
    expect(reduceEndpoints('')(undefined, ev('application', 'acme', 'blog', { uid: '' }))).toBe(UNCHANGED)
  })

  it('the placement reads for a Pod of its namespace or one whose name or a label value holds the component name, not for another Pod', () => {
    const r = reducePlacement('bp-keycloak', '')
    expect(r(undefined, ev('pod', 'keycloak', 'keycloak-0'))).toBeUndefined()
    expect(r(undefined, ev('pod', 'iam', 'x-0', { labels: { 'app.kubernetes.io/instance': 'Keycloak' } }))).toBeUndefined()
    expect(r(undefined, ev('pod', 'data', 'db-0', { labels: { app: 'postgres' } }))).toBe(UNCHANGED)
    const inNs = reducePlacement('blog', 'acme')
    expect(inNs(undefined, ev('pod', 'acme', 'web-0'))).toBeUndefined()
    expect(inNs(undefined, ev('pod', 'shop', 'web-0'))).toBe(UNCHANGED)
  })

  it('selects evaluates equality and existence terms, and takes a set term as choosing every object', () => {
    const labels = { app: 'blog', tier: 'web' }
    expect(selects('app=blog', labels)).toBe(true)
    expect(selects('app==blog,tier', labels)).toBe(true)
    expect(selects('app=shop', labels)).toBe(false)
    expect(selects('tier!=web', labels)).toBe(false)
    expect(selects('app,!canary', labels)).toBe(true)
    expect(selects('!tier', labels)).toBe(false)
    expect(selects('missing', labels)).toBe(false)
    expect(selects('app in (shop,ghost)', labels)).toBe(true)
  })

  it('a selection reads for an object of its kind and namespace that the selector chooses, or one it holds by name, and is UNCHANGED otherwise', () => {
    const r = reduceSelection<string[]>('pod', 'acme', 'app=blog', (names) => names)
    expect(r(undefined, ev('pod', 'acme', 'blog-1', { labels: { app: 'blog' }, type: 'ADDED' }))).toBeUndefined()
    expect(r(['blog-0'], ev('pod', 'acme', 'blog-0', { labels: { app: 'other' } }))).toBeUndefined()
    expect(r(['blog-0'], ev('pod', 'acme', 'shop-0', { labels: { app: 'shop' } }))).toBe(UNCHANGED)
    expect(r(undefined, ev('pod', 'acme', 'blog-0', { labels: { app: 'other' } }))).toBe(UNCHANGED)
    expect(r(['blog-0'], ev('pod', 'other', 'blog-0', { labels: { app: 'blog' } }))).toBe(UNCHANGED)
    expect(r(['blog-0'], ev('deployment', 'acme', 'blog', { labels: { app: 'blog' } }))).toBe(UNCHANGED)
  })
})
