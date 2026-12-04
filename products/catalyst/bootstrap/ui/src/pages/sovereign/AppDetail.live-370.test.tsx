/**
 * AppDetail.live-370.test.tsx — CTL-370: the application detail page and its
 * tabs are pushed.
 *
 *   - The Overview (the detail, the status and the placement), the
 *     Endpoints, Logs, Resources and Settings tabs and the instances of a
 *     Blueprint read once and not again in two minutes while the state stream
 *     is open; each follows only the kinds its read depends on, and an event
 *     of another object reads nothing.
 *   - An event of an object a read depends on reads it once.
 *   - In an Organization session nothing opens the state stream (the API
 *     refuses it to that session; the hook decides it, not the page): each
 *     read happens every 60 seconds, and keeps the client's staleness, so a
 *     remount reads it again.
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
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'

const DEP = 'd0123456789abcde'

const scope = vi.hoisted(() => ({ orgScoped: false }))
const reads = vi.hoisted(() => ({ byKey: {} as Record<string, number> }))

vi.mock('@/shared/lib/useConsoleScope', () => ({
  useConsoleScope: () => ({ orgScoped: scope.orgScoped, org: scope.orgScoped ? 'acme' : null, loading: false }),
}))
vi.mock('./PortalShell', () => ({ PortalShell: ({ children }: { children: React.ReactNode }) => <div>{children}</div> }))
vi.mock('@/widgets/topology/PlacementEditor', () => ({ PlacementEditor: () => <div /> }))
vi.mock('@/shared/lib/oidc', () => ({ loadTokens: async () => ({ accessToken: 'tok' }) }))

/** What a read of the console's API returns, and under which key it is counted. */
function answer(url: string): { key: string; body: unknown } {
  const u = new URL(url, 'http://x')
  const p = u.pathname
  const ns = u.searchParams.get('namespace') ?? ''
  if (p.endsWith('/applications/blog/status')) return { key: `status:${ns}`, body: { name: 'blog', namespace: 'acme', phase: 'Ready', conditions: [] } }
  if (p.endsWith('/applications/blog/placement')) return { key: `placement:${ns}`, body: { targets: [], derivedFromRuntime: false } }
  if (p.endsWith('/applications/blog')) {
    return {
      key: 'detail',
      body: { name: 'blog', namespace: 'acme', uid: 'uid-blog', blueprint: 'bp-wordpress', targetNamespace: 'acme', phase: 'Ready', conditions: [] },
    }
  }
  if (p.endsWith('/catalog/wordpress/instances')) return { key: 'instances', body: { items: [{ id: 'uid-blog', name: 'blog', blueprint: 'wordpress', org: 'acme', topology: 'singleton', status: 'Ready', createdAt: '2026-12-01T00:00:00Z' }] } }
  if (p.endsWith('/apps/uid-blog/endpoints')) return { key: 'endpoints', body: { items: [] } }
  const list = p.match(/\/sovereigns\/[^/]+\/k8s\/([a-z]+)$/)
  if (list) {
    const items = list[1] === 'pod' ? [{ metadata: { name: 'blog-0', namespace: 'acme' }, spec: { containers: [{ name: 'app' }] } }] : []
    return { key: `list:${list[1]}`, body: { items } }
  }
  return { key: '', body: { events: [], state: undefined, done: false } }
}

vi.mock('@/shared/lib/authedFetch', () => ({
  authedFetch: async (input: RequestInfo | URL) => {
    const { key, body } = answer(typeof input === 'string' ? input : input.toString())
    if (key) reads.byKey[key] = (reads.byKey[key] ?? 0) + 1
    return new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } })
  },
}))

import { AppDetail } from './AppDetail'
import { EndpointsTab } from './AppDetail/EndpointsTab'
import { LogsTab } from './AppDetail/LogsTab'
import { ResourcesTab } from './AppDetail/ResourcesTab'
import { SettingsTab } from './AppDetail/SettingsTab'
import { InstancesSection } from './AppDetail/InstancesSection'

const count = (key: string) => reads.byKey[key] ?? 0

