/**
 * NetworkingPage.live-374.test.tsx — CTL-374: the Networking tabs are pushed.
 *
 *   - Each tab reads its route once and not again in two minutes while the
 *     state stream is open; it follows only the kinds its read depends on, and
 *     an event that would not change what it shows reads nothing.
 *   - An event that changes what a tab shows reads it once, and the change
 *     appears.
 *   - In an Organization session no tab opens the state stream (the API
 *     refuses it to that session; the hook decides it, not the page): each
 *     reads every 60 seconds, and keeps the client's staleness, so a remount
 *     reads it again.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, render, screen } from '@testing-library/react'
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'

const scope = vi.hoisted(() => ({ orgScoped: false }))
vi.mock('@/shared/lib/useConsoleScope', () => ({
  useConsoleScope: () => ({ orgScoped: scope.orgScoped, org: scope.orgScoped ? 'acme' : null, loading: false }),
}))
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: undefined }) }))
vi.mock('../PortalShell', () => ({ PortalShell: ({ children }: { children: React.ReactNode }) => <div>{children}</div> }))

import { NetworkingPage } from './NetworkingPage'

const DEP = 'd0123456789abcde'
type Slug = 'policies' | 'clustermesh' | 'netbird' | 'hubble'

const event = (kind: string, type: 'ADDED' | 'MODIFIED' | 'DELETED', namespace: string, name: string, rest: Record<string, unknown> = {}) => ({
  cluster: DEP,
  kind,
  type,
  object: { metadata: { name, namespace, uid: `${namespace}/${name}` }, ...rest },
  at: 'now',
})

const rules = (n: number) => Array.from({ length: n }, () => ({}))
const replicas = (ready: number, desired: number) => ({ status: { readyReplicas: ready, replicas: desired } })
const agent = (clusterName: string) => ({
  spec: { template: { spec: { containers: [{ name: 'cilium-agent', args: [`--cluster-name=${clusterName}`] }] } } },
  status: { numberReady: 2 },
})

function answers(): Record<Slug, unknown> {
  return {
    policies: {
      items: [{ kind: 'CiliumNetworkPolicy', name: 'allow-dns', namespace: 'shop', ingress_rules: 1, egress_rules: 1, created_at: 't' }],
      counts_by_kind: { CiliumNetworkPolicy: 1 },
      counts_by_namespace: { shop: 1 },
      total: 1,
    },
    clustermesh: {
      clusters: [{ name: 't1-hel', connected: true }],
      sources: ['cilium-clustermesh-configmap', 'cilium-daemonset'],
      total: 1,
      mesh_keys_present: true,
      self_cluster_name: 't1-fsn',
    },
    netbird: {
      installed: true,
      deployments: [{ name: 'netbird-management', namespace: 'netbird', ready: 0, desired: 1, available: false }],
      peers: [],
      hostname_hint: 'netbird.t1',
    },
    hubble: {
      hubble_enabled: true,
      relay_ready: true,
      ui_ready: false,
      deployments: [
        { name: 'hubble-relay', namespace: 'kube-system', ready: 1, desired: 1, available: true },
        { name: 'hubble-ui', namespace: 'kube-system', ready: 0, desired: 1, available: false },
      ],
    },
  }
}

let served = answers()
const reads: Record<Slug, number> = { policies: 0, clustermesh: 0, netbird: 0, hubble: 0 }
let undo: () => void

function installFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString()
      const m = url.match(new RegExp(`/v1/sovereigns/${DEP}/networking/(policies|clustermesh|netbird|hubble)$`))
      if (!m) return new Response('{}', { status: 404 })
      const slug = m[1] as Slug
      reads[slug] += 1
      return new Response(JSON.stringify(served[slug]), { status: 200, headers: { 'Content-Type': 'application/json' } })
    }),
  )
}

function renderAt(path: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const router = createRouter({
    routeTree: root.addChildren([
      createRoute({ getParentRoute: () => root, path: '/app/$deploymentId/networking/$slug', component: NetworkingPage }),
      createRoute({ getParentRoute: () => root, path: '/elsewhere', component: () => <div data-testid="elsewhere" /> }),
    ]),
    history: createMemoryHistory({ initialEntries: [path] }),
  })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router as never} />
    </QueryClientProvider>,
  )
  return router
}

/** The open Kubernetes state stream of the Sovereign. */
async function openStream(): Promise<FakeEventSource> {
  await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`))).toHaveLength(1))
  const es = FakeEventSource.live().find((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`)) as FakeEventSource
  act(() => es.open())
  return es
}

const kindsOf = (es: FakeEventSource) => (new URL(es.url, 'http://x').searchParams.get('kinds') ?? '').split(',').sort()

async function advance(ms: number): Promise<void> {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
  })
}

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  undo = FakeEventSource.install()
  served = answers()
  Object.assign(reads, { policies: 0, clustermesh: 0, netbird: 0, hubble: 0 })
  installFetch()
})

