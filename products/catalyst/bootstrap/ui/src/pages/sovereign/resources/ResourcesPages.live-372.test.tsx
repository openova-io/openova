/**
 * ResourcesPages.live-372.test.tsx — CTL-372: the Resources pages are pushed.
 *
 *   - The kind list, the search and the Pod log page read once and not again
 *     in two minutes while the state stream is open; each follows only the
 *     kinds its read depends on.
 *   - A change of a shown object is taken from the stream with no read; a
 *     new object of the list, or a new match of the search, reads it once.
 *   - In an Organization session no page opens the state stream (the API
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
vi.mock('@/widgets/cloud-list/LogViewer', () => ({ LogViewer: () => <div data-testid="log-viewer" /> }))

import { ResourcesListPage } from './ResourcesListPage'
import { ResourcesSearchPage } from './ResourcesSearchPage'
import { PodLogsPage } from './PodLogsPage'

const DEP = 'd0123456789abcde'

const pod = (name: string, uid: string, phase = 'Running') => ({
  apiVersion: 'v1',
  kind: 'Pod',
  metadata: { name, namespace: 'shop', uid, creationTimestamp: '2026-12-01T00:00:00Z' },
  spec: { containers: [{ name: 'app' }] },
  status: { phase, containerStatuses: [{ ready: true, restartCount: 0 }] },
})

const podEvent = (type: 'ADDED' | 'MODIFIED' | 'DELETED', name: string, uid: string, phase = 'Running') => ({
  cluster: DEP,
  kind: 'pod',
  type,
  object: pod(name, uid, phase),
  at: 'now',
})

let pods = [pod('web-1', 'u1')]
let hits = [{ kind: 'pod', name: 'web-1', namespace: 'shop' }]
let searchURL = ''
const reads = { list: 0, search: 0, pod: 0 }
let undo: () => void

function installFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString()
      const json = (b: unknown) => new Response(JSON.stringify(b), { status: 200, headers: { 'Content-Type': 'application/json' } })
      if (url.includes(`/sovereigns/${DEP}/k8s/search?`)) {
        reads.search += 1
        searchURL = url
        return json({ items: hits, total: hits.length })
      }
      if (url.includes(`/sovereigns/${DEP}/k8s/pod/shop/web-1`)) {
        reads.pod += 1
        return json(pods[0])
      }
      if (url.includes(`/sovereigns/${DEP}/k8s/pod`)) {
        reads.list += 1
        return json({ kind: 'pod', cluster: DEP, items: pods })
      }
      return new Response('{}', { status: 404 })
    }),
  )
}

function renderAt(path: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const router = createRouter({
    routeTree: root.addChildren([
      createRoute({ getParentRoute: () => root, path: '/app/$deploymentId/resources/search', component: ResourcesSearchPage }),
      createRoute({ getParentRoute: () => root, path: '/app/$deploymentId/resources/$kind', component: ResourcesListPage }),
      createRoute({ getParentRoute: () => root, path: '/app/$deploymentId/resources/pods/$ns/$name/logs', component: PodLogsPage }),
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
  pods = [pod('web-1', 'u1')]
  hits = [{ kind: 'pod', name: 'web-1', namespace: 'shop' }]
  searchURL = ''
  Object.assign(reads, { list: 0, search: 0, pod: 0 })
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

describe('CTL-372 — the Resources pages are pushed', () => {
  it('the kind list reads once, follows its kind, and takes a change of a shown Pod with no read in two minutes', async () => {
    renderAt(`/app/${DEP}/resources/pods`)
    await screen.findByTestId('resources-table-row-shop-web-1')
    const es = await openStream()
    expect(kindsOf(es)).toEqual(['pod'])
    act(() => es.emit('message', podEvent('MODIFIED', 'web-1', 'u1', 'Failed')))
    await vi.waitFor(() => expect(screen.getByTestId('resources-table-row-shop-web-1').textContent).toContain('Failed'))
    await advance(120_000)
    expect(reads.list).toBe(1)
  })

  it('a new Pod on the stream reads the kind list once more and its row appears', async () => {
    renderAt(`/app/${DEP}/resources/pods`)
    await screen.findByTestId('resources-table-row-shop-web-1')
    const es = await openStream()
    pods = [pod('web-1', 'u1'), pod('web-2', 'u2')]
    act(() => es.emit('message', podEvent('ADDED', 'web-2', 'u2')))
    await advance(300)
    await screen.findByTestId('resources-table-row-shop-web-2')
    expect(reads.list).toBe(2)
  })

  it('the search asks for the six kinds it shows, follows them, and reads again only for a matching name that appears', async () => {
    renderAt(`/app/${DEP}/resources/search?q=web`)
    await screen.findByTestId('resources-search-hit-pod-shop-web-1')
    expect(new URL(searchURL, 'http://x').searchParams.get('kinds')).toBe('pod,deployment,service,configmap,secret,ingress')
    const es = await openStream()
    expect(kindsOf(es)).toEqual(['configmap', 'deployment', 'ingress', 'pod', 'secret', 'service'])
    act(() => {
      es.emit('message', podEvent('MODIFIED', 'web-1', 'u1', 'Failed'))
      es.emit('message', podEvent('ADDED', 'db-0', 'u9'))
    })
    await advance(300)
    expect(reads.search).toBe(1)
    hits = [...hits, { kind: 'pod', name: 'web-2', namespace: 'shop' }]
    act(() => es.emit('message', podEvent('ADDED', 'web-2', 'u2')))
    await advance(300)
    await screen.findByTestId('resources-search-hit-pod-shop-web-2')
    await advance(120_000)
    expect(reads.search).toBe(2)
  })

  it('the Pod log page takes a change of its Pod from the stream with no read in two minutes', async () => {
    renderAt(`/app/${DEP}/resources/pods/shop/web-1/logs`)
    await vi.waitFor(() => expect(screen.getByTestId('pod-logs-page').textContent).toContain('Status Running'))
    const es = await openStream()
    expect(kindsOf(es)).toEqual(['pod'])
    act(() => es.emit('message', podEvent('MODIFIED', 'web-1', 'u1', 'Succeeded')))
    await vi.waitFor(() => expect(screen.getByTestId('pod-logs-page').textContent).toContain('Status Succeeded'))
    await advance(120_000)
    expect(reads.pod).toBe(1)
  })
})

describe('CTL-372 — an Organization session', () => {
  it.each([
    ['the kind list', `/app/${DEP}/resources/pods`, 'list'],
    ['the search', `/app/${DEP}/resources/search?q=web`, 'search'],
    ['the Pod log page', `/app/${DEP}/resources/pods/shop/web-1/logs`, 'pod'],
  ] as const)('%s opens no state stream, reads every 60 seconds, and a remount reads it again', async (_page, path, key) => {
    scope.orgScoped = true
    const router = renderAt(path)
    await vi.waitFor(() => expect(reads[key]).toBe(1))
    await advance(120_000)
    expect(reads[key]).toBe(3)
    act(() => router.history.push('/elsewhere'))
    await screen.findByTestId('elsewhere')
    act(() => router.history.push(path))
    await vi.waitFor(() => expect(reads[key]).toBe(4))
    expect(FakeEventSource.instances.filter((e) => e.url.includes('/k8s/stream'))).toHaveLength(0)
  })
})
