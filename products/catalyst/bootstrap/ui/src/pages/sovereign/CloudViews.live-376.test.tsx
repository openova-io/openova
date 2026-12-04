/**
 * CloudViews.live-376.test.tsx — CTL-376: the reconciler graph of the
 * Architecture page, the controller log tail, the events of a resource and
 * the readiness chip are pushed.
 *
 *   - Each view reads once and not again in two minutes while the streams it
 *     depends on are open; it follows only the kinds its read depends on, and
 *     an event or a hint that cannot change what it shows reads nothing.
 *   - An event or a hint that changes what a view shows reads it once, and
 *     the change appears.
 *   - A view whose object the state stream does not carry, and the chip of a
 *     deployment that is provisioning, open no state stream: the hook reads
 *     them every 60 seconds.
 *   - In an Organization session no view opens a stream (the API refuses both
 *     to that session; the hook decides it, not the view): each reads every 60
 *     seconds, and keeps the client's staleness, so a remount reads it again.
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
  useParams,
} from '@tanstack/react-router'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'
import type { ReconciliationDAG, ReconciliationNode } from '@/lib/reconciliation.api'

const DEP = 'd0123456789abcde'

const scope = vi.hoisted(() => ({ orgScoped: false }))
vi.mock('@/shared/lib/useConsoleScope', () => ({
  useConsoleScope: () => ({ orgScoped: scope.orgScoped, org: scope.orgScoped ? 'acme' : null, loading: false }),
}))
vi.mock('./CloudPage', () => ({
  useCloud: () => ({ deploymentId: 'd0123456789abcde', data: null, isLoading: false, isError: false, refetch: () => {}, k8sSnapshot: null, k8sRevision: 0 }),
}))
vi.mock('@/widgets/architecture-graph', () => ({
  ArchitectureGraphPage: ({ reconcilers }: { reconcilers: ReconciliationNode[] | null }) => (
    <ul data-testid="reconcilers">
      {(reconcilers ?? []).map((n) => (
        <li key={n.id} data-testid={`node-${n.id}`}>
          {n.state}
        </li>
      ))}
    </ul>
  ),
}))

import { Architecture } from './Architecture'
import { ControllerLogsPane } from './cloud-list/ControllerLogsPane'
import { EventsPanel } from '@/widgets/cloud-list/EventsPanel'
import { ReadinessChip } from '@/components/ReadinessChip'

const dag = (blog: 'Reconciled' | 'Degraded'): ReconciliationDAG => ({
  nodes: [
    { id: 'kustomization/bootstrap-kit', label: 'bootstrap-kit', kind: 'Kustomization', state: 'Reconciled' },
    { id: 'application/acme/blog', label: 'blog', kind: 'Application', state: blog, message: blog === 'Reconciled' ? 'ready' : 'install failed' },
  ],
  reconciled: blog === 'Reconciled' ? 2 : 1,
  total: 2,
  watching: false,
  notYetTracked: [],
})

const ready = (status: string, message: string, reason = 'Reconciled') => ({ conditions: [{ type: 'Ready', status, reason, message }] })

const event = (kind: string, type: 'ADDED' | 'MODIFIED' | 'DELETED', namespace: string, name: string, rest: Record<string, unknown> = {}) => ({
  cluster: DEP,
  kind,
  type,
  object: { metadata: { name, namespace }, ...rest },
  at: 'now',
})

const hint = (kind: string, jobName: string) => ({ deploymentId: DEP, jobId: `${DEP}:${jobName}`, executionId: '', kind, seq: 1 })

type Reads = 'graph' | 'logs' | 'events' | 'chip'
const reads: Record<Reads, number> = { graph: 0, logs: 0, events: 0, chip: 0 }
let graph = dag('Reconciled')
let lines = ['reconciled apps']
let events = [{ uid: 'e1', type: 'Normal', reason: 'ScalingReplicaSet', note: 'scaled up', eventTime: '2026-12-01T00:00:00Z' }]
let chip: Record<string, unknown> = { status: 'ready' }
let undo: () => void

function installFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = typeof input === 'string' ? input : input.toString()
      const json = (b: unknown) => new Response(JSON.stringify(b), { status: 200, headers: { 'Content-Type': 'application/json' } })
      if (url.includes(`/deployments/${DEP}/reconciliation`)) {
        reads.graph += 1
        return json(graph)
      }
      if (url.includes(`/deployments/${DEP}/reconcilers/`)) {
        reads.logs += 1
        return json({ controller: 'kustomize-controller', object: 'apps', lines: lines.map((message, i) => ({ lineNumber: i + 1, message })), total: lines.length })
      }
      if (url.includes(`/sovereigns/${DEP}/k8s/events-for/deployment/shop/web`)) {
        reads.events += 1
        return json({ events, count: events.length })
      }
      if (url.endsWith(`/deployments/${DEP}`)) {
        reads.chip += 1
        return json(chip)
      }
      return new Response('{}', { status: 404 })
    }),
  )
}

function LogsRoute() {
  const { kind } = useParams({ strict: false }) as { kind: string }
  return <ControllerLogsPane deploymentId={DEP} wireKind={kind} ns="flux-system" name="apps" testId="controller-logs" />
}

function renderAt(path: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const router = createRouter({
    routeTree: root.addChildren([
      createRoute({ getParentRoute: () => root, path: '/arch', component: Architecture }),
      createRoute({ getParentRoute: () => root, path: '/logs/$kind', component: LogsRoute }),
      createRoute({
        getParentRoute: () => root,
        path: '/events',
        component: () => <EventsPanel allEvents={[]} ns="shop" name="web" kindCanonical="deployment" deploymentId={DEP} />,
      }),
      createRoute({ getParentRoute: () => root, path: '/chip', component: () => <ReadinessChip deploymentId={DEP} /> }),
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

const k8sStreams = () => FakeEventSource.instances.filter((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`))

/** The open stream whose URL holds `part`. */
async function openStream(part: string): Promise<FakeEventSource> {
  await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes(part))).toHaveLength(1))
  const es = FakeEventSource.live().find((e) => e.url.includes(part)) as FakeEventSource
  act(() => es.open())
  return es
}
const openK8s = () => openStream(`/sovereigns/${DEP}/k8s/stream`)
const openJobs = () => openStream(`/deployments/${DEP}/jobs/stream`)

