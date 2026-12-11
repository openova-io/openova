/**
 * ops.test.tsx — the route group /ops (AIP-228) on a stubbed catalyst-api:
 * the incident list narrowed by state, an incident with its timeline and its
 * signals, each action a person takes on it (acknowledge, set the severity,
 * merge, detach, resolve) with its refusal in place, a second person who acted
 * first, a viewer who reads and does not act, a merged and a resolved incident
 * that take no action, the judgements narrowed by outcome and judge, a failed
 * read that says so without the raw reply and reads again, and a hint of the
 * operations stream that reads the incident again. The replies are the
 * routes' own (ops-records internal/api, catalyst-api internal/opsproxy).
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider, onlineManager } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'
import { IncidentListPage } from './IncidentListPage'
import { IncidentRoute } from './IncidentPage'
import { JudgementsPage } from './JudgementsPage'
import {
  NO_NETWORK,
  READ_ONLY,
  SIGNED_OUT,
  STORE_FAILED,
  refusalSentence,
  useIncidentAction,
  type Incident,
  type IncidentDetail,
  type Judgement,
} from './ops.api'

const who = vi.hoisted(() => ({ tier: 'operator', loading: false }))
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))
vi.mock('@/shared/lib/useSession', () => ({
  useSession: () => ({ signedIn: true, email: 'ana@example.org', sub: 's', tier: who.tier, roles: [], loading: who.loading, refetch: () => {}, signOut: async () => {} }),
}))
vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'x.example' },
  detectMode: async () => ({ mode: 'sovereign', sovereignFQDN: 'x.example' }),
}))

function incident(over: Partial<Incident>): Incident {
  return {
    id: 'inc-1',
    organization: 'acme',
    title: 'Checkout answers 503',
    severity: 3,
    severitySetBy: 'rules',
    state: 'open',
    openedBy: 'rules',
    openedAt: '2026-12-09T10:00:00Z',
    ...over,
  }
}

function detail(over: Partial<IncidentDetail>): IncidentDetail {
  return {
    ...incident({}),
    events: [
      { id: 1, at: '2026-12-09T10:00:00Z', actorKind: 'rules', actor: 'rules', kind: 'opened', data: { rule: 'ready-down' } },
      { id: 2, at: '2026-12-09T10:05:00Z', actorKind: 'judge', actor: 'correlator', kind: 'severity', data: { from: 3, to: 2 } },
    ],
    signals: [
      {
        id: 'sig-1',
        organization: 'acme',
        source: 'k8s',
        kind: 'ready',
        entity: 'deployment/checkout',
        cluster: 'region-a',
        severityFloor: 3,
        title: 'checkout not ready',
        state: 'attached',
        firstSeen: '2026-12-09T09:59:00Z',
        lastSeen: '2026-12-09T10:04:00Z',
        incidentId: 'inc-1',
      },
    ],
    ...over,
  }
}

function judgement(over: Partial<Judgement>): Judgement {
  return {
    id: 'j-1',
    organization: 'acme',
    judge: 'correlator',
    subjectKind: 'signal_group',
    subjectId: 'g-1',
    outcome: 'applied',
    askedAt: '2026-12-09T10:00:00Z',
    deadlineAt: '2026-12-09T10:01:00Z',
    answeredAt: '2026-12-09T10:00:20Z',
    ...over,
  }
}

interface Reply {
  status: number
  body: unknown
  // A reply in plain text instead of JSON.
  text?: string
}
type Routes = Record<string, Reply | ((body: unknown) => Reply | Promise<Reply>)>
let routes: Routes
let calls: { method: string; path: string; search: URLSearchParams; body: unknown }[]

function install() {
  calls = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://h')
      const method = (init?.method ?? 'GET').toUpperCase()
      const path = url.pathname.replace(/^.*\/v1\/ops/, '')
      const body = init?.body ? JSON.parse(String(init.body)) : undefined
      calls.push({ method, path, search: url.searchParams, body })
      const r = routes[`${method} ${path}`]
      const reply = typeof r === 'function' ? await r(body) : (r ??{ status: 404, body: { error: 'not_found', detail: `no route ${method} ${path}` } })
      return reply.text !== undefined
        ? new Response(reply.text, { status: reply.status, headers: { 'Content-Type': 'text/plain' } })
        : new Response(JSON.stringify(reply.body), { status: reply.status, headers: { 'Content-Type': 'application/json' } })
    }),
  )
}

const ok = (body: unknown): Reply => ({ status: 200, body })
const refused = (status: number, error: string, detail: string): Reply => ({ status, body: { error, detail } })

let undoES: () => void
beforeEach(() => {
  who.tier = 'operator'
  who.loading = false
  routes = {
    'GET /incidents': ok({ items: [incident({}), incident({ id: 'inc-2', title: 'Disk 91 % full', severity: 2 })] }),
    'GET /incidents/inc-1': ok(detail({})),
    'GET /judgements': ok({ items: [judgement({}), judgement({ id: 'j-2', judge: 'triage', outcome: 'undecided', answeredAt: undefined })] }),
  }
  install()
  undoES = FakeEventSource.install()
})
afterEach(() => {
  cleanup()
  onlineManager.setOnline(true)
  resetLiveStreams()
  undoES()
  vi.unstubAllGlobals()
})

// The client of the tests does not retry; the test of retry passes the app's own (one retry).
function renderAt(entry: string, qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })) {
  const root = createRootRoute({ component: () => <Outlet /> })
  // As the app's router: the route renders IncidentRoute, one page per id.
  const one = createRoute({
    getParentRoute: () => root,
    path: '/ops/incidents/$id',
    component: () => <IncidentRoute id={(one.useParams() as { id: string }).id} />,
  })
  const children = [
    createRoute({ getParentRoute: () => root, path: '/ops', component: IncidentListPage }),
    one,
    createRoute({ getParentRoute: () => root, path: '/ops/judgements', component: JudgementsPage }),
  ]
  const router = createRouter({ routeTree: root.addChildren(children), history: createMemoryHistory({ initialEntries: [entry] }) })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return router
}

const writes = () => calls.filter((c) => c.method !== 'GET')
const reads = (path: string) => calls.filter((c) => c.method === 'GET' && c.path === path)
const optionsOf = (testid: string) =>
  within(screen.getByTestId(testid))
    .getAllByRole('option')
    .map((o) => o.textContent)

describe('the incident list /ops', () => {
  it('reads the open incidents first, opens one from its row, and moves between the tabs', async () => {
    const router = renderAt('/ops')
    expect((await screen.findByTestId('ops-tab-incidents')).getAttribute('aria-selected')).toBe('true')
    const row = await screen.findByTestId('ops-incident-row-inc-2')
    expect(row.textContent).toContain('S2')
    expect(row.textContent).toContain('Disk 91 % full')
    expect(row.textContent).toContain('2026-12-09 10:00 UTC')
    expect(reads('/incidents')[0].search.get('state')).toBe('open')
    expect(reads('/incidents')[0].search.get('limit')).toBe('200')
    fireEvent.click(screen.getByTestId('ops-incident-link-inc-1'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/ops/incidents/inc-1'))
    await screen.findByTestId('ops-incident')
    fireEvent.click(screen.getByTestId('ops-tab-judgements'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/ops/judgements'))
    expect((await screen.findByTestId('ops-tab-judgements')).getAttribute('aria-selected')).toBe('true')
  })

  it('narrows by state: a state with no incident says so, and every state sends no state', async () => {
    routes['GET /incidents'] = () => (calls.at(-1)?.search.get('state') === 'open' ? ok({ items: [incident({})] }) : ok({ items: [] }))
    renderAt('/ops')
    await screen.findByTestId('ops-incident-row-inc-1')
    expect(optionsOf('ops-incidents-state')).toEqual(['Open', 'Mitigated', 'Resolved', 'Every state'])
    fireEvent.change(screen.getByTestId('ops-incidents-state'), { target: { value: 'resolved' } })
    expect((await screen.findByTestId('ops-incidents-empty')).textContent).toBe('There is no resolved incident.')
    expect(screen.queryByTestId('ops-incident-row-inc-1')).toBeNull()
    fireEvent.change(screen.getByTestId('ops-incidents-state'), { target: { value: '' } })
    expect((await screen.findByTestId('ops-incidents-empty')).textContent).toBe('There is no incident.')
    expect(reads('/incidents').at(-1)?.search.has('state')).toBe(false)
  })

  it('a failed read says why without the raw reply, Read again reads it, a later failed read keeps the rows and says so, and an answer without a list is no empty list', async () => {
    routes['GET /incidents'] = refused(502, 'ops-records-unavailable', 'dial tcp 10.0.0.9:8081: connection refused')
    renderAt('/ops')
    const failed = await screen.findByTestId('ops-error')
    expect(failed.textContent).toContain('The incidents could not be read: The operations records service cannot be reached.')
    expect(failed.textContent).not.toContain('10.0.0.9')
    expect(screen.queryByTestId('ops-incidents-empty')).toBeNull()
    routes['GET /incidents'] = ok({ items: [incident({})] })
    fireEvent.click(screen.getByTestId('ops-error-retry'))
    await screen.findByTestId('ops-incident-row-inc-1')
    expect(screen.queryByTestId('ops-error')).toBeNull()
    // A hint reads the list again and that read fails: the rows stay, marked as possibly out of date.
    const es = FakeEventSource.live().find((e) => e.url.includes('/v1/ops/stream'))
    expect(es).toBeTruthy()
    es!.open()
    routes['GET /incidents'] = refused(502, 'ops-records-unavailable', 'dial tcp 10.0.0.9:8081: connection refused')
    es!.emit('incident', { organization: 'acme', incidentId: 'inc-1', kind: 'acknowledge' })
    expect((await screen.findByTestId('ops-incidents-stale')).textContent).toBe('The list could not be read again and may be out of date.')
    expect(screen.getByTestId('ops-incident-row-inc-1')).toBeTruthy()
    expect(screen.queryByTestId('ops-error')).toBeNull()
    cleanup()
    routes['GET /incidents'] = ok({ items: null })
    renderAt('/ops')
    expect((await screen.findByTestId('ops-error')).textContent).toContain('The incidents could not be read: The server answered without a list.')
    expect(screen.queryByTestId('ops-incidents-empty')).toBeNull()
  })

  it('a read the network holds back waits for it and never says there is none; online again, it reads', async () => {
    onlineManager.setOnline(false)
    renderAt('/ops')
    expect((await screen.findByTestId('ops-waiting')).textContent).toBe('Waiting for the network to read the incidents.')
    expect(screen.queryByTestId('ops-incidents-empty')).toBeNull()
    expect(document.body.textContent).not.toContain('There is no')
    expect(reads('/incidents')).toHaveLength(0)
    act(() => onlineManager.setOnline(true))
    await screen.findByTestId('ops-incident-row-inc-1')
    expect(screen.queryByTestId('ops-waiting')).toBeNull()
  })

  it('a fetch the browser cannot send says so in a fixed sentence, never as an empty list', async () => {
    routes['GET /incidents'] = () => {
      throw new TypeError('Failed to fetch')
    }
    renderAt('/ops')
    const failed = await screen.findByTestId('ops-error')
    expect(failed.textContent).toContain(`The incidents could not be read: ${NO_NETWORK}`)
    expect(failed.textContent).not.toContain('Failed to fetch')
    expect(screen.queryByTestId('ops-incidents-empty')).toBeNull()
  })

  it('a full list says it shows only the newest incidents', async () => {
    routes['GET /incidents'] = ok({ items: Array.from({ length: 200 }, (_, i) => incident({ id: `inc-${i}` })) })
    renderAt('/ops')
    expect((await screen.findByTestId('ops-incidents-bound')).textContent).toBe('Showing the newest 200 incidents; an older one is not listed.')
    cleanup()
    routes['GET /incidents'] = ok({ items: Array.from({ length: 199 }, (_, i) => incident({ id: `inc-${i}` })) })
    renderAt('/ops')
    await screen.findByTestId('ops-incident-row-inc-198')
    expect(screen.queryByTestId('ops-incidents-bound')).toBeNull()
  })

  it('a refused read is not tried again behind the page, even with the app client that retries once', async () => {
    const appClient = () => new QueryClient({ defaultOptions: { queries: { retry: 1, retryDelay: 0, gcTime: 0 } } })
    routes['GET /incidents'] = refused(502, 'ops-records-unavailable', 'x')
    routes['GET /incidents/inc-1'] = refused(502, 'ops-records-unavailable', 'x')
    routes['GET /judgements'] = refused(502, 'ops-records-unavailable', 'x')
    for (const [entry, path] of [
      ['/ops', '/incidents'],
      ['/ops/incidents/inc-1', '/incidents/inc-1'],
      ['/ops/judgements', '/judgements'],
    ]) {
      renderAt(entry, appClient())
      await screen.findByTestId('ops-error')
      await new Promise((r) => setTimeout(r, 50))
      expect(reads(path)).toHaveLength(1)
      cleanup()
    }
  })
})

describe('an incident /ops/incidents/$id', () => {
  it('shows the incident, its timeline with the change of a severity, and its signals', async () => {
    renderAt('/ops/incidents/inc-1')
    expect((await screen.findByTestId('ops-incident-severity')).textContent).toBe('S3 set by rules')
    expect(screen.getByTestId('ops-incident-state').textContent).toBe('open')
    expect(screen.getByTestId('ops-event-2').textContent).toContain('S3 → S2')
    expect(screen.getByTestId('ops-event-2').textContent).toContain('correlator (judge)')
    expect(screen.getByTestId('ops-event-1').textContent).toContain('rule: ready-down')
    expect(screen.getByTestId('ops-signal-sig-1').textContent).toContain('deployment/checkout on region-a')
    expect(screen.queryByTestId('ops-incident-read-only')).toBeNull()
  })

  it('an incident with no timeline and no signal says so, and an answer without them is not taken for an empty one', async () => {
    routes['GET /incidents/inc-1'] = ok({ ...incident({}), events: [], signals: [] })
    renderAt('/ops/incidents/inc-1')
    await screen.findByTestId('ops-timeline-empty')
    expect(screen.getByTestId('ops-signals-empty').textContent).toBe('No signal is attached to this incident.')
    cleanup()
    routes['GET /incidents/inc-1'] = ok({ ...incident({}), events: null, signals: null })
    renderAt('/ops/incidents/inc-1')
    expect((await screen.findByTestId('ops-error')).textContent).toContain(
      'The incident could not be read: The server answered without the timeline and the signals of the incident.',
    )
    expect(screen.queryByTestId('ops-timeline-empty')).toBeNull()
    expect(screen.queryByTestId('ops-signals-empty')).toBeNull()
  })

  it('a read held back by the network waits, and a failed read again does not call the kept lists empty', async () => {
    onlineManager.setOnline(false)
    renderAt('/ops/incidents/inc-1')
    expect((await screen.findByTestId('ops-waiting')).textContent).toBe('Waiting for the network to read the incident.')
    expect(screen.queryByTestId('ops-timeline-empty')).toBeNull()
    act(() => onlineManager.setOnline(true))
    await screen.findByTestId('ops-incident')
    cleanup()
    routes['GET /incidents/inc-1'] = ok({ ...incident({}), events: [], signals: [] })
    renderAt('/ops/incidents/inc-1')
    await screen.findByTestId('ops-timeline-empty')
    const es = FakeEventSource.live().find((e) => e.url.includes('/v1/ops/stream'))
    es!.open()
    routes['GET /incidents/inc-1'] = refused(502, 'ops-records-unavailable', 'x')
    es!.emit('incident', { organization: 'acme', incidentId: 'inc-1', kind: 'acknowledge' })
    await screen.findByTestId('ops-incident-stale')
    expect(screen.queryByTestId('ops-timeline-empty')).toBeNull()
    expect(screen.queryByTestId('ops-signals-empty')).toBeNull()
  })

  it('moving from one incident to another leaves the refusal of the first behind', async () => {
    routes['POST /incidents/inc-1/actions'] = refused(409, 'invalid_state', 'the incident was merged into inc-2; act on that one')
    routes['GET /incidents/inc-2'] = ok(detail({ id: 'inc-2', title: 'Disk 91 % full' }))
    const router = renderAt('/ops/incidents/inc-1')
    const ack = await screen.findByTestId('ops-action-acknowledge')
    await waitFor(() => expect((ack as HTMLButtonElement).disabled).toBe(false))
    // Another person merged it after this read: the refusal says so and the incident read again links the other one.
    routes['GET /incidents/inc-1'] = ok(detail({ parentId: 'inc-2' }))
    fireEvent.click(ack)
    expect((await screen.findByTestId('ops-acknowledge-failed')).textContent).toBe('The incident was merged into inc-2; act on that one.')
    fireEvent.click(await screen.findByTestId('ops-incident-parent'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/ops/incidents/inc-2'))
    await waitFor(() => expect(screen.getByText('Disk 91 % full')).toBeTruthy())
    expect(screen.queryByTestId('ops-acknowledge-failed')).toBeNull()
    expect((screen.getByTestId('ops-action-acknowledge') as HTMLButtonElement).disabled).toBe(false)
  })

  it('an action answers while a read of the incident is in flight: the late read does not undo the answer', async () => {
    renderAt('/ops/incidents/inc-1')
    await screen.findByTestId('ops-incident')
    const es = FakeEventSource.live().find((e) => e.url.includes('/v1/ops/stream'))
    es!.open()
    let release: (r: Reply) => void = () => {}
    routes['GET /incidents/inc-1'] = () => new Promise<Reply>((r) => (release = r))
    const before = reads('/incidents/inc-1').length
    es!.emit('incident', { organization: 'acme', incidentId: 'inc-1', kind: 'set_severity' })
    await waitFor(() => expect(reads('/incidents/inc-1').length).toBe(before + 1))
    routes['POST /incidents/inc-1/actions'] = ok(
      detail({ events: [...detail({}).events, { id: 3, at: '2026-12-09T10:07:00Z', actorKind: 'person', actor: 'ana@example.org', kind: 'acknowledged' }] }),
    )
    fireEvent.click(screen.getByTestId('ops-action-acknowledge'))
    await screen.findByTestId('ops-event-3')
    await act(async () => {
      release(ok(detail({})))
      await new Promise((r) => setTimeout(r, 50))
    })
    expect(screen.getByTestId('ops-event-3')).toBeTruthy()
  })

  it('an unknown incident says there is none, and a reply without a record says so', async () => {
    routes['GET /incidents/inc-1'] = refused(404, 'not_found', 'no incident inc-1')
    renderAt('/ops/incidents/inc-1')
    expect((await screen.findByTestId('ops-error')).textContent).toContain('The incident could not be read: No such incident.')
    routes['GET /incidents/inc-1'] = { status: 200, body: null, text: 'upstream ok' }
    fireEvent.click(screen.getByTestId('ops-error-retry'))
    await waitFor(() => expect(screen.getByTestId('ops-error').textContent).toContain('The server answered 200 without a record.'))
  })

  it('acknowledge posts the action and shows the incident of its answer', async () => {
    routes['POST /incidents/inc-1/actions'] = ok(
      detail({ events: [...detail({}).events, { id: 3, at: '2026-12-09T10:07:00Z', actorKind: 'person', actor: 'ana@example.org', kind: 'acknowledged' }] }),
    )
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-acknowledge'))
    expect((await screen.findByTestId('ops-event-3')).textContent).toContain('acknowledged')
    expect(writes()).toEqual([expect.objectContaining({ method: 'POST', path: '/incidents/inc-1/actions', body: { action: 'acknowledge' } })])
  })

  it('a person sets the severity in a dialog; the dialog closes on the answer and the severity holds as the person set it', async () => {
    routes['POST /incidents/inc-1/actions'] = (b) => ok(detail({ severity: (b as { severity: number }).severity, severitySetBy: 'person' }))
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-severity'))
    expect(optionsOf('ops-severity-select')).toEqual(['S1 (highest)', 'S2', 'S3', 'S4 (lowest)'])
    expect((screen.getByTestId('ops-severity-select') as HTMLSelectElement).value).toBe('3')
    fireEvent.change(screen.getByTestId('ops-severity-select'), { target: { value: '1' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-ops-severity-primary'))
    await waitFor(() => expect(screen.getByTestId('ops-incident-severity').textContent).toBe('S1 set by person'))
    expect(screen.queryByTestId('infrastructure-modal-ops-severity')).toBeNull()
    expect(writes().map((w) => w.body)).toEqual([{ action: 'set_severity', severity: 1 }])
  })

  it('another person resolved it first: the refusal stays in the dialog, and the incident is read again', async () => {
    routes['POST /incidents/inc-1/actions'] = refused(409, 'invalid_state', 'the incident is resolved')
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-resolve'))
    routes['GET /incidents/inc-1'] = ok(detail({ state: 'resolved', resolvedAt: '2026-12-09T10:06:00Z' }))
    const before = reads('/incidents/inc-1').length
    fireEvent.click(screen.getByTestId('infrastructure-modal-ops-resolve-primary'))
    expect((await screen.findByTestId('ops-ops-resolve-failed')).textContent).toBe('The incident is resolved.')
    expect(screen.getByTestId('infrastructure-modal-ops-resolve')).toBeTruthy()
    await waitFor(() => expect(reads('/incidents/inc-1').length).toBeGreaterThan(before))
    fireEvent.click(screen.getByTestId('infrastructure-modal-ops-resolve-secondary'))
    expect((await screen.findByTestId('ops-incident-closed')).textContent).toBe('This incident is resolved; it takes no more actions.')
    expect((screen.getByTestId('ops-action-acknowledge') as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByTestId('ops-detach-sig-1') as HTMLButtonElement).disabled).toBe(true)
  })

  it('merge offers the other open and mitigated incidents of its Organization that were not merged, each with its Organization and state, and is off until one is chosen', async () => {
    routes['GET /incidents'] = () =>
      calls.at(-1)?.search.get('state') === 'mitigated'
        ? ok({ items: [incident({ id: 'inc-5', title: 'Queue backlog', severity: 1, state: 'mitigated' }), incident({ id: 'inc-6', organization: 'globex', state: 'mitigated' })] })
        : ok({
            items: [
              incident({}),
              incident({ id: 'inc-2', title: 'Disk 91 % full', severity: 2 }),
              incident({ id: 'inc-3', parentId: 'inc-2' }),
              incident({ id: 'inc-4', organization: 'globex', title: 'Login fails' }),
            ],
          })
    // ops-records keeps a merged incident in its state and points it to the other one.
    routes['POST /incidents/inc-1/actions'] = ok(detail({ parentId: 'inc-2' }))
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-merge'))
    await screen.findByTestId('ops-merge-select')
    expect(optionsOf('ops-merge-select')).toEqual(['Choose an incident', 'S2 Disk 91 % full (acme, open)', 'S1 Queue backlog (acme, mitigated)'])
    // The route has no Organization filter and no cursor: each state is read with the most it gives.
    expect(reads('/incidents').map((c) => [c.search.get('state'), c.search.get('limit')])).toEqual([
      ['open', '1000'],
      ['mitigated', '1000'],
    ])
    expect(screen.queryByTestId('ops-merge-bound')).toBeNull()
    expect((screen.getByTestId('infrastructure-modal-ops-merge-primary') as HTMLButtonElement).disabled).toBe(true)
    fireEvent.change(screen.getByTestId('ops-merge-select'), { target: { value: 'inc-2' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-ops-merge-primary'))
    expect((await screen.findByTestId('ops-incident-closed')).textContent).toBe('This incident was merged into inc-2; act on that one.')
    expect(screen.getByTestId('ops-incident-parent').getAttribute('href')).toBe('/ops/incidents/inc-2')
    expect(screen.getByTestId('ops-incident-state').textContent).toBe('open')
    expect(writes().map((w) => w.body)).toEqual([{ action: 'merge', otherIncidentId: 'inc-2' }])
  })

  it('merge on a full read says it shows only the newest and never that there is none; a read held back waits', async () => {
    const globex = Array.from({ length: 1000 }, (_, i) => incident({ id: `g-${i}`, organization: 'globex' }))
    routes['GET /incidents'] = () => (calls.at(-1)?.search.get('state') === 'open' ? ok({ items: globex }) : ok({ items: [] }))
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-merge'))
    expect((await screen.findByTestId('ops-merge-bound')).textContent).toBe(
      'Showing the newest 1000 open and the newest 1000 mitigated incidents; an older one is not offered.',
    )
    expect(screen.getByTestId('ops-merge-none').textContent).toBe('None of these is another incident of acme.')
    expect(document.body.textContent).not.toContain('There is no other')
    cleanup()
    routes['GET /incidents'] = () =>
      calls.at(-1)?.search.get('state') === 'open' ? ok({ items: globex }) : ok({ items: [incident({ id: 'inc-5', title: 'Queue backlog', state: 'mitigated' })] })
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-merge'))
    await screen.findByTestId('ops-merge-bound')
    expect(optionsOf('ops-merge-select')).toEqual(['Choose an incident', 'S3 Queue backlog (acme, mitigated)'])
    cleanup()
    routes['GET /incidents'] = ok({ items: [] })
    renderAt('/ops/incidents/inc-1')
    const merge = await screen.findByTestId('ops-action-merge')
    act(() => onlineManager.setOnline(false))
    fireEvent.click(merge)
    expect((await screen.findByTestId('ops-waiting')).textContent).toBe('Waiting for the network to read the open and mitigated incidents.')
    expect(screen.queryByTestId('ops-merge-none')).toBeNull()
    act(() => onlineManager.setOnline(true))
    expect((await screen.findByTestId('ops-merge-none')).textContent).toBe('There is no other open or mitigated incident of acme to merge into.')
  })

  it('merge with no other open or mitigated incident of its Organization says so, and a failed read of either says why', async () => {
    routes['GET /incidents'] = ok({ items: [incident({}), incident({ id: 'inc-4', organization: 'globex' })] })
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-merge'))
    expect((await screen.findByTestId('ops-merge-none')).textContent).toBe('There is no other open or mitigated incident of acme to merge into.')
    expect((screen.getByTestId('infrastructure-modal-ops-merge-primary') as HTMLButtonElement).disabled).toBe(true)
    cleanup()
    routes['GET /incidents'] = () =>
      calls.at(-1)?.search.get('state') === 'mitigated'
        ? refused(500, 'store_failed', 'pq: relation "incidents" does not exist')
        : ok({ items: [incident({}), incident({ id: 'inc-2' })] })
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-merge'))
    const failed = await screen.findByTestId('ops-error')
    expect(failed.textContent).toContain('The open and mitigated incidents could not be read: The records cannot be read or written now.')
    expect(failed.textContent).not.toContain('pq:')
    expect(screen.queryByTestId('ops-merge-select')).toBeNull()
    expect(screen.queryByTestId('ops-merge-none')).toBeNull()
    // Read again reads the lists again and offers the other incident.
    routes['GET /incidents'] = () => (calls.at(-1)?.search.get('state') === 'mitigated' ? ok({ items: [] }) : ok({ items: [incident({}), incident({ id: 'inc-2' })] }))
    fireEvent.click(within(screen.getByTestId('infrastructure-modal-ops-merge')).getByTestId('ops-error-retry'))
    await screen.findByTestId('ops-merge-select')
    expect(optionsOf('ops-merge-select')).toEqual(['Choose an incident', 'S3 Checkout answers 503 (acme, open)'])
    expect(screen.queryByTestId('ops-error')).toBeNull()
  })

  it('detach posts the signal of its row', async () => {
    routes['POST /incidents/inc-1/actions'] = ok(detail({ signals: [] }))
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-detach-sig-1'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-ops-detach-primary'))
    await screen.findByTestId('ops-signals-empty')
    expect(writes().map((w) => w.body)).toEqual([{ action: 'detach', signalId: 'sig-1' }])
  })

  it('a viewer reads the incident and every action is off with the reason', async () => {
    who.tier = 'viewer'
    renderAt('/ops/incidents/inc-1')
    expect((await screen.findByTestId('ops-incident-read-only')).textContent).toBe(READ_ONLY)
    for (const a of ['acknowledge', 'severity', 'merge', 'resolve']) expect((screen.getByTestId(`ops-action-${a}`) as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByTestId('ops-detach-sig-1') as HTMLButtonElement).disabled).toBe(true)
  })

  it('the actions are on only for a tier known to act, and off while the session is read', async () => {
    const actions = () => ['acknowledge', 'severity', 'merge', 'resolve'].map((a) => (screen.getByTestId(`ops-action-${a}`) as HTMLButtonElement).disabled)
    who.tier = ''
    renderAt('/ops/incidents/inc-1')
    expect((await screen.findByTestId('ops-incident-read-only')).textContent).toBe(READ_ONLY)
    expect(actions()).toEqual([true, true, true, true])
    cleanup()
    who.tier = ''
    who.loading = true
    renderAt('/ops/incidents/inc-1')
    await screen.findByTestId('ops-incident')
    expect(actions()).toEqual([true, true, true, true])
    expect(screen.queryByTestId('ops-incident-read-only')).toBeNull()
    cleanup()
    who.loading = false
    for (const tier of ['developer', 'operator', 'admin', 'owner', 'org-admin']) {
      who.tier = tier
      renderAt('/ops/incidents/inc-1')
      await screen.findByTestId('ops-incident')
      expect(actions()).toEqual([false, false, false, false])
      expect(screen.queryByTestId('ops-incident-read-only')).toBeNull()
      cleanup()
    }
  })

  it('a refusal of the tier shows in place, and the service detail of any other refusal is not shown', async () => {
    routes['POST /incidents/inc-1/actions'] = refused(403, 'tier_too_low', 'a viewer cannot act on an incident')
    renderAt('/ops/incidents/inc-1')
    fireEvent.click(await screen.findByTestId('ops-action-acknowledge'))
    expect((await screen.findByTestId('ops-acknowledge-failed')).textContent).toBe(READ_ONLY)
    routes['POST /incidents/inc-1/actions'] = refused(500, 'store_failed', 'pq: deadlock detected')
    fireEvent.click(screen.getByTestId('ops-action-acknowledge'))
    await waitFor(() => expect(screen.getByTestId('ops-acknowledge-failed').textContent).toBe(STORE_FAILED))
    routes['POST /incidents/inc-1/actions'] = refused(401, 'unauthenticated', 'no session')
    fireEvent.click(screen.getByTestId('ops-action-acknowledge'))
    await waitFor(() => expect(screen.getByTestId('ops-acknowledge-failed').textContent).toBe(SIGNED_OUT))
  })

  it('a merged incident takes no action and links the incident it was merged into', async () => {
    routes['GET /incidents/inc-1'] = ok(detail({ parentId: 'inc-9' }))
    renderAt('/ops/incidents/inc-1')
    expect((await screen.findByTestId('ops-incident-closed')).textContent).toBe('This incident was merged into inc-9; act on that one.')
    for (const a of ['acknowledge', 'severity', 'merge', 'resolve']) expect((screen.getByTestId(`ops-action-${a}`) as HTMLButtonElement).disabled).toBe(true)
  })

  it('a hint of the operations stream for this incident reads it again, a hint for another does not, and a failed read again keeps the incident and says so', async () => {
    renderAt('/ops/incidents/inc-1')
    await screen.findByTestId('ops-incident')
    const es = FakeEventSource.live().find((e) => e.url.includes('/v1/ops/stream'))
    expect(es).toBeTruthy()
    es!.open()
    const before = reads('/incidents/inc-1').length
    es!.emit('incident', { organization: 'acme', incidentId: 'inc-2', kind: 'acknowledge' })
    await new Promise((r) => setTimeout(r, 400))
    expect(reads('/incidents/inc-1').length).toBe(before)
    routes['GET /incidents/inc-1'] = ok(detail({ severity: 1, severitySetBy: 'person' }))
    es!.emit('incident', { organization: 'acme', incidentId: 'inc-1', kind: 'set_severity' })
    await waitFor(() => expect(screen.getByTestId('ops-incident-severity').textContent).toBe('S1 set by person'))
    // A merge sends a hint for each incident it touches, this one among them; a judgement names no incident: both read it again.
    routes['GET /incidents/inc-1'] = ok(detail({ severity: 2, severitySetBy: 'person' }))
    es!.emit('incident', { organization: 'acme', incidentId: 'inc-1', kind: 'merge' })
    await waitFor(() => expect(screen.getByTestId('ops-incident-severity').textContent).toBe('S2 set by person'))
    routes['GET /incidents/inc-1'] = ok(detail({ severity: 3, severitySetBy: 'person' }))
    es!.emit('incident', { organization: 'acme', judgementId: 'j-1', kind: 'judgement' })
    await waitFor(() => expect(screen.getByTestId('ops-incident-severity').textContent).toBe('S3 set by person'))
    routes['GET /incidents/inc-1'] = refused(502, 'ops-records-unavailable', 'dial tcp 10.0.0.9:8081: connection refused')
    es!.emit('incident', { organization: 'acme', incidentId: 'inc-1', kind: 'acknowledge' })
    expect((await screen.findByTestId('ops-incident-stale')).textContent).toBe(
      'The incident could not be read again and may be out of date: The operations records service cannot be reached.',
    )
    expect(screen.getByTestId('ops-incident-severity').textContent).toBe('S3 set by person')
    expect(document.body.textContent).not.toContain('10.0.0.9')
  })
})

describe('useIncidentAction', () => {
  it('puts the answer in place at once, marks the lists and the incident merged into to be read again and no other, and reads the incident again when it is gone', async () => {
    routes['POST /incidents/inc-1/actions'] = ok(detail({ parentId: 'inc-2' }))
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    qc.setQueryData(['ops', 'incident', 'inc-2'], detail({ id: 'inc-2' }))
    qc.setQueryData(['ops', 'incident', 'inc-3'], detail({ id: 'inc-3' }))
    qc.setQueryData(['ops', 'incidents', 'open'], [incident({}), incident({ id: 'inc-2' })])
    const { result } = renderHook(() => useIncidentAction('inc-1'), {
      wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>,
    })
    await act(async () => {
      await result.current({ action: 'merge', otherIncidentId: 'inc-2' })
    })
    expect(qc.getQueryData<IncidentDetail>(['ops', 'incident', 'inc-1'])?.parentId).toBe('inc-2')
    expect(qc.getQueryState(['ops', 'incident', 'inc-1'])?.isInvalidated).toBe(false)
    expect(qc.getQueryState(['ops', 'incident', 'inc-2'])?.isInvalidated).toBe(true)
    expect(qc.getQueryState(['ops', 'incident', 'inc-3'])?.isInvalidated).toBe(false)
    expect(qc.getQueryState(['ops', 'incidents', 'open'])?.isInvalidated).toBe(true)
    // Another person's merge or a cleanup took the incident away: the refusal reads it again.
    routes['POST /incidents/inc-1/actions'] = refused(404, 'not_found', 'no incident inc-1')
    await act(async () => {
      await expect(result.current({ action: 'acknowledge' })).rejects.toThrow('No such incident.')
    })
    expect(qc.getQueryState(['ops', 'incident', 'inc-1'])?.isInvalidated).toBe(true)
    expect(writes().map((w) => w.body)).toEqual([{ action: 'merge', otherIncidentId: 'inc-2' }, { action: 'acknowledge' }])
    qc.clear()
  })

  it('a merge that lands on another incident than the one chosen marks that one to be read again too', async () => {
    // inc-2 was itself merged into inc-7: the answer points to inc-7.
    routes['POST /incidents/inc-1/actions'] = ok(detail({ parentId: 'inc-7' }))
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    qc.setQueryData(['ops', 'incident', 'inc-2'], detail({ id: 'inc-2', parentId: 'inc-7' }))
    qc.setQueryData(['ops', 'incident', 'inc-7'], detail({ id: 'inc-7' }))
    const { result } = renderHook(() => useIncidentAction('inc-1'), {
      wrapper: ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>,
    })
    await act(async () => {
      await result.current({ action: 'merge', otherIncidentId: 'inc-2' })
    })
    expect(qc.getQueryState(['ops', 'incident', 'inc-2'])?.isInvalidated).toBe(true)
    expect(qc.getQueryState(['ops', 'incident', 'inc-7'])?.isInvalidated).toBe(true)
    qc.clear()
  })
})

describe('the judgements /ops/judgements', () => {
  it('lists the judgements; outcome and judge narrow the read, the judge once its typing stops, and a filter with no match says so', async () => {
    routes['GET /judgements'] = () => {
      const s = calls.at(-1)?.search
      return s?.get('outcome') || s?.get('judge') ? ok({ items: [] }) : ok({ items: [judgement({}), judgement({ id: 'j-2', judge: 'triage', outcome: 'undecided', answeredAt: undefined })] })
    }
    renderAt('/ops/judgements')
    const row = await screen.findByTestId('ops-judgement-row-j-1')
    expect(row.textContent).toContain('signal group g-1')
    expect(screen.getByTestId('ops-judgement-outcome-j-2').textContent).toBe('undecided')
    expect(screen.getByTestId('ops-judgement-row-j-2').textContent).toContain('—')
    expect(optionsOf('ops-judgements-outcome')).toEqual(['Every outcome', 'undecided', 'applied', 'rejected invalid', 'late applied', 'late rejected', 'timeout', 'unavailable'])
    fireEvent.change(screen.getByTestId('ops-judgements-outcome'), { target: { value: 'timeout' } })
    expect((await screen.findByTestId('ops-judgements-empty')).textContent).toBe('No judgement matches these filters.')
    for (const value of ['t', 'tri', ' triage ']) fireEvent.change(screen.getByTestId('ops-judgements-judge'), { target: { value } })
    await waitFor(() => expect(reads('/judgements').at(-1)!.search.get('judge')).toBe('triage'))
    expect(reads('/judgements').filter((c) => c.search.has('judge'))).toHaveLength(1)
    const last = reads('/judgements').at(-1)!.search
    expect([last.get('outcome'), last.get('judge'), last.get('limit')]).toEqual(['timeout', 'triage', '200'])
    expect(screen.getByTestId('ops-judgements-empty').textContent).toBe('No judgement matches these filters.')
  })

  it('no judgement yet says so, a refused read says why, a later failed read keeps the rows and says so, and an answer without a list is no empty list', async () => {
    routes['GET /judgements'] = ok({ items: [] })
    renderAt('/ops/judgements')
    expect((await screen.findByTestId('ops-judgements-empty')).textContent).toBe('No judge was asked yet.')
    cleanup()
    routes['GET /judgements'] = refused(503, 'ops-records-unconfigured', 'OPS_RECORDS_URL is not set')
    renderAt('/ops/judgements')
    const failed = await screen.findByTestId('ops-error')
    expect(failed.textContent).toContain('The judgements could not be read: The operations records service is not set up on this Sovereign.')
    expect(failed.textContent).not.toContain('OPS_RECORDS_URL')
    expect(screen.queryByTestId('ops-judgements-empty')).toBeNull()
    cleanup()
    routes['GET /judgements'] = ok({ items: [judgement({})] })
    renderAt('/ops/judgements')
    await screen.findByTestId('ops-judgement-row-j-1')
    const es = FakeEventSource.live().find((e) => e.url.includes('/v1/ops/stream'))
    expect(es).toBeTruthy()
    es!.open()
    routes['GET /judgements'] = refused(502, 'ops-records-unavailable', 'dial tcp 10.0.0.9:8081: connection refused')
    es!.emit('incident', { organization: 'acme', judgementId: 'j-1', kind: 'judgement' })
    expect((await screen.findByTestId('ops-judgements-stale')).textContent).toBe('The list could not be read again and may be out of date.')
    expect(screen.getByTestId('ops-judgement-row-j-1')).toBeTruthy()
    expect(screen.queryByTestId('ops-error')).toBeNull()
    cleanup()
    routes['GET /judgements'] = ok({ items: null })
    renderAt('/ops/judgements')
    expect((await screen.findByTestId('ops-error')).textContent).toContain('The judgements could not be read: The server answered without a list.')
    expect(screen.queryByTestId('ops-judgements-empty')).toBeNull()
  })

  it('a read held back by the network waits and never says no judge was asked; a full list says it shows only the newest', async () => {
    onlineManager.setOnline(false)
    renderAt('/ops/judgements')
    expect((await screen.findByTestId('ops-waiting')).textContent).toBe('Waiting for the network to read the judgements.')
    expect(screen.queryByTestId('ops-judgements-empty')).toBeNull()
    expect(document.body.textContent).not.toContain('No judge')
    cleanup()
    onlineManager.setOnline(true)
    routes['GET /judgements'] = ok({ items: Array.from({ length: 200 }, (_, i) => judgement({ id: `j-${i}` })) })
    renderAt('/ops/judgements')
    expect((await screen.findByTestId('ops-judgements-bound')).textContent).toBe('Showing the newest 200 judgements; an older one is not listed.')
  })
})

describe('refusalSentence', () => {
  it('shows the service sentence only for the caller own mistake', () => {
    expect(refusalSentence(400, 'invalid_request', 'severity must be 1 to 4')).toBe('Severity must be 1 to 4.')
    expect(refusalSentence(409, 'invalid_state', 'the incident was merged into inc-2; act on that one')).toBe('The incident was merged into inc-2; act on that one.')
    expect(refusalSentence(401, 'unauthenticated', 'no session')).toBe(SIGNED_OUT)
    expect(refusalSentence(403, 'no-organization', 'x')).toBe('You are not allowed to do this.')
    expect(refusalSentence(500, 'boom', 'secret detail')).toBe('The server answered 500.')
    expect(refusalSentence(409, 'invalid_state', '')).toBe('The server answered 409.')
  })
})
