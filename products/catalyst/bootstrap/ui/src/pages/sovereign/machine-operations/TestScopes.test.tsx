/**
 * TestScopes.test.tsx — the tab Test scopes of /machine-operations (INF-520)
 * on a stubbed catalyst-api: the tab and the kinds it reads live in every
 * namespace, the state of each scope (switched off, killed, expired, armed),
 * the test runs with the reason a row cannot be approved, Approve and Kill
 * with the request each sends and the sentence of each refusal, the controls
 * of a person who may not approve, the empty and failed states, the Region of
 * a Sovereign of more than one cluster, and the rules a row mirrors
 * (operations.KillState and the order of the approval route's refusals).
 * The times are fixed or far from today: no test waits on the clock.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { MachineOpsLayout } from './MachineOpsLayout'
import { NOT_ALLOWED, type OpsObject } from './machineOps.api'
import { KILL_REQUESTED_AT, approveBlock, killState, scopeState, testRefusal } from './TestScopes.api'

const who = vi.hoisted(() => ({ email: 'ana@example.org', tier: 'admin', orgScoped: false }))
const live = vi.hoisted(() => ({ kinds: new Map<string, string[]>() }))
vi.mock('@/lib/useLiveQuery', async (importOriginal) => {
  const real = await importOriginal<typeof import('@/lib/useLiveQuery')>()
  return {
    ...real,
    useLiveQuery: <T,>(o: import('@/lib/useLiveQuery').LiveOptions<T>) => {
      live.kinds.set(String(o.queryKey[2]), [...(o.kinds ?? [])])
      return real.useLiveQuery(o)
    },
  }
})
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))
vi.mock('@/shared/lib/useSession', () => ({ useSession: () => ({ signedIn: true, email: who.email, sub: 's', tier: who.tier, roles: [], loading: false, refetch: () => {}, signOut: async () => {} }) }))
vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'x.example' },
  detectMode: async () => ({ mode: 'sovereign', sovereignFQDN: 'x.example' }),
}))

const NS = 'acme-dev'
const FAR = '2099-01-01T00:00:00Z'
const NOW = Date.parse('2026-12-18T12:00:00Z')

/** What an object carries besides its spec: its status, its annotations and the cluster that holds the copy. */
interface Extra {
  status?: Record<string, unknown>
  annotations?: Record<string, string>
  cluster?: string
}
function obj(name: string, spec: Record<string, unknown>, o: Extra = {}): OpsObject {
  return {
    metadata: { name, namespace: NS, ...(o.annotations ? { annotations: o.annotations } : {}) },
    spec,
    ...(o.status ? { status: o.status } : {}),
    ...(o.cluster ? { cluster: o.cluster } : {}),
  }
}
const scope = (name: string, spec: Record<string, unknown> = {}, o: Extra = {}) => obj(name, { enabled: true, expiresAt: FAR, approvers: ['ana@example.org', 'bo@example.org'], ...spec }, o)
const run = (name: string, under: string, spec: Record<string, unknown> = {}, o: Extra = {}) =>
  obj(name, { kind: 'test', policyRef: { name: under }, requestedBy: 'agent-7@acme', reason: 'check the patch', ...spec }, o)

const ARMED = scope('armed')
const OFF = scope('off', { enabled: false, approvers: ['ana@example.org'] })
const STOPPED = scope('stopped', { approvers: ['ana@example.org'] }, { annotations: { [KILL_REQUESTED_AT]: '2026-12-01T08:00:00Z' } })
const OLD = scope('old', { expiresAt: '2000-01-01T00:00:00Z', approvers: ['ana@example.org'] })
const R1 = run('r1', 'armed', { approvals: [{ by: 'bo@example.org' }] }, { status: { phase: 'Pending' } })
const R2 = run('r2', 'armed', { requestedBy: ' ANA@example.org' })
const R3 = run('r3', 'armed', {}, { status: { phase: 'Succeeded' } })
const R4 = run('r4', 'off')
const R5 = run('r5', 'gone')
const PATCH = obj('p1', { kind: 'patch', policyRef: { name: 'armed' } })