afterEach(() => {
  cleanup()
  scope.orgScoped = false
  resetLiveStreams()
  undo()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('CTL-374 — the Networking tabs are pushed', () => {
  it.each([
    [
      'policies',
      'policies-tab',
      ['ciliumclusterwidenetworkpolicy', 'ciliumnetworkpolicy', 'networkpolicy'],
      [event('ciliumnetworkpolicy', 'MODIFIED', 'shop', 'allow-dns', { spec: { ingress: rules(1), egress: rules(1) } }), event('pod', 'ADDED', 'shop', 'web-1')],
    ],
    [
      'clustermesh',
      'clustermesh-tab',
      ['configmap', 'daemonset', 'secret'],
      [event('daemonset', 'MODIFIED', 'kube-system', 'cilium', agent('t1-fsn')), event('secret', 'MODIFIED', 'kube-system', 'cilium-clustermesh-keys'), event('configmap', 'MODIFIED', 'shop', 'settings')],
    ],
    [
      'netbird',
      'netbird-tab',
      ['deployment'],
      [event('deployment', 'MODIFIED', 'netbird', 'netbird-management', replicas(0, 1)), event('deployment', 'MODIFIED', 'shop', 'web', replicas(1, 1))],
    ],
    [
      'hubble',
      'hubble-tab',
      ['configmap', 'deployment'],
      [event('deployment', 'MODIFIED', 'kube-system', 'hubble-relay', replicas(1, 1)), event('deployment', 'MODIFIED', 'kube-system', 'coredns', replicas(1, 2)), event('configmap', 'MODIFIED', 'kube-system', 'coredns')],
    ],
  ] as const)('the %s tab reads once, follows the kinds of its read, and reads nothing in two minutes for events that do not change it', async (slug, testId, kinds, quiet) => {
    renderAt(`/app/${DEP}/networking/${slug}`)
    await screen.findByTestId(testId)
    const es = await openStream()
    expect(kindsOf(es)).toEqual([...kinds])
    act(() => {
      for (const e of quiet) es.emit('message', e)
    })
    await advance(120_000)
    expect(reads[slug]).toBe(1)
    expect(FakeEventSource.instances.filter((e) => e.url.includes('/k8s/stream'))).toHaveLength(1)
  })

  it('a policy whose rules change reads the Policies tab once, and the new count shows', async () => {
    renderAt(`/app/${DEP}/networking/policies`)
    await screen.findByTestId('policy-row-shop-allow-dns')
    const es = await openStream()
    ;(served.policies as { items: { ingress_rules: number }[] }).items[0].ingress_rules = 3
    act(() => es.emit('message', event('ciliumnetworkpolicy', 'MODIFIED', 'shop', 'allow-dns', { spec: { ingress: rules(3), egress: rules(1) } })))
    await advance(300)
    await vi.waitFor(() => expect(screen.getByTestId('policy-row-shop-allow-dns').textContent).toContain('allow-dns31'))
    await advance(120_000)
    expect(reads.policies).toBe(2)
  })

  it('a new peer in the ClusterMesh ConfigMap reads the ClusterMesh tab once, and the peer appears', async () => {
    renderAt(`/app/${DEP}/networking/clustermesh`)
    await screen.findByTestId('clustermesh-peer-t1-hel')
    const es = await openStream()
    served.clustermesh = { ...(served.clustermesh as object), clusters: [{ name: 't1-ash', connected: true }, { name: 't1-hel', connected: true }], total: 2 }
    act(() => es.emit('message', event('configmap', 'MODIFIED', 'kube-system', 'cilium-clustermesh')))
    await advance(300)
    await screen.findByTestId('clustermesh-peer-t1-ash')
    expect(reads.clustermesh).toBe(2)
  })

  it('a NetBird Deployment that becomes ready reads the NetBird tab once, and the row shows it', async () => {
    renderAt(`/app/${DEP}/networking/netbird`)
    await screen.findByTestId('netbird-deployment-netbird-management')
    const es = await openStream()
    served.netbird = { ...(served.netbird as object), deployments: [{ name: 'netbird-management', namespace: 'netbird', ready: 1, desired: 1, available: true }] }
    act(() => es.emit('message', event('deployment', 'MODIFIED', 'netbird', 'netbird-management', replicas(1, 1))))
    await advance(300)
    await vi.waitFor(() => expect(screen.getByTestId('netbird-deployment-netbird-management').textContent).toContain('1/1available'))
    await advance(120_000)
    expect(reads.netbird).toBe(2)
  })

  it('a Hubble UI that becomes ready reads the Hubble tab once, and the row shows it', async () => {
    renderAt(`/app/${DEP}/networking/hubble`)
    await screen.findByTestId('hubble-deployment-hubble-ui')
    const es = await openStream()
    served.hubble = {
      ...(served.hubble as object),
      ui_ready: true,
      deployments: [
        { name: 'hubble-relay', namespace: 'kube-system', ready: 1, desired: 1, available: true },
        { name: 'hubble-ui', namespace: 'kube-system', ready: 1, desired: 1, available: true },
      ],
    }
    act(() => es.emit('message', event('deployment', 'MODIFIED', 'kube-system', 'hubble-ui', replicas(1, 1))))
    await advance(300)
    await vi.waitFor(() => expect(screen.getByTestId('hubble-deployment-hubble-ui').textContent).toContain('1/1available'))
    await advance(120_000)
    expect(reads.hubble).toBe(2)
  })
})

describe('CTL-374 — an Organization session', () => {
  it.each([
    ['policies', 'policies-tab'],
    ['clustermesh', 'clustermesh-tab'],
    ['netbird', 'netbird-tab'],
    ['hubble', 'hubble-tab'],
  ] as const)('the %s tab opens no state stream, reads every 60 seconds, and a remount reads it again', async (slug, testId) => {
    scope.orgScoped = true
    const path = `/app/${DEP}/networking/${slug}`
    const router = renderAt(path)
    await screen.findByTestId(testId)
    expect(reads[slug]).toBe(1)
    await advance(120_000)
    expect(reads[slug]).toBe(3)
    act(() => router.history.push('/elsewhere'))
    await screen.findByTestId('elsewhere')
    act(() => router.history.push(path))
    await vi.waitFor(() => expect(reads[slug]).toBe(4))
    expect(FakeEventSource.instances.filter((e) => e.url.includes('/k8s/stream'))).toHaveLength(0)
  })
})
