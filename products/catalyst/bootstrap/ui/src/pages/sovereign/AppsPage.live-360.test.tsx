/**
 * AppsPage.live-360.test.tsx — CTL-360: the Applications grid is pushed.
 *
 *   - With the state stream open, the page reads /api/v1/sovereign/apps once
 *     and never again on a clock (the 5-second poll is gone).
 *   - An Application event on the stream reads it once more, 250 ms later.
 *   - A change this session committed (202) shows as a card with the chip
 *     "Committed" until its object arrives on the stream or a read of the
 *     estate holds it; once retired, a deleted Application does not come
 *     back as Committed (also in an Organization session, which has no
 *     stream, and when the grid was not mounted).
 *   - An Organization whose intent Kustomization reports Ready=False raises
 *     "Git apply failed" with the Kustomization's message; leaving the page
 *     dismisses it.
 *   - An Organization session shows its committed rows and opens no state
 *     stream (the API refuses that stream to it), on the Applications grid,
 *     the Catalog and the application console route alike.
 *   - The event of a Kustomization that is not an intent one never reads the
 *     intent list again, also while its read failed.
 *   - The 202 answer of the two Application routes, read by the API
 *     functions themselves, records the row with the request's Application,
 *     Blueprint and Environment, and the grid shows it as Committed.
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
import { NotificationProvider, useNotifications } from '@/shared/ui/notifications'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'
import { pendingApplications, recordCommitted, resetPending } from '@/lib/liveApps'

vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'hw293.omantel.biz' },
  detectMode: () => ({ mode: 'sovereign', sovereignFQDN: 'hw293.omantel.biz' }),
}))
const scope = vi.hoisted(() => ({ orgScoped: false }))
vi.mock('@/shared/lib/useConsoleScope', () => ({
  useConsoleScope: () => ({ orgScoped: scope.orgScoped, org: scope.orgScoped ? 'acme' : null, loading: false }),
}))
vi.mock('@/lib/catalog.api', () => ({ getLaunchURL: vi.fn() }))

import { AppsPage } from './AppsPage'
import { CatalogPage } from './CatalogPage'
import { AppConsoleRoute } from './AppConsoleRoute'

const DEP = '0123456789abcdef'

const row = (id: string, status = 'installed') => ({
  id,
  slug: 'wordpress',
  blueprint: 'bp-wordpress',
  status,
  instance: true,
  environment: 'prod',
  topology: 'singleton',
  bootstrapKit: false,
  org: 'acme',
  objectStatus: { state: 'Ready', reason: 'Reconciled' },
})

let apps: unknown[] = [row('shop')]
let appsReads = 0
let orgReads = 0
let ksReads = 0
let ksStatus = 200
let undo: () => void

const intentKs = {
  metadata: { name: 'catalyst-tenant-acme-intent', namespace: 'flux-system', labels: { 'catalyst.openova.io/component': 'per-org-intent-reconciler' } },
  status: { lastAttemptedRevision: 'main@sha1:0f3c', conditions: [{ type: 'Ready', status: 'False', message: 'kustomize build failed: blog.yaml' }] },
}

/** The 202 answer of an intent route: the change writes the Application and its Kustomization. */
const committed = {
  changeId: 'chg-7',
  commit: '0f3c9a1',
  state: 'committed',
  repo: 'acme/intent',
  targets: [
    { kind: 'Kustomization', namespace: 'flux-system', name: 'blog', op: 'upsert' },
    { kind: 'Application', namespace: 'acme', name: 'blog', op: 'upsert' },
  ],
}

function installFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString()
      const json = (b: unknown) => new Response(JSON.stringify(b), { status: 200, headers: { 'Content-Type': 'application/json' } })
      if (init?.method === 'POST' && (url.endsWith(`/v1/sovereigns/${DEP}/applications`) || url.endsWith('/catalyst/v1/apps/instances'))) {
        return new Response(JSON.stringify(committed), { status: 202, headers: { 'Content-Type': 'application/json' } })
      }
      if (url.includes('/v1/sovereign/self')) return json({ deploymentId: DEP, sovereignFQDN: 'hw293.omantel.biz' })
      if (url.includes('/v1/sovereign/apps')) {
        appsReads += 1
        return json({ apps })
      }
      if (url.includes('/v1/org/applications')) {
        orgReads += 1
        return json({ apps })
      }
      if (url.includes(`/v1/sovereigns/${DEP}/k8s/kustomization`)) {
        ksReads += 1
        if (ksStatus !== 200) return new Response('{}', { status: ksStatus })
        return json({ kind: 'kustomization', items: [intentKs] })
      }
      return new Response('{}', { status: 404 })
    }),
  )
}

