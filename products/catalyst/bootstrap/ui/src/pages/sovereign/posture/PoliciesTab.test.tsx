/**
 * PoliciesTab.test.tsx — screen S11, Policies (CMP-072), on route R6 as the
 * API answers it, every state checked by its text: each region's mode from
 * its own engine, a committed switch requested and not in force, a region
 * not known with its reason, the switch as a step in the page with the
 * impact list and the typed name, every refusal said in a sentence, the
 * empty, failing and pending reads, and the push.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { installFetch } from './fixture'
import type { ModeRegion, PolicyRow } from './api'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

const NO_CACHE = 'The API holds no cache of this region: its data is not delivered'
const region = (r: string, mode: ModeRegion['mode'], state: ModeRegion['state'], failing: number | null, extra: Partial<ModeRegion> = {}): ModeRegion => ({
  region: r, mode, state, failing, subjects: [], failingReason: failing === null ? NO_CACHE : '', ...extra,
})
const web = { cluster: 'c1', namespace: 'acme', kind: 'Deployment', name: 'web' }

const PROBES: PolicyRow = { name: 'probes-present', valuesKey: 'probesPresent', switchable: true, requested: 'enforce', changeId: 'ch1', etag: 'e1',
  regions: [region('c1', 'enforce', 'in-force', 0), region('c2', 'audit', 'requested', 0, { pendingChangeId: 'ch1' })] }
const REPLICAS: PolicyRow = { name: 'multi-replica-drainability', title: 'Two replicas', valuesKey: 'multiReplica', switchable: true, requested: null, etag: 'e1',
  regions: [region('c1', 'audit', 'default', 1, { subjects: [web] }), region('c2', null, 'not-known', null, { modeReason: 'No policy object named multi-replica-drainability is read from the engine of region c2' })] }
const NODEPORT: PolicyRow = { name: 'forbid-nodeport-service', valuesKey: 'forbidNodePort', switchable: false, requested: null, requestedReason: 'The requested mode is not known: Git is down',
  regions: [region('c1', 'enforce', 'not-known', 0)] }

let reads: number
let answer: { status: number; body: unknown } | 'pending'
let put: { status: number; body: unknown }
let sent: { url: string; method: string; ifMatch: string | null; body: string }[]
beforeEach(() => {
  installFetch()
  reads = 0
  sent = []
  answer = { status: 200, body: { items: [PROBES, REPLICAS, NODEPORT] } }
  put = { status: 202, body: { changeId: 'ch9', noop: false, state: 'committed' } }
  const fixture = globalThis.fetch
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    if (u.pathname.endsWith('/mode')) {
      sent.push({ url: u.pathname, method: init?.method ?? '', ifMatch: new Headers(init?.headers).get('If-Match'), body: String(init?.body) })
      return new Response(JSON.stringify(put.body), { status: put.status, headers: { 'Content-Type': 'application/json' } })
    }
    if (!u.pathname.endsWith('/compliance/policies')) return fixture(input)
    reads++
    if (answer === 'pending') return new Promise<Response>(() => {})
    return new Response(JSON.stringify(answer.body), { status: answer.status, headers: { 'Content-Type': 'application/json' } })
  })
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderHub() {
  const root = createRootRoute({ component: () => <Outlet /> })
  const route = createRoute({ getParentRoute: () => root, path: '/posture/policies', component: () => <PostureLayout tab="policies" /> })
  const router = createRouter({ routeTree: root.addChildren([route]), history: createMemoryHistory({ initialEntries: ['/posture/policies'] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

const text = (id: string) => screen.getByTestId(id).textContent
const texts = (id: string) => screen.queryAllByTestId(id).map((e) => e.textContent)
const row = (name: string) => screen.getAllByTestId('posture-policies-row').find((r) => r.getAttribute('data-key') === name) as HTMLElement
const within = (name: string, id: string) => Array.from(row(name).querySelectorAll(`[data-testid="${id}"]`)).map((e) => e.textContent)
const open = async (name: string) => {
  await waitFor(() => expect(screen.getAllByTestId('posture-policies-row')).toHaveLength(3))
  fireEvent.click(row(name).querySelector('[data-testid="posture-policies-switch"]') as HTMLElement)
  await waitFor(() => expect(screen.getByTestId('posture-mode-dialog')).toBeTruthy())
}

describe('posture hub — Policies (S11)', () => {
  it('shows each region from its own engine, a committed switch as requested and not in force, and what is not known with its reason', async () => {
    renderHub()
    await waitFor(() => expect(screen.getAllByTestId('posture-policies-row')).toHaveLength(3))
    expect(text('posture-question')).toBe('Which guardrails are on, and what would enforcing one break?')
    expect(within('probes-present', 'posture-policies-region')).toEqual(['c1: enforce, in force', 'c2: enforce requested, not yet in force (the engine carries audit)'])
    expect(within('multi-replica-drainability', 'posture-policies-region')).toEqual(["c1: audit, the chart's default", 'c2: not known — No policy object named multi-replica-drainability is read from the engine of region c2'])
    expect(within('forbid-nodeport-service', 'posture-policies-region')).toEqual(['c1: not known — the engine carries enforce; The requested mode is not known: Git is down'])
    expect(texts('posture-policies-requested')).toEqual(['enforce', "none: the chart's default", 'not known — The requested mode is not known: Git is down'])
    expect(within('multi-replica-drainability', 'posture-policies-failing')).toEqual(['c1: 1', `c2: not known — ${NO_CACHE}`])
    expect(texts('posture-policies-switch')).toEqual(['Switch to audit', 'Switch to enforce'])
    expect(texts('posture-policies-fixed')).toEqual(['The model fixes this mode.'])
  })

  it('the switch is a step in the page: policy, regions, count, the refused workloads, what is not known, the typed name; then requested, not yet in force', async () => {
    const confirm = vi.spyOn(window, 'confirm')
    renderHub()
    await open('multi-replica-drainability')
    expect(screen.getByRole('heading', { level: 2 }).textContent).toBe('Switch multi-replica-drainability to enforce in every region')
    expect(text('posture-mode-regions')).toBe('Regions: c1, c2.')
    expect(text('posture-mode-count')).toBe('1 workload would be refused on their next change:')
    expect(texts('posture-mode-refused')).toEqual(['c1: acme/Deployment/web'])
    expect(texts('posture-mode-not-known')).toEqual([`Not known in c2: the switch may refuse workloads this list does not show (${NO_CACHE}).`])
    const go = screen.getByTestId('posture-mode-confirm') as HTMLButtonElement
    expect(go.disabled).toBe(true)
    fireEvent.change(screen.getByTestId('posture-mode-typed'), { target: { value: 'multi-replica' } })
    expect(go.disabled).toBe(true)
    fireEvent.change(screen.getByTestId('posture-mode-typed'), { target: { value: 'multi-replica-drainability' } })
    expect(go.disabled).toBe(false)
    const before = reads
    answer = { status: 200, body: { items: [PROBES, { ...REPLICAS, requested: 'enforce', changeId: 'ch9', regions: [region('c1', 'audit', 'requested', 1, { subjects: [web], pendingChangeId: 'ch9' }), REPLICAS.regions?.[1]] }, NODEPORT] } }
    fireEvent.click(go)
    await waitFor(() => expect(text('posture-policies-done')).toBe('Committed multi-replica-drainability to enforce in every region (change ch9). A region shows it in force only when its engine carries it.'))
    expect(sent).toEqual([{ url: '/api/v1/sovereigns/d1/compliance/policies/multi-replica-drainability/mode', method: 'PUT', ifMatch: '"e1"', body: '{"mode":"enforce"}' }])
    await waitFor(() => expect(within('multi-replica-drainability', 'posture-policies-region')[0]).toBe('c1: enforce requested, not yet in force (the engine carries audit)'))
    expect(reads).toBeGreaterThan(before)
    expect(screen.queryByTestId('posture-mode-dialog')).toBeNull()
    expect(confirm).not.toHaveBeenCalled()
  })

  it('a refused switch says why: the role, the session, a second person first; a switch to audit needs no typed name', async () => {
    renderHub()
    await open('probes-present')
    expect(text('posture-mode-count')).toBe('Under audit the engine admits every workload and reports what fails.')
    for (const [status, body, sentence] of [
      [403, { error: 'forbidden', detail: 'Only a sovereign-admin of tier admin or owner switches the mode of a policy.' }, 'Your role may not switch the mode of a policy: Only a sovereign-admin of tier admin or owner switches the mode of a policy.'],
      [401, { error: 'unauthorized', detail: 'The session has ended.' }, 'Your session has ended: sign in again. Nothing was switched.'],
      [409, { error: 'bootstrap-window', detail: 'The bootstrap window is open in region c2.' }, 'The bootstrap window is open in region c2.'],
      [502, null, 'The route answered HTTP 502.'],
    ] as const) {
      put = { status, body }
      fireEvent.click(screen.getByTestId('posture-mode-confirm'))
      await waitFor(() => expect(text('posture-mode-error')).toBe(sentence))
    }
    const before = reads
    put = { status: 409, body: { error: 'conflict', detail: 'The policy values changed after they were read.' } }
    fireEvent.click(screen.getByTestId('posture-mode-confirm'))
    await waitFor(() => expect(text('posture-mode-error')).toBe('Someone switched a policy after this page read them. The page reads them again: check their change, then switch again.'))
    await waitFor(() => expect(reads).toBe(before + 1))
    expect(sent.map((s) => s.body)).toEqual(Array(5).fill('{"mode":"audit"}'))
    fireEvent.click(screen.getByTestId('posture-mode-cancel'))
    expect(screen.queryByTestId('posture-mode-dialog')).toBeNull()
  })

  it('an empty list, an API without the mode by region, a failed read and a pending read each say so', async () => {
    for (const [a, id, sentence] of [
      [{ status: 200, body: { items: [] } }, 'posture-policies-none', 'The API lists no policy of this Sovereign.'],
      [{ status: 200, body: { items: [{ name: 'x', regions: null }] } }, 'posture-policies-none', 'The API of this Sovereign does not give the mode of its policies by region.'],
      [{ status: 500, body: { error: 'internal', detail: 'no answer' } }, 'posture-error', 'The route answered HTTP 500 internal: no answer.'],
      ['pending', 'posture-policies-reading', 'Reading the policies…'],
    ] as const) {
      answer = a
      renderHub()
      await waitFor(() => expect(text(id)).toBe(sentence))
      cleanup()
    }
  })
})

describe('posture hub — Policies, pushed', () => {
  let undo: () => void
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    undo = FakeEventSource.install()
  })
  afterEach(() => {
    resetLiveStreams()
    undo()
    vi.useRealTimers()
  })

  it('a change frame of kind policy reads the policies again; time alone does not', async () => {
    renderHub()
    await waitFor(() => expect(screen.getAllByTestId('posture-policies-row')).toHaveLength(3))
    await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes('/sovereigns/d1/compliance/stream'))).toHaveLength(1))
    const comp = FakeEventSource.live().find((e) => e.url.includes('/sovereigns/d1/compliance/stream')) as FakeEventSource
    act(() => comp.open())
    await act(async () => void (await vi.advanceTimersByTimeAsync(1000)))
    const settled = reads
    await act(async () => void (await vi.advanceTimersByTimeAsync(180_000)))
    expect(reads).toBe(settled)
    answer = { status: 200, body: { items: [{ ...PROBES, regions: [PROBES.regions?.[0], region('c2', 'enforce', 'in-force', 0)] }, REPLICAS, NODEPORT] } }
    act(() => comp.emit('change', { seq: 3, cluster: 'c2', scopes: [{ scope: 'sovereign', id: '' }], kinds: ['policy'] }))
    await waitFor(() => expect(within('probes-present', 'posture-policies-region')).toEqual(['c1: enforce, in force', 'c2: enforce, in force']))
    expect(reads).toBe(settled + 1)
  })
})