function ev(
  kind: string,
  type: 'ADDED' | 'MODIFIED' | 'DELETED',
  namespace: string,
  name: string,
  rest: { uid?: string; labels?: Record<string, string>; spec?: Record<string, unknown> } = {},
) {
  return {
    cluster: DEP,
    kind,
    type,
    object: { metadata: { name, namespace, uid: rest.uid ?? `uid-${name}`, labels: rest.labels ?? {} }, spec: rest.spec ?? {} },
    at: 'now',
  }
}

const INSTANCE = 'app.kubernetes.io/instance'

function renderAt(path: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const at = (p: string, component: () => React.ReactNode) => createRoute({ getParentRoute: () => root, path: p, component })
  const router = createRouter({
    routeTree: root.addChildren([
      at('/provision/$deploymentId/app/$componentId', () => <AppDetail disableStream />),
      at('/t/$deploymentId/endpoints', () => (
        <EndpointsTab applicationName="blog" sovereignId={DEP} appUID="uid-blog" externalURL="" sovereignFQDN={null} />
      )),
      at('/t/$deploymentId/logs', () => (
        <LogsTab applicationName="blog" sovereignId={DEP} namespace="acme" labelSelector={`${INSTANCE}=blog`} />
      )),
      at('/t/$deploymentId/resources', () => (
        <ResourcesTab applicationName="blog" sovereignId={DEP} namespace="acme" labelSelector={`${INSTANCE}=blog`} />
      )),
      at('/t/$deploymentId/settings', () => <SettingsTab sovereignId={DEP} applicationName="blog" namespace="acme" orgScoped={scope.orgScoped} />),
      at('/t/$deploymentId/instances', () => <InstancesSection blueprint="bp-wordpress" />),
      at('/elsewhere', () => <div data-testid="elsewhere" />),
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

class QuietWebSocket {
  static OPEN = 1
  static CLOSED = 3
  readyState = 0
  binaryType = ''
  onopen: (() => void) | null = null
  onmessage: ((ev: unknown) => void) | null = null
  onerror: (() => void) | null = null
  onclose: (() => void) | null = null
  close() {
    this.readyState = QuietWebSocket.CLOSED
  }
  send() {}
}

let undo: () => void

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  undo = FakeEventSource.install()
  reads.byKey = {}
  useWizardStore.setState({ ...INITIAL_WIZARD_STATE })
  vi.stubGlobal('WebSocket', QuietWebSocket)
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => new Response(JSON.stringify({ events: [], state: undefined, done: false }), { status: 200, headers: { 'Content-Type': 'application/json' } })),
  )
})

afterEach(() => {
  cleanup()
  scope.orgScoped = false
  resetLiveStreams()
  undo()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

const OVERVIEW = `/provision/${DEP}/app/blog`
const overviewReads = () => [count('detail'), count('status:acme'), count('placement:acme')]

interface Subject {
  name: string
  path: string
  /** The read counted, in a Sovereign session and in an Organization session. */
  key: string
  orgKey: string
  kinds: string[]
  other: ReturnType<typeof ev>
  own: ReturnType<typeof ev>
}

const tabs: Subject[] = [
  {
    name: 'the Endpoints tab',
    path: `/t/${DEP}/endpoints`,
    key: 'endpoints',
    orgKey: 'endpoints',
    kinds: ['application'],
    other: ev('application', 'MODIFIED', 'acme', 'shop'),
    own: ev('application', 'MODIFIED', 'acme', 'blog', { uid: 'uid-blog' }),
  },
  {
    name: 'the Logs tab',
    path: `/t/${DEP}/logs`,
    key: 'list:pod',
    orgKey: 'list:pod',
    kinds: ['pod'],
    other: ev('pod', 'ADDED', 'acme', 'shop-0', { labels: { [INSTANCE]: 'shop' } }),
    own: ev('pod', 'ADDED', 'acme', 'blog-1', { labels: { [INSTANCE]: 'blog' } }),
  },
  {
    name: 'the Resources tab',
    path: `/t/${DEP}/resources`,
    key: 'list:deployment',
    orgKey: 'list:deployment',
    kinds: ['configmap', 'deployment', 'ingress', 'persistentvolumeclaim', 'pod', 'secret', 'service'],
    other: ev('deployment', 'MODIFIED', 'acme', 'shop', { labels: { [INSTANCE]: 'shop' } }),
    own: ev('deployment', 'MODIFIED', 'acme', 'blog', { labels: { [INSTANCE]: 'blog' } }),
  },
  {
    name: 'the Settings tab',
    path: `/t/${DEP}/settings`,
    key: 'status:acme',
    orgKey: 'status:',
    kinds: ['application', 'helmrelease'],
    other: ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-shop', { spec: { releaseName: 'shop' } }),
    own: ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-blog', { spec: { releaseName: 'blog' } }),
  },
  {
    name: 'the instances of a Blueprint',
    path: `/t/${DEP}/instances`,
    key: 'instances',
    orgKey: 'instances',
    kinds: ['application', 'helmrelease'],
    other: ev('application', 'ADDED', 'acme', 'shop', { spec: { blueprintRef: { name: 'bp-ghost' } } }),
    own: ev('application', 'ADDED', 'acme', 'blog2', { spec: { blueprintRef: { name: 'bp-wordpress' } } }),
  },
]

describe('CTL-370 — the application detail page is pushed', () => {
  it('the Overview reads the detail, the status and the placement once, follows their kinds, and reads nothing in two minutes for other objects', async () => {
    renderAt(OVERVIEW)
    await vi.waitFor(() => expect(overviewReads()).toEqual([1, 1, 1]))
    const es = await openStream()
    expect(kindsOf(es)).toEqual(['application', 'continuum', 'helmrelease', 'httproute', 'pod'])
    act(() => {
      es.emit('message', ev('application', 'MODIFIED', 'acme', 'shop'))
      es.emit('message', ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-shop', { spec: { releaseName: 'shop' } }))
      es.emit('message', ev('continuum', 'MODIFIED', 'acme', 'dr-shop'))
      es.emit('message', ev('httproute', 'MODIFIED', 'shop', 'web'))
      es.emit('message', ev('pod', 'ADDED', 'data', 'db-0', { labels: { app: 'postgres' } }))
    })
    await advance(120_000)
    expect(overviewReads()).toEqual([1, 1, 1])
  })

  it('a change of the Application reads the detail and the status once, and a new Pod of the component reads the placement once', async () => {
    renderAt(OVERVIEW)
    await vi.waitFor(() => expect(overviewReads()).toEqual([1, 1, 1]))
    const es = await openStream()
    act(() => es.emit('message', ev('application', 'MODIFIED', 'acme', 'blog', { uid: 'uid-blog' })))
    await advance(300)
    await vi.waitFor(() => expect(overviewReads()).toEqual([2, 2, 1]))
    act(() => es.emit('message', ev('pod', 'ADDED', 'acme', 'blog-1', { labels: { [INSTANCE]: 'blog' } })))
    await advance(300)
    await vi.waitFor(() => expect(overviewReads()).toEqual([2, 2, 2]))
    await advance(120_000)
    expect(overviewReads()).toEqual([2, 2, 2])
  })

  it.each(tabs)('$name reads once, follows only its kinds, reads nothing in two minutes for another object and once for its own', async (s) => {
    renderAt(s.path)
    await vi.waitFor(() => expect(count(s.key)).toBe(1))
    const es = await openStream()
    expect(kindsOf(es)).toEqual(s.kinds)
    act(() => es.emit('message', s.other))
    await advance(120_000)
    expect(count(s.key)).toBe(1)
    act(() => es.emit('message', s.own))
    await advance(300)
    await vi.waitFor(() => expect(count(s.key)).toBe(2))
    await advance(120_000)
    expect(count(s.key)).toBe(2)
  })
})

describe('CTL-370 — an Organization session', () => {
  const subjects: Array<Pick<Subject, 'name' | 'path' | 'orgKey'>> = [
    { name: 'the Overview', path: OVERVIEW, orgKey: 'detail' },
    ...tabs,
  ]

  it.each(subjects)('$name opens no state stream, reads every 60 seconds, and a remount reads it again', async (s) => {
    scope.orgScoped = true
    const router = renderAt(s.path)
    await vi.waitFor(() => expect(count(s.orgKey)).toBe(1))
    await advance(120_000)
    expect(count(s.orgKey)).toBe(3)
    act(() => router.history.push('/elsewhere'))
    await screen.findByTestId('elsewhere')
    act(() => router.history.push(s.path))
    await vi.waitFor(() => expect(count(s.orgKey)).toBe(4))
    expect(FakeEventSource.instances.filter((e) => e.url.includes('/k8s/stream'))).toHaveLength(0)
  })
})