function Tray() {
  const { items } = useNotifications()
  return (
    <ul data-testid="tray">
      {items.map((n) => (
        <li key={n.id} data-testid={`note-${n.id}`}>
          {n.title} | {n.body} | {n.raw}
        </li>
      ))}
    </ul>
  )
}

function renderApps(path = '/apps') {
  const rootRoute = createRootRoute({
    component: () => (
      <NotificationProvider>
        <Outlet />
        <Tray />
      </NotificationProvider>
    ),
  })
  const appsRoute = createRoute({ getParentRoute: () => rootRoute, path: '/apps', component: () => <AppsPage disableStream /> })
  const catalogRoute = createRoute({ getParentRoute: () => rootRoute, path: '/catalog', component: () => <CatalogPage /> })
  const consoleRoute = createRoute({ getParentRoute: () => rootRoute, path: '/apps/$appId/dashboard', component: () => <AppConsoleRoute /> })
  const catchAll = createRoute({ getParentRoute: () => rootRoute, path: '/$', component: () => <div /> })
  const router = createRouter({
    routeTree: rootRoute.addChildren([appsRoute, catalogRoute, consoleRoute, catchAll]),
    history: createMemoryHistory({ initialEntries: [path] }),
  })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const view = render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router as never} />
    </QueryClientProvider>,
  )
  return Object.assign(view, { router })
}

/** The open Kubernetes state stream of the Sovereign. */
async function openStream(): Promise<FakeEventSource> {
  await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`))).toHaveLength(1))
  const es = FakeEventSource.live().find((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`)) as FakeEventSource
  act(() => es.open())
  return es
}

async function advance(ms: number): Promise<void> {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
  })
}

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  undo = FakeEventSource.install()
  apps = [row('shop')]
  appsReads = 0
  orgReads = 0
  ksReads = 0
  ksStatus = 200
  installFetch()
})