interface Reply {
  status: number
  body: unknown
}
type Routes = Record<string, Reply | ((query: URLSearchParams) => Reply)>
let routes: Routes
let calls: { method: string; path: string; query: URLSearchParams; body: unknown }[]

/** The path of a call after the API base: / of the Sovereign d1, @<cluster>/ of one of its clusters, /whoami. */
function pathOf(pathname: string): string {
  return pathname
    .replace(/^.*\/v1\/sovereigns\/d1\//, '/')
    .replace(/^.*\/v1\/sovereigns\/([^/]+)\//, '@$1/')
    .replace(/^.*\/v1\/whoami$/, '/whoami')
}

const ok = (body: unknown): Reply => ({ status: 200, body })
const list = (...items: OpsObject[]): Reply => ok({ kind: 'x', cluster: 'sovereign-x.example', items, ageSeconds: 1 })
const refusal = (status: number, error: string, detail: string): Reply => ({ status, body: { error, detail } })

beforeEach(() => {
  who.email = 'ana@example.org'
  who.tier = 'admin'
  who.orgScoped = false
  live.kinds.clear()
  calls = []
  routes = {
    'GET /whoami': () => ok({ email: who.email, tier: who.tier, orgScoped: who.orgScoped, realm_access: { roles: [] } }),
    'GET /k8s/testscope': list(ARMED, OFF, STOPPED, OLD),
    'GET /k8s/machinerun': list(R1, R2, R3, R4, R5, PATCH),
  }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://h')
      const method = (init?.method ?? 'GET').toUpperCase()
      const path = pathOf(url.pathname)
      calls.push({ method, path, query: url.searchParams, body: init?.body })
      const r = routes[`${method} ${path}`]
      const reply = typeof r === 'function' ? r(url.searchParams) : (r ?? { status: 404, body: { error: 'no-route' } })
      return new Response(JSON.stringify(reply.body), { status: reply.status, headers: { 'Content-Type': 'application/json' } })
    }),
  )
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderAt(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const children = [
    createRoute({ getParentRoute: () => root, path: '/machine-operations/runs', component: () => <MachineOpsLayout tab="runs" /> }),
    createRoute({ getParentRoute: () => root, path: '/machine-operations/test-scopes', component: () => <MachineOpsLayout tab="test-scopes" /> }),
  ]
  const router = createRouter({ routeTree: root.addChildren(children), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return router
}

const writes = () => calls.filter((c) => c.method !== 'GET').map((c) => `${c.method} ${c.path} ${c.body === undefined ? 'no-body' : 'body'}`)
const reads = (path: string) => calls.filter((c) => c.method === 'GET' && c.path === path).length
const cells = (tr: HTMLElement) => [...tr.querySelectorAll('td')].map((td) => td.textContent)
const lastCell = (tr: HTMLElement) => {
  const all = cells(tr)
  return all[all.length - 1]
}
const rowOf = (testid: string, name: string) => {
  const r = screen.getAllByTestId(testid).find((tr) => tr.getAttribute('data-name') === name)
  if (!r) throw new Error(`no row ${name}`)
  return r
}
const primary = () => screen.getByTestId('infrastructure-modal-test-scope-kill-primary')
const open = async () => {
  renderAt('/machine-operations/test-scopes')
  await screen.findByTestId('test-scopes-table')
  await waitFor(() => expect(screen.queryByTestId('test-scopes-reason')).toBeNull())
}

describe('the tab Test scopes', () => {
  it('is a tab of the strip at its own address, reading TestScopes and MachineRuns live in every namespace', async () => {
    const router = renderAt('/machine-operations/runs')
    expect((await screen.findByTestId('machine-ops-tab-test-scopes')).getAttribute('aria-selected')).toBe('false')
    fireEvent.click(screen.getByTestId('machine-ops-tab-test-scopes'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/machine-operations/test-scopes'))
    await screen.findByTestId('test-scopes-table')
    expect(screen.getByTestId('machine-ops-tab-test-scopes').getAttribute('aria-selected')).toBe('true')
    expect(screen.getByTestId('machine-ops-tab-runs').getAttribute('aria-selected')).toBe('false')
    expect(live.kinds.get('test-scopes')).toEqual(['testscope', 'machinerun'])
    const listed = calls.filter((c) => c.path === '/k8s/testscope')
    expect(listed.map((c) => [c.query.get('namespace'), c.query.get('limit')])).toEqual(listed.map(() => [null, '5000']))
    fireEvent.click(screen.getByTestId('machine-ops-tab-runs'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/machine-operations/runs'))
  })

  it('shows each scope with its state and each test run with what keeps it from an approval; other runs are not listed', async () => {
    await open()
    expect(screen.getAllByTestId('test-scope-row').map(cells)).toEqual([
      ['acme-dev/armed', 'Armed', 'ana@example.org, bo@example.org', '2099-01-01 00:00 UTC', 'Kill'],
      ['acme-dev/off', 'Switched off', 'ana@example.org', '2099-01-01 00:00 UTC', 'Kill'],
      ['acme-dev/stopped', 'Killedsince 2026-12-01 08:00 UTC', 'ana@example.org', '2099-01-01 00:00 UTC', 'Kill'],
      ['acme-dev/old', 'Expired', 'ana@example.org', '2000-01-01 00:00 UTC', 'Kill'],
    ])
    expect(screen.getAllByTestId('test-run-row').map(cells)).toEqual([
      ['acme-dev/r1', 'armed', 'Pending', 'agent-7@acme', 'check the patch', 'bo@example.org', 'Approve'],
      ['acme-dev/r2', 'armed', '—', ' ANA@example.org', 'check the patch', '—', 'You asked for it; another sovereign-admin approves it.'],
      ['acme-dev/r3', 'armed', 'Succeeded', 'agent-7@acme', 'check the patch', '—', 'The run has ended.'],
      ['acme-dev/r4', 'off', '—', 'agent-7@acme', 'check the patch', '—', 'Its test scope is switched off.'],
      ['acme-dev/r5', 'gone', '—', 'agent-7@acme', 'check the patch', '—', 'Its test scope is gone.'],
    ])
    expect(screen.queryByText('Region')).toBeNull()
  })

  it('approves a run with a body-less POST to its own route, says what follows and reads both lists again', async () => {
    routes['POST /test-runs/acme-dev/r1/approvals'] = ok({ namespace: NS, name: 'r1', scope: 'armed', approved: true, cancelRequested: false })
    await open()
    const before = reads('/k8s/machinerun')
    fireEvent.click(within(rowOf('test-run-row', 'acme-dev/r1')).getByTestId('test-run-approve'))
    expect((await screen.findByTestId('test-scopes-notice')).textContent).toBe("The test run acme-dev/r1 has the approvals it needs; it starts in its scope's window.")
    expect(writes()).toEqual(['POST /test-runs/acme-dev/r1/approvals no-body'])
    await waitFor(() => expect(reads('/k8s/machinerun')).toBeGreaterThan(before))
    routes['POST /test-runs/acme-dev/r1/approvals'] = ok({ namespace: NS, name: 'r1', scope: 'armed', approved: false, cancelRequested: false })
    fireEvent.click(within(rowOf('test-run-row', 'acme-dev/r1')).getByTestId('test-run-approve'))
    await waitFor(() => expect(screen.getByTestId('test-scopes-notice').textContent).toBe('Your approval of the test run acme-dev/r1 is recorded; it waits for more.'))
  })

  it('says each refusal of the approval in a sentence of its own on the row, never the raw detail', async () => {
    const cases: Array<[Reply, string]> = [
      [refusal(409, 'scope-killed', 'raw'), 'The test scope is killed until a sovereign-admin re-arms it.'],
      [refusal(403, 'self-approval', 'raw'), 'You asked for this run; another sovereign-admin approves it.'],
      [refusal(403, 'forbidden', 'raw'), NOT_ALLOWED],
      [refusal(500, 'boom', 'raw'), 'The server answered 500.'],
    ]
    await open()
    for (const [reply, sentence] of cases) {
      routes['POST /test-runs/acme-dev/r1/approvals'] = reply
      fireEvent.click(within(rowOf('test-run-row', 'acme-dev/r1')).getByTestId('test-run-approve'))
      await waitFor(() => expect(within(rowOf('test-run-row', 'acme-dev/r1')).getByTestId('test-run-error').textContent).toBe(sentence))
      expect(screen.queryByTestId('test-scopes-notice')).toBeNull()
    }
    expect(screen.queryByText(/raw/)).toBeNull()
  })

  it("kills a scope after the confirmation with INF-515's route, and keeps it when the confirmation is declined", async () => {
    routes['POST /test-scopes/acme-dev/armed/kill'] = ok({ namespace: NS, name: 'armed', requestedAt: '2026-12-18T10:00:00Z' })
    await open()
    fireEvent.click(within(rowOf('test-scope-row', 'acme-dev/armed')).getByTestId('test-scope-kill'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-test-scope-kill-secondary'))
    expect(screen.queryByTestId('infrastructure-modal-test-scope-kill-primary')).toBeNull()
    expect(writes()).toEqual([])
    fireEvent.click(within(rowOf('test-scope-row', 'acme-dev/armed')).getByTestId('test-scope-kill'))
    fireEvent.click(primary())
    expect((await screen.findByTestId('test-scopes-notice')).textContent).toBe('The kill of the test scope acme-dev/armed was asked for at 2026-12-18 10:00 UTC; its runs stop.')
    expect(writes()).toEqual(['POST /test-scopes/acme-dev/armed/kill no-body'])
    expect(screen.queryByTestId('infrastructure-modal-test-scope-kill-primary')).toBeNull()
  })

  it('keeps the confirmation open with the sentence of a refused kill', async () => {
    routes['POST /test-scopes/acme-dev/armed/kill'] = refusal(404, 'scope-not-found', 'raw')
    await open()
    fireEvent.click(within(rowOf('test-scope-row', 'acme-dev/armed')).getByTestId('test-scope-kill'))
    fireEvent.click(primary())
    expect((await screen.findByTestId('test-scope-kill-error')).textContent).toBe('The test scope is gone.')
    expect(primary()).toBeTruthy()
    expect(screen.queryByTestId('test-scopes-notice')).toBeNull()
  })

  it('offers neither Kill nor Approve, with the reason, to a person who may not approve', async () => {
    for (const set of [() => (who.tier = 'developer'), () => (who.orgScoped = true)]) {
      who.tier = 'admin'
      who.orgScoped = false
      set()
      renderAt('/machine-operations/test-scopes')
      await waitFor(() => expect(screen.getByTestId('test-scopes-reason').textContent).toBe('Approving a test run or killing a test scope needs a sovereign-admin of tier admin or owner.'))
      for (const b of screen.getAllByTestId('test-scope-kill')) {
        expect((b as HTMLButtonElement).disabled).toBe(true)
        expect(b.getAttribute('title')).toBe('Approving a test run or killing a test scope needs a sovereign-admin of tier admin or owner.')
      }
      expect(lastCell(rowOf('test-run-row', 'acme-dev/r1'))).toBe('Approving needs a sovereign-admin of tier admin or owner.')
      expect(screen.queryByTestId('test-run-approve')).toBeNull()
      cleanup()
    }
    routes['GET /whoami'] = refusal(500, 'boom', 'raw')
    renderAt('/machine-operations/test-scopes')
    await waitFor(() => expect(screen.getByTestId('test-scopes-reason').textContent).toMatch(/^Who you are could not be read: /))
    expect(screen.getAllByTestId('test-scope-kill').every((b) => (b as HTMLButtonElement).disabled)).toBe(true)
    expect(writes()).toEqual([])
  })

  it('does not offer Approve to a sovereign-admin the scope does not name', async () => {
    routes['GET /k8s/testscope'] = list(scope('armed', { approvers: ['bo@example.org'] }))
    routes['GET /k8s/machinerun'] = list(R1)
    await open()
    expect(lastCell(rowOf('test-run-row', 'acme-dev/r1'))).toBe('The test scope does not name you among its approvers.')
  })

  it('says when nothing is defined, and when the lists cannot be read offers to read again', async () => {
    routes['GET /k8s/testscope'] = list()
    routes['GET /k8s/machinerun'] = list()
    renderAt('/machine-operations/test-scopes')
    expect((await screen.findByTestId('test-scopes-empty')).textContent).toBe('No test scope is defined.')
    expect(screen.getByTestId('test-runs-empty').textContent).toBe('No test run has been asked for.')
    cleanup()
    routes['GET /k8s/testscope'] = refusal(503, 'x', 'raw')
    renderAt('/machine-operations/test-scopes')
    expect((await screen.findByTestId('test-scopes-error')).textContent).toContain('The test scopes could not be read: The Sovereign cannot be read right now. Try again in a moment.')
    routes['GET /k8s/testscope'] = list(ARMED)
    fireEvent.click(screen.getByTestId('test-scopes-error-retry'))
    expect((await screen.findAllByTestId('test-scope-row')).map((r) => r.getAttribute('data-name'))).toEqual(['acme-dev/armed'])
  })

  it('reads every page of a list', async () => {
    routes['GET /k8s/testscope'] = (q) => (q.get('continue') === 'p2' ? list(OLD) : ok({ items: [ARMED], continue: 'p2' }))
    await open()
    expect(screen.getAllByTestId('test-scope-row').map((r) => r.getAttribute('data-name'))).toEqual(['acme-dev/armed', 'acme-dev/old'])
    expect(calls.filter((c) => c.path === '/k8s/testscope').map((c) => c.query.get('continue')).slice(0, 2)).toEqual([null, 'p2'])
  })

  it('on a Sovereign of more than one cluster shows the Region, joins a run to the scope of its own cluster and writes to that cluster', async () => {
    routes['GET /k8s/testscope'] = list(scope('armed', {}, { cluster: 'c2' }))
    routes['GET /k8s/machinerun'] = list(run('r1', 'armed', {}, { cluster: 'c2' }), run('r9', 'armed', {}, { cluster: 'c3' }))
    routes['POST @c2/test-scopes/acme-dev/armed/kill'] = ok({ namespace: NS, name: 'armed', requestedAt: '2026-12-18T10:00:00Z' })
    routes['POST @c2/test-runs/acme-dev/r1/approvals'] = ok({ namespace: NS, name: 'r1', scope: 'armed', approved: false, cancelRequested: false })
    await open()
    expect(screen.getAllByText('Region').length).toBe(2)
    expect(lastCell(rowOf('test-run-row', 'acme-dev/r9'))).toBe('Its test scope is gone.')
    fireEvent.click(within(rowOf('test-run-row', 'acme-dev/r1')).getByTestId('test-run-approve'))
    await screen.findByTestId('test-scopes-notice')
    fireEvent.click(screen.getByTestId('test-scope-kill'))
    fireEvent.click(primary())
    await waitFor(() => expect(screen.getByTestId('test-scopes-notice').textContent).toContain('The kill of the test scope'))
    expect(writes()).toEqual(['POST @c2/test-runs/acme-dev/r1/approvals no-body', 'POST @c2/test-scopes/acme-dev/armed/kill no-body'])
  })
})

describe('the rules a row mirrors', () => {
  const at = (s: string) => Date.parse(s)
  const k = (spec: Record<string, unknown>, status?: Record<string, unknown>, note?: string) =>
    killState(obj('s', spec, { ...(status ? { status } : {}), ...(note !== undefined ? { annotations: { [KILL_REQUESTED_AT]: note } } : {}) }), NOW)

  it('reads a kill as operations.KillState does', () => {
    expect(k({})).toEqual({ at: null, killed: false, unreadable: false })
    expect(k({}, { killedAt: '2026-12-01T00:00:00Z' })).toEqual({ at: at('2026-12-01T00:00:00Z'), killed: true, unreadable: false })
    expect(k({}, { killedAt: '2026-12-01T00:00:00Z' }, ' 2026-12-02T00:00:00Z ')).toEqual({ at: at('2026-12-02T00:00:00Z'), killed: true, unreadable: false })
    expect(k({}, { killedAt: '2026-12-03T00:00:00Z' }, '2026-12-02T00:00:00Z').at).toBe(at('2026-12-03T00:00:00Z'))
    expect(k({ rearmAfter: '2026-12-10T00:00:00Z' }, { killedAt: '2026-12-01T00:00:00Z' }).killed).toBe(false)
    expect(k({ rearmAfter: '2026-12-20T00:00:00Z' }, { killedAt: '2026-12-01T00:00:00Z' }).killed).toBe(true)
    expect(k({ rearmAfter: '2026-11-20T00:00:00Z' }, { killedAt: '2026-12-01T00:00:00Z' }).killed).toBe(true)
    expect(k({}, undefined, 'soon')).toEqual({ at: NOW, killed: true, unreadable: true })
    expect(k({}, { killedAt: '2026-12-01T00:00:00Z' }, 'soon')).toEqual({ at: at('2026-12-01T00:00:00Z'), killed: true, unreadable: true })
    expect(k({ rearmAfter: '2026-12-10T00:00:00Z' }, { killedAt: '2026-12-01T00:00:00Z' }, 'soon')).toEqual({ at: NOW, killed: true, unreadable: true })
  })

  it('gives the state of a scope in the order the API bars a run', () => {
    expect(scopeState(obj('s', { expiresAt: FAR }), NOW)).toBe('Switched off')
    expect(scopeState(obj('s', { enabled: true, expiresAt: '2000-01-01T00:00:00Z' }, { status: { killedAt: '2026-12-01T00:00:00Z' } }), NOW)).toBe('Killed')
    expect(scopeState(obj('s', { enabled: true }), NOW)).toBe('Expired')
    expect(scopeState(obj('s', { enabled: true, expiresAt: '2026-12-18T12:00:00Z' }), NOW)).toBe('Expired')
    expect(scopeState(obj('s', { enabled: true, expiresAt: '2026-12-18T12:00:01Z' }), NOW)).toBe('Armed')
  })

  it('blocks an approval in the order the approval route refuses', () => {
    const me = { email: 'ana@example.org', approver: true }
    const mine = { requestedBy: 'ana@example.org' }
    expect(approveBlock(run('r', 'armed', mine, { status: { phase: 'Killed' } }), undefined, { ...me, approver: false }, NOW)).toBe('The run has ended.')
    expect(approveBlock(run('r', 'armed', mine, { status: { startedAt: '2026-12-18T11:00:00Z' } }), undefined, me, NOW)).toBe('The run has started.')
    expect(approveBlock(run('r', 'armed', { ...mine, cancelRequested: true }), undefined, { ...me, approver: false }, NOW)).toBe('Its cancellation was asked for.')
    expect(approveBlock(run('r', 'armed', mine), undefined, { ...me, approver: false }, NOW)).toBe('Approving needs a sovereign-admin of tier admin or owner.')
    expect(approveBlock(run('r', 'armed', mine), undefined, me, NOW)).toBe('You asked for it; another sovereign-admin approves it.')
    expect(approveBlock(run('r', 'armed'), undefined, me, NOW)).toBe('Its test scope is gone.')
    expect(approveBlock(run('r', 'armed'), STOPPED, me, NOW)).toBe('Its test scope is killed.')
    expect(approveBlock(run('r', 'armed'), OLD, me, NOW)).toBe('Its test scope is expired.')
    expect(approveBlock(run('r', 'armed'), scope('armed', { approvers: ['bo@example.org'] }), me, NOW)).toBe('The test scope does not name you among its approvers.')
    expect(approveBlock(run('r', 'armed', { approvals: [{ by: 'Ana@Example.org' }] }), ARMED, me, NOW)).toBe('You approved it.')
    expect(approveBlock(run('r', 'armed', { approvals: [{ by: 'bo@example.org' }] }), ARMED, me, NOW)).toBe('')
  })

  it('gives a sentence for a refusal it does not name', () => {
    expect(testRefusal(401, 'x')).toBe(NOT_ALLOWED)
    expect(testRefusal(403, 'x')).toBe(NOT_ALLOWED)
    expect(testRefusal(503, 'x')).toBe('The Sovereign cannot be read right now. Try again in a moment.')
    expect(testRefusal(500, 'x')).toBe('The server answered 500.')
    expect(testRefusal(409, 'approvals-full')).toBe('The test run holds the most approvals it may.')
  })
})