const kindsOf = (es: FakeEventSource) => (new URL(es.url, 'http://x').searchParams.get('kinds') ?? '').split(',').sort()
const chipState = () => screen.getByTestId('readiness-chip').dataset.state

async function advance(ms: number): Promise<void> {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
  })
}

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  undo = FakeEventSource.install()
  Object.assign(reads, { graph: 0, logs: 0, events: 0, chip: 0 })
  graph = dag('Reconciled')
  lines = ['reconciled apps']
  events = [{ uid: 'e1', type: 'Normal', reason: 'ScalingReplicaSet', note: 'scaled up', eventTime: '2026-12-01T00:00:00Z' }]
  chip = { status: 'ready' }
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

describe('CTL-376 — the second-rank views are pushed', () => {
  it('the reconciler graph reads once, follows its kinds and the jobs, and reads again only for a reconciler that would show otherwise', async () => {
    renderAt('/arch')
    await vi.waitFor(() => expect(screen.getByTestId('node-application/acme/blog').textContent).toBe('Reconciled'))
    const k8s = await openK8s()
    const jobs = await openJobs()
    expect(kindsOf(k8s)).toEqual(['application', 'certificate', 'cnpgcluster', 'continuum', 'environment', 'externalsecret', 'helmrelease', 'organization'])
    act(() => {
      k8s.emit('message', event('application', 'MODIFIED', 'acme', 'blog', { status: { ...ready('True', 'ready'), lastReconciledAt: 't2' } }))
      jobs.emit('jobs', hint('job-upserted', 'install-keycloak'))
      jobs.emit('jobs', hint('log-appended', 'reconcile-bootstrap-kit'))
    })
    await advance(300)
    expect(reads.graph).toBe(1)
    graph = dag('Degraded')
    act(() => k8s.emit('message', event('application', 'MODIFIED', 'acme', 'blog', { status: ready('False', 'install failed', 'Stalled') })))
    await advance(300)
    await vi.waitFor(() => expect(screen.getByTestId('node-application/acme/blog').textContent).toBe('Degraded'))
    expect(reads.graph).toBe(2)
    act(() => jobs.emit('jobs', hint('job-upserted', 'reconcile-bootstrap-kit')))
    await advance(300)
    expect(reads.graph).toBe(3)
    await advance(120_000)
    expect(reads.graph).toBe(3)
  })

  it('the controller log tail follows the kind of its object, and reads again only for an event of that object', async () => {
    renderAt('/logs/Kustomization')
    await screen.findByText('reconciled apps')
    const es = await openK8s()
    expect(kindsOf(es)).toEqual(['kustomization'])
    act(() => es.emit('message', event('kustomization', 'MODIFIED', 'flux-system', 'infra')))
    await advance(300)
    expect(reads.logs).toBe(1)
    lines = ['reconciled apps', 'applied revision main@sha1:2']
    act(() => es.emit('message', event('kustomization', 'MODIFIED', 'flux-system', 'apps')))
    await advance(300)
    await screen.findByText('applied revision main@sha1:2')
    await advance(120_000)
    expect(reads.logs).toBe(2)
  })

  it('the controller log tail of a kind the state stream does not carry opens no stream and is read every 60 seconds', async () => {
    renderAt('/logs/HelmRepository')
    await vi.waitFor(() => expect(reads.logs).toBe(1))
    await advance(120_000)
    expect(reads.logs).toBe(3)
    expect(k8sStreams()).toHaveLength(0)
  })

  it('the events of a resource follow its kind, and are read again only for an event of that resource', async () => {
    renderAt('/events')
    await screen.findByTestId('events-panel-row-ScalingReplicaSet')
    const es = await openK8s()
    expect(kindsOf(es)).toEqual(['deployment'])
    act(() => es.emit('message', event('deployment', 'MODIFIED', 'shop', 'api')))
    await advance(300)
    expect(reads.events).toBe(1)
    events = [...events, { uid: 'e2', type: 'Warning', reason: 'FailedCreate', note: 'exceeded quota', eventTime: '2026-12-01T00:01:00Z' }]
    act(() => es.emit('message', event('deployment', 'MODIFIED', 'shop', 'web')))
    await advance(300)
    await screen.findByTestId('events-panel-row-FailedCreate')
    await advance(120_000)
    expect(reads.events).toBe(2)
  })

  it('the readiness chip of a ready Sovereign reads again on a job that changed and on a HelmRelease event, not on a log line, and once more after a census the server held', async () => {
    renderAt('/chip')
    await vi.waitFor(() => expect(chipState()).toBe('ready'))
    const k8s = await openK8s()
    const jobs = await openJobs()
    expect(kindsOf(k8s)).toEqual(['helmrelease'])
    act(() => jobs.emit('jobs', hint('log-appended', 'cutover-step-01')))
    await advance(300)
    expect(reads.chip).toBe(1)
    chip = { status: 'ready', operationInProgress: true }
    act(() => jobs.emit('jobs', hint('job-upserted', 'cutover-step-01')))
    await advance(300)
    await vi.waitFor(() => expect(chipState()).toBe('operation'))
    chip = { status: 'ready', secondaryDegraded: true }
    act(() => k8s.emit('message', event('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak', { status: ready('False', 'upgrade failed') })))
    await advance(300)
    await vi.waitFor(() => expect(chipState()).toBe('degraded'))
    await advance(120_000)
    expect(reads.chip).toBe(3)
    // The release recovers inside the server's 30-second census window: the
    // read its event starts gets the census of before, and the read after
    // the window the census listed after it.
    chip = { status: 'ready', secondaryDegraded: true, regionCensusSource: 'live-list' }
    act(() => k8s.emit('message', event('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak', { status: ready('True', 'upgrade succeeded') })))
    await advance(300)
    await vi.waitFor(() => expect(reads.chip).toBe(4))
    expect(chipState()).toBe('degraded')
    chip = { status: 'ready', regionCensusSource: 'live-list' }
    await advance(30_000)
    expect(reads.chip).toBe(4)
    await advance(1_500)
    await vi.waitFor(() => expect(chipState()).toBe('ready'))
    expect(reads.chip).toBe(5)
    await advance(120_000)
    expect(reads.chip).toBe(5)
  })

  it('the readiness chip of a provisioning deployment opens no state stream, is read every 60 seconds and on a job that changed, and follows the stream once ready', async () => {
    chip = { status: 'phase1-watching' }
    renderAt('/chip')
    await vi.waitFor(() => expect(chipState()).toBe('converging'))
    const jobs = await openJobs()
    await advance(120_000)
    expect(reads.chip).toBe(3)
    expect(k8sStreams()).toHaveLength(0)
    chip = { status: 'ready' }
    act(() => jobs.emit('jobs', hint('job-upserted', 'phase1-watch')))
    await advance(300)
    await vi.waitFor(() => expect(chipState()).toBe('ready'))
    expect(reads.chip).toBe(4)
    const k8s = await openK8s()
    expect(kindsOf(k8s)).toEqual(['helmrelease'])
    await advance(120_000)
    expect(reads.chip).toBe(4)
  })
})

describe('CTL-376 — an Organization session', () => {
  it.each([
    ['the reconciler graph', '/arch', 'graph'],
    ['the controller log tail', '/logs/Kustomization', 'logs'],
    ['the events of a resource', '/events', 'events'],
    ['the readiness chip', '/chip', 'chip'],
  ] as const)('%s opens no stream, reads every 60 seconds, and a remount reads it again', async (_view, path, key) => {
    scope.orgScoped = true
    const router = renderAt(path)
    await vi.waitFor(() => expect(reads[key]).toBe(1))
    await advance(120_000)
    expect(reads[key]).toBe(3)
    act(() => router.history.push('/elsewhere'))
    await screen.findByTestId('elsewhere')
    act(() => router.history.push(path))
    await vi.waitFor(() => expect(reads[key]).toBe(4))
    expect(FakeEventSource.instances).toHaveLength(0)
  })
})