afterEach(() => {
  cleanup()
  scope.orgScoped = false
  resetLiveStreams()
  resetPending()
  undo()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('CTL-360 — the Applications grid is pushed', () => {
  it('reads /api/v1/sovereign/apps once and not again in two minutes while the stream is open', async () => {
    renderApps()
    await screen.findByTestId('sov-app-card-shop')
    const es = await openStream()
    const kinds = new URL(es.url, 'http://x').searchParams.get('kinds')?.split(',') ?? []
    expect(kinds).toEqual(expect.arrayContaining(['application', 'helmrelease', 'httproute', 'kustomization']))
    const after = appsReads
    expect(after).toBe(1)
    await advance(120_000)
    expect(appsReads).toBe(1)
  })

  it('an Application event reads the estate once more and the new card appears', async () => {
    renderApps()
    await screen.findByTestId('sov-app-card-shop')
    const es = await openStream()
    apps = [row('shop'), row('blog')]
    act(() => es.emit('message', { cluster: DEP, kind: 'application', type: 'ADDED', object: { metadata: { name: 'blog', namespace: 'acme' } }, at: 'now' }))
    await advance(300)
    await screen.findByTestId('sov-app-card-blog')
    expect(appsReads).toBe(2)
  })

  it('a committed change shows its card with the chip Committed until the object arrives on the stream', async () => {
    renderApps()
    await screen.findByTestId('sov-app-card-shop')
    const es = await openStream()
    act(() =>
      recordCommitted(
        { changeId: 'chg-9', state: 'committed', targets: [{ kind: 'Application', namespace: 'acme', name: 'blog', op: 'upsert' }] },
        { name: 'blog', blueprint: 'bp-wordpress', environment: 'prod' },
      ),
    )
    expect((await screen.findByTestId('app-card-status-blog')).textContent).toBe('Committed')
    apps = [row('shop'), row('blog', 'installing')]
    act(() => es.emit('message', { cluster: DEP, kind: 'application', type: 'ADDED', object: { metadata: { name: 'blog', namespace: 'acme' } }, at: 'now' }))
    await advance(300)
    await vi.waitFor(() => expect(screen.getByTestId('app-card-status-blog').textContent).toBe('Ready'))
  })

  it('the estate read retires a committed row, so its deleted Application does not come back as Committed when the grid was not mounted', async () => {
    const { router } = renderApps('/catalog')
    const es = await openStream()
    act(() =>
      recordCommitted(
        { changeId: 'chg-9', state: 'committed', targets: [{ kind: 'Application', namespace: 'acme', name: 'blog', op: 'upsert' }] },
        { name: 'blog', blueprint: 'bp-wordpress', environment: 'prod' },
      ),
    )
    apps = [row('shop'), row('blog', 'installing')]
    act(() => es.emit('message', { cluster: DEP, kind: 'application', type: 'ADDED', object: { metadata: { name: 'blog', namespace: 'acme' } }, at: 'now' }))
    await advance(300)
    await vi.waitFor(() => expect(pendingApplications()).toEqual([]))
    apps = [row('shop')]
    act(() => es.emit('message', { cluster: DEP, kind: 'application', type: 'DELETED', object: { metadata: { name: 'blog', namespace: 'acme' } }, at: 'now' }))
    await advance(300)
    await vi.waitFor(() => expect(appsReads).toBe(3))
    act(() => router.history.push('/apps'))
    await screen.findByTestId('sov-app-card-shop')
    expect(screen.queryByTestId('sov-app-card-blog')).toBeNull()
  })

  it('an intent Kustomization with Ready=False raises Git apply failed with its message and revision', async () => {
    renderApps()
    const note = await screen.findByTestId('note-git-apply-failed:acme')
    expect(note.textContent).toBe('Git apply failed | Organization acme: kustomize build failed: blog.yaml | revision main@sha1:0f3c')
  })

  it('leaving the page dismisses the Git apply failed it raised, which nothing else would clear after a recovery', async () => {
    const { router } = renderApps()
    await screen.findByTestId('note-git-apply-failed:acme')
    act(() => router.history.push('/elsewhere'))
    await vi.waitFor(() => expect(screen.queryByTestId('note-git-apply-failed:acme')).toBeNull())
    expect(screen.getByTestId('tray')).toBeTruthy()
  })
})

describe('CTL-360 — an Organization session', () => {
  it('shows its committed change with the chip Committed and opens no state stream', async () => {
    scope.orgScoped = true
    act(() =>
      recordCommitted(
        { changeId: 'chg-9', state: 'committed', targets: [{ kind: 'Application', namespace: 'acme', name: 'blog', op: 'upsert' }] },
        { name: 'blog', blueprint: 'bp-wordpress', environment: 'prod' },
      ),
    )
    renderApps()
    await screen.findByTestId('sov-app-card-shop')
    expect((await screen.findByTestId('app-card-status-blog')).textContent).toBe('Committed')
    await advance(120_000)
    // OrgScopeGuard refuses the Sovereign's state stream to an Org session:
    // a pending row must not open it (a 403 loop on the stream's back-off).
    expect(FakeEventSource.instances.filter((e) => e.url.includes('/k8s/stream'))).toHaveLength(0)
    expect(orgReads).toBeGreaterThan(0)
    expect(appsReads).toBe(0)
  })

  it('its estate read retires a committed row, so the deleted Application does not come back as Committed', async () => {
    scope.orgScoped = true
    act(() =>
      recordCommitted(
        { changeId: 'chg-9', state: 'committed', targets: [{ kind: 'Application', namespace: 'acme', name: 'blog', op: 'upsert' }] },
        { name: 'blog', blueprint: 'bp-wordpress', environment: 'prod' },
      ),
    )
    renderApps()
    expect((await screen.findByTestId('app-card-status-blog')).textContent).toBe('Committed')
    apps = [row('shop'), row('blog', 'installing')]
    await advance(60_000)
    await vi.waitFor(() => expect(screen.getByTestId('app-card-status-blog').textContent).toBe('Ready'))
    expect(pendingApplications()).toEqual([])
    apps = [row('shop')]
    await advance(60_000)
    await vi.waitFor(() => expect(screen.queryByTestId('sov-app-card-blog')).toBeNull())
  })

  it.each([
    ['the Catalog', '/catalog'],
    ['the application console route', '/apps/bp-agenity/dashboard'],
  ])('%s reads the estate and opens no state stream', async (_page, path) => {
    scope.orgScoped = true
    renderApps(path)
    await vi.waitFor(() => expect(appsReads).toBeGreaterThan(0))
    await advance(120_000)
    expect(FakeEventSource.instances.filter((e) => e.url.includes('/k8s/stream'))).toHaveLength(0)
  })
})

describe('CTL-360 — the Catalog and the application console route of a sovereign-admin session', () => {
  it.each([
    ['the Catalog', '/catalog'],
    ['the application console route', '/apps/bp-agenity/dashboard'],
  ])('%s reads the estate once and keeps it by the state stream', async (_page, path) => {
    renderApps(path)
    const es = await openStream()
    expect(new URL(es.url, 'http://x').searchParams.get('kinds')?.split(',')).toEqual(expect.arrayContaining(['application', 'helmrelease', 'httproute']))
    await advance(120_000)
    expect(appsReads).toBe(1)
  })
})

describe('CTL-360 — the events of other Kustomizations', () => {
  const ks = (name: string, component = 'per-org-intent-reconciler') => ({
    cluster: DEP,
    kind: 'kustomization',
    type: 'MODIFIED',
    object: {
      metadata: { name, namespace: 'flux-system', labels: { 'catalyst.openova.io/component': component } },
      status: { conditions: [{ type: 'Ready', status: 'True', message: 'Applied' }] },
    },
    at: 'now',
  })

  it('the event of another Kustomization does not read a list that failed; an intent one does', async () => {
    ksStatus = 403
    renderApps()
    await screen.findByTestId('sov-app-card-shop')
    const es = await openStream()
    await vi.waitFor(() => expect(ksReads).toBe(1))
    act(() => es.emit('message', ks('apps', 'tenant-apps')))
    await advance(300)
    expect(ksReads).toBe(1)
    act(() => es.emit('message', ks('catalyst-tenant-beta-intent')))
    await advance(300)
    expect(ksReads).toBe(2)
  })
})

describe('CTL-360 — the 202 answer of an Application route', () => {
  /** The row the 202 must record: the change's Application, with the request's Blueprint and Environment. */
  const blog = { name: 'blog', namespace: 'acme', blueprint: 'bp-wordpress', environment: 'acme-prod', changeId: 'chg-7' }

  it('installApplication records the Application, Blueprint and Environment it asked for and the grid shows it as Committed', async () => {
    const api = await vi.importActual<typeof import('@/lib/catalog.api')>('@/lib/catalog.api')
    const res = await api.installApplication(DEP, {
      blueprintRef: { name: 'bp-wordpress', version: '1.4.0' },
      name: 'blog',
      organizationRef: 'acme',
      environmentRef: 'acme-prod',
      placement: { mode: 'singleton', regions: ['fsn1'] },
    })
    expect(res).toEqual({ name: 'blog', namespace: 'acme', changeId: 'chg-7', state: 'committed' })
    expect(pendingApplications()).toEqual([blog])
    renderApps()
    await screen.findByTestId('sov-app-card-shop')
    expect((await screen.findByTestId('app-card-status-blog')).textContent).toBe('Committed')
  })

  it('createApplicationInstance records the same row and the Organization grid shows it as Committed', async () => {
    scope.orgScoped = true
    const api = await vi.importActual<typeof import('@/lib/catalog.api')>('@/lib/catalog.api')
    const res = await api.createApplicationInstance({ blueprint: 'bp-wordpress', org: 'acme', environment: 'acme-prod', name: 'blog' })
    expect(res).toEqual(committed)
    expect(pendingApplications()).toEqual([blog])
    renderApps()
    await screen.findByTestId('sov-app-card-shop')
    expect((await screen.findByTestId('app-card-status-blog')).textContent).toBe('Committed')
  })
})
