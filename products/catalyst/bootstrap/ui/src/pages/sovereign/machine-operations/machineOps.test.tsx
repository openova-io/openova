/**
 * machineOps.test.tsx — the route group /machine-operations (INF-490) on a
 * stubbed catalyst-api: the tab strip and the kind each tab reads live, the
 * cells of every tab from the fields of its kind, the Region column of a
 * Sovereign of two regions, the chart's own objects and the copies outside
 * every region folder without a control, the empty and failed states, and the
 * writes behind each action — add (If-Match: absent), edit (the row's own
 * region copy read again just before the save, its change-id sent as If-Match;
 * nothing saved when someone else changed the object or its last change is not
 * applied yet) and remove — with the controls disabled and their reason for a
 * person who may not change the policies; and the template of each tab against
 * the schema of its kind and the release of the content the runner carries.
 * The replies are the routes' own (catalyst-api internal/machines/routes
 * intent.go, the generic k8s list and get).
 */
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { MachineOpsLayout } from './MachineOpsLayout'
import { CHANGE_ID, CHANGED, NOT_ALLOWED, TABS, TRY_AGAIN, nameProblem, type OpsObject } from './machineOps.api'

const who = vi.hoisted(() => ({ email: 'ana@example.org', tier: 'admin', roles: [] as string[], orgScoped: false }))
const dep = vi.hoisted(() => ({ id: 'd1', loading: false }))
// The kinds each list subscribes to, by the tab in its query key.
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
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: dep.id, isLoading: dep.loading }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: who.orgScoped, org: who.orgScoped ? 'acme' : null, loading: false }) }))
vi.mock('@/shared/lib/useSession', () => ({ useSession: () => ({ signedIn: true, email: who.email, sub: 's', tier: who.tier, roles: who.roles, loading: false, refetch: () => {}, signOut: async () => {} }) }))
vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'x.example' },
  detectMode: async () => ({ mode: 'sovereign', sovereignFQDN: 'x.example' }),
}))

/** An object as a region applied it from its folder: the label and the change-id the intent routes write. */
function obj(name: string, spec: Record<string, unknown>, status?: Record<string, unknown>, extra: Partial<OpsObject> = {}): OpsObject {
  const metadata = { name, namespace: 'catalyst-infra', labels: { 'app.kubernetes.io/managed-by': 'flux' }, annotations: { [CHANGE_ID]: 'c0' } }
  return { metadata, spec, ...(status ? { status } : {}), ...extra }
}

const W1 = obj('w1', { timeZone: 'Asia/Muscat', spans: [{ days: ['fr'], start: '22:00', duration: '4h' }] }, { open: true, nextOpen: '2026-12-19T22:00:00Z', nextClose: '2026-12-20T02:00:00Z' })

interface Reply {
  status: number
  body: unknown
  // A reply in plain text instead of JSON, as the generic routes can answer.
  text?: string
}
type Routes = Record<string, Reply | ((body: unknown, query: URLSearchParams) => Reply)>
let routes: Routes
let calls: { method: string; path: string; query: URLSearchParams; body: unknown }[]
// The headers of each call, by the index of the call.
let heads: Headers[]

/**
 * The path of a call after the API base: /k8s/<kind>… of the Sovereign,
 * @<cluster>/k8s/<kind>… of one of its clusters, /machine-ops/<plural>/…, /whoami.
 */
function pathOf(pathname: string): string {
  return pathname
    .replace(/^.*\/v1\/sovereigns\/d1\//, '/')
    .replace(/^.*\/v1\/sovereigns\/([^/]+)\//, '@$1/')
    .replace(/^.*\/v1\/sovereign\/machine-ops\//, '/machine-ops/')
    .replace(/^.*\/v1\/whoami$/, '/whoami')
}

function install() {
  calls = []
  heads = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://h')
      const method = (init?.method ?? 'GET').toUpperCase()
      const path = pathOf(url.pathname)
      const body = init?.body ? JSON.parse(String(init.body)) : undefined
      calls.push({ method, path, query: url.searchParams, body })
      heads.push(new Headers(init?.headers))
      const r = routes[`${method} ${path}`]
      const reply = typeof r === 'function' ? r(body, url.searchParams) : (r ?? { status: 404, body: { error: 'no-route', message: `no route ${method} ${path}` } })
      return reply.text !== undefined
        ? new Response(reply.text, { status: reply.status, headers: { 'Content-Type': 'text/plain' } })
        : new Response(JSON.stringify(reply.body), { status: reply.status, headers: { 'Content-Type': 'application/json' } })
    }),
  )
}

const ok = (body: unknown): Reply => ({ status: 200, body })
const list = (...items: OpsObject[]): Reply => ok({ kind: 'x', cluster: 'sovereign-x.example', items, ageSeconds: 1 })
// The 202 of the intent routes: committed to Git, applied by each region on its next reconcile.
const committed: Reply = { status: 202, body: { changeId: 'c1', commit: '0123456789abcdef0123', state: 'committed', repo: 'catalyst/x', targets: [] } }
const refusal = (status: number, error: string, detail: string): Reply => ({ status, body: { error, detail } })

beforeEach(() => {
  who.email = 'ana@example.org'
  who.tier = 'admin'
  who.roles = []
  who.orgScoped = false
  dep.id = 'd1'
  dep.loading = false
  live.kinds.clear()
  routes = {
    'GET /whoami': () => ok({ email: who.email, tier: who.tier, orgScoped: who.orgScoped, realm_access: { roles: who.roles } }),
    'GET /k8s/maintenancewindow': list(W1),
    'GET /k8s/patchpolicy': list(),
    'GET /k8s/scanpolicy': list(),
    'GET /k8s/hardeningbaseline': list(),
    'GET /k8s/machinerun': list(),
    'GET /k8s/machinesource': list(),
    'GET /k8s/machineworker': list(),
    'GET /k8s/maintenancewindow/catalyst-infra/w1': ok(W1),
  }
  install()
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderAt(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const children = [
    createRoute({ getParentRoute: () => root, path: '/machine-operations', component: () => <MachineOpsLayout tab="windows" /> }),
    createRoute({ getParentRoute: () => root, path: '/machine-operations/patch-policies', component: () => <MachineOpsLayout tab="patch-policies" /> }),
    createRoute({ getParentRoute: () => root, path: '/machine-operations/scan-policies', component: () => <MachineOpsLayout tab="scan-policies" /> }),
    createRoute({ getParentRoute: () => root, path: '/machine-operations/baselines', component: () => <MachineOpsLayout tab="baselines" /> }),
    createRoute({ getParentRoute: () => root, path: '/machine-operations/runs', component: () => <MachineOpsLayout tab="runs" /> }),
    createRoute({ getParentRoute: () => root, path: '/machine-operations/sources', component: () => <MachineOpsLayout tab="sources" /> }),
    createRoute({ getParentRoute: () => root, path: '/machine-operations/workers', component: () => <MachineOpsLayout tab="workers" /> }),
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

const writes = () => calls.filter((c) => c.method !== 'GET')
/** The header h of each write, in order. */
const writeHeader = (h: string) => calls.flatMap((c, i) => (c.method === 'GET' ? [] : [heads[i].get(h)]))
const reads = (path: string) => calls.filter((c) => c.method === 'GET' && c.path === path).length
/** The text of every cell of every row, as the page shows it. */
const rowTexts = () => screen.getAllByTestId('machine-ops-row').map((tr) => [...tr.querySelectorAll('td')].map((td) => td.textContent))
const headTexts = () => [...screen.getByTestId('machine-ops-table').querySelectorAll('th')].map((th) => th.textContent)
const primary = () => screen.getByTestId('infrastructure-modal-machine-ops-spec-primary')
const specText = () => screen.getByTestId('machine-ops-spec-text') as HTMLTextAreaElement

describe('the route group /machine-operations', () => {
  it('has one tab strip whose tabs move to their own address, each list read live on its own kind in the namespace of the Blueprint', async () => {
    const router = renderAt('/machine-operations')
    expect((await screen.findByTestId('machine-ops-tab-windows')).getAttribute('aria-selected')).toBe('true')
    await screen.findByTestId('machine-ops-table')
    const steps: Array<[string, string, string]> = [
      ['patch-policies', '/machine-operations/patch-policies', 'No patch policy is defined.'],
      ['scan-policies', '/machine-operations/scan-policies', 'No scan policy is defined.'],
      ['baselines', '/machine-operations/baselines', 'No hardening baseline is defined.'],
      ['runs', '/machine-operations/runs', 'No run has been started.'],
      ['sources', '/machine-operations/sources', 'No machine source is defined.'],
      ['workers', '/machine-operations/workers', 'No machine joins this Sovereign as a worker.'],
    ]
    for (const [tab, path, empty] of steps) {
      fireEvent.click(screen.getByTestId(`machine-ops-tab-${tab}`))
      await waitFor(() => expect(router.state.location.pathname).toBe(path))
      expect((await screen.findByTestId('machine-ops-empty')).textContent).toBe(empty)
      expect(screen.getByTestId(`machine-ops-tab-${tab}`).getAttribute('aria-selected')).toBe('true')
      expect(screen.getByTestId('machine-ops-tab-windows').getAttribute('aria-selected')).toBe('false')
    }
    expect(Object.fromEntries(live.kinds)).toEqual({
      windows: ['maintenancewindow'],
      'patch-policies': ['patchpolicy'],
      'scan-policies': ['scanpolicy'],
      baselines: ['hardeningbaseline'],
      runs: ['machinerun'],
      sources: ['machinesource'],
      workers: ['machineworker'],
    })
    const listed = calls.filter((c) => c.path === '/k8s/scanpolicy')
    expect(listed.length).toBeGreaterThan(0)
    expect(listed.map((c) => [c.query.get('namespace'), c.query.get('limit')])).toEqual(listed.map(() => ['catalyst-infra', '5000']))
  })

  it('says no Sovereign is selected, and reads nothing, when the page has none', async () => {
    dep.id = ''
    renderAt('/machine-operations')
    expect((await screen.findByTestId('machine-ops-no-sovereign')).textContent).toBe('No Sovereign is selected.')
    expect(calls.filter((c) => c.path.startsWith('/k8s/'))).toEqual([])
    cleanup()
    dep.loading = true
    renderAt('/machine-operations')
    expect((await screen.findByTestId('machine-ops-loading')).textContent).toBe('Reading the Sovereign…')
  })
})

describe('the cells of each tab', () => {
  const cases: Array<{ entry: string; route: string; items: OpsObject[]; head: string[]; rows: string[][] }> = [
    {
      entry: '/machine-operations',
      route: 'GET /k8s/maintenancewindow',
      items: [
        obj('w3', { timeZone: '' }),
        obj('w2', { timeZone: 'UTC' }, { open: false, nextOpen: '2026-12-26T02:00:00Z' }),
        W1,
      ],
      head: ['Name', 'Time zone', 'Open', 'Next open', 'Next close', ''],
      rows: [
        ['w1', 'Asia/Muscat', 'open', '2026-12-19 22:00 UTC', '2026-12-20 02:00 UTC', 'EditRemove'],
        ['w2', 'UTC', 'closed', '2026-12-26 02:00 UTC', '—', 'EditRemove'],
        ['w3', '—', '—', '—', '—', 'EditRemove'],
      ],
    },
    {
      entry: '/machine-operations/patch-policies',
      route: 'GET /k8s/patchpolicy',
      items: [
        obj('p2', { windowRef: { name: 'w1' } }),
        obj('p1', { windowRef: { name: 'w1' }, suspended: true }, { currentRing: 'canary', lastRunName: 'p1-x7' }),
        obj('p3', { windowRef: { name: 'w1' }, suspended: 'true' }),
      ],
      head: ['Name', 'Window', 'Suspended', 'Current ring', 'Last run', ''],
      rows: [
        ['p1', 'w1', 'yes', 'canary', 'p1-x7', 'EditRemove'],
        ['p2', 'w1', 'no', '—', '—', 'EditRemove'],
        ['p3', 'w1', 'no', '—', '—', 'EditRemove'],
      ],
    },
    {
      entry: '/machine-operations/scan-policies',
      route: 'GET /k8s/scanpolicy',
      items: [obj('s2', { profiles: [] }), obj('s1', { profiles: ['inventory', 'cis'], schedule: '0 3 * * *' }, { nextScheduleAt: '2026-12-18T03:00:00Z', lastRunName: 's1-a' })],
      head: ['Name', 'Profiles', 'Schedule', 'Next scan', 'Last run', ''],
      rows: [
        ['s1', 'inventory, cis', '0 3 * * *', '2026-12-18 03:00 UTC', 's1-a', 'EditRemove'],
        ['s2', '—', '—', '—', '—', 'EditRemove'],
      ],
    },
    {
      entry: '/machine-operations/baselines',
      route: 'GET /k8s/hardeningbaseline',
      items: [obj('b1', { content: { source: 'complianceascode', release: '0.1.82' }, profiles: [{ osFamily: 'ubuntu' }, { osFamily: 'rhel' }] }), obj('b2', {})],
      head: ['Name', 'Content', 'Release', 'Profiles', ''],
      rows: [
        ['b1', 'complianceascode', '0.1.82', '2', 'EditRemove'],
        ['b2', '—', '—', '—', 'EditRemove'],
      ],
    },
    {
      entry: '/machine-operations/runs',
      route: 'GET /k8s/machinerun',
      items: [obj('r1', { kind: 'patch', policyRef: { name: 'p1' } }, { phase: 'Running', startedAt: '2026-12-17T08:05:00Z' }), obj('r0', { kind: 'scan', policyRef: { name: 's1' } }, { phase: 'Succeeded', startedAt: '2026-12-16T03:00:00Z', finishedAt: '2026-12-16T03:20:00Z' })],
      head: ['Name', 'Kind', 'Policy', 'Phase', 'Started', 'Finished'],
      rows: [
        ['r0', 'scan', 's1', 'Succeeded', '2026-12-16 03:00 UTC', '2026-12-16 03:20 UTC'],
        ['r1', 'patch', 'p1', 'Running', '2026-12-17 08:05 UTC', '—'],
      ],
    },
    {
      entry: '/machine-operations/sources',
      route: 'GET /k8s/machinesource',
      items: [
        obj('src2', { type: 'declared' }, { conditions: [{ type: 'Ready', status: 'True', reason: 'Enumerated' }] }),
        obj('src1', { type: 'cloud-account' }, { conditions: [{ type: 'Other', status: 'True' }, { type: 'Ready', status: 'False', reason: 'CredentialsMissing' }], lastEnumeration: { sightings: 7 } }),
        obj('src3', { type: 'nodes' }, { conditions: [{ type: 'Ready', status: 'Unknown' }], lastEnumeration: { sightings: 0 } }),
      ],
      head: ['Name', 'Type', 'Ready', 'Sightings', ''],
      rows: [
        ['src1', 'cloud-account', 'not ready: CredentialsMissing', '7', 'EditRemove'],
        ['src2', 'declared', 'ready', '—', 'EditRemove'],
        ['src3', 'nodes', 'unknown', '0', 'EditRemove'],
      ],
    },
    {
      entry: '/machine-operations/workers',
      route: 'GET /k8s/machineworker',
      items: [
        obj('arm-1', { machineRef: { namespace: 'catalyst-infra', name: 'rack-7' } }, { phase: 'Refused', facts: { architecture: 'riscv64' }, conditions: [{ type: 'Ready', status: 'False', reason: 'ArchitectureNotSupported', message: 'the machine is riscv64' }] }),
        obj('arm-2', { machineRef: { namespace: 'catalyst-infra', name: 'rack-8' } }),
      ],
      head: ['Name', 'Machine', 'Architecture', 'Phase', 'State', ''],
      rows: [
        ['arm-1', 'rack-7', 'riscv64', 'Refused', 'the machine is riscv64', 'EditRemove'],
        ['arm-2', 'rack-8', '—', '—', '—', 'EditRemove'],
      ],
    },
  ]
  for (const c of cases) {
    it(`shows ${c.entry} one row per object, by name, from the fields of its kind`, async () => {
      routes[c.route] = list(...c.items)
      renderAt(c.entry)
      await screen.findByTestId('machine-ops-table')
      expect(headTexts()).toEqual(c.head)
      expect(rowTexts()).toEqual(c.rows)
    })
  }

  it('reads every page of a list and keeps only the namespace of the Blueprint', async () => {
    routes['GET /k8s/maintenancewindow'] = (_b, q) =>
      q.get('continue') === 'p2'
        ? list(obj('w2', { timeZone: 'UTC' }))
        : ok({ items: [W1, { ...obj('stray', { timeZone: 'UTC' }), metadata: { name: 'stray', namespace: 'default' } }], continue: 'p2' })
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    expect(rowTexts().map((r) => r[0])).toEqual(['w1', 'w2'])
  })

  it('shows the copy each region holds, with its region, when more than one cluster answered', async () => {
    routes['GET /k8s/maintenancewindow'] = ok({
      kind: 'maintenancewindow',
      items: [
        { ...obj('w2', { timeZone: 'UTC' }, { open: true }), cluster: '1c56518035a83e03-me-east-215-b-1' },
        { ...obj('w1', { timeZone: 'UTC' }, { open: false }), cluster: '1c56518035a83e03-me-east-215-b-1' },
        { ...obj('w1', { timeZone: 'UTC' }, { open: true }), cluster: 'sovereign-x.example' },
      ],
      clusters: ['sovereign-x.example', '1c56518035a83e03-me-east-215-b-1'],
    })
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    expect(headTexts()).toEqual(['Name', 'Time zone', 'Open', 'Next open', 'Next close', 'Region', ''])
    expect(rowTexts()).toEqual([
      ['w1', 'UTC', 'closed', '—', '—', 'me-east-215-b-1', 'EditRemove'],
      ['w1', 'UTC', 'open', '—', '—', 'primary', 'EditRemove'],
      ['w2', 'UTC', 'open', '—', '—', 'me-east-215-b-1', 'EditRemove'],
    ])
  })

  it('shows the objects of the chart, and a copy no region folder holds, without a control', async () => {
    routes['GET /k8s/hardeningbaseline'] = list(
      { ...obj('nodes', { profiles: [] }), metadata: { name: 'nodes', namespace: 'catalyst-infra', labels: { 'app.kubernetes.io/managed-by': 'Helm' } } },
      // What the intent routes commit: Flux applies it with the change-id of the change.
      obj('mine', { profiles: [] }),
      // Applied by hand: no change-id, so the routes hold no file of it to change.
      { ...obj('hand', { profiles: [] }), metadata: { name: 'hand', namespace: 'catalyst-infra' } },
    )
    renderAt('/machine-operations/baselines')
    await screen.findByTestId('machine-ops-table')
    expect(rowTexts()).toEqual([
      ['hand', '—', '—', '0', 'Not in a region folder'],
      ['mine', '—', '—', '0', 'EditRemove'],
      ['nodes', '—', '—', '0', 'Set by the chart'],
    ])
    for (const name of ['nodes', 'hand']) {
      const row = screen.getAllByTestId('machine-ops-row').find((r) => r.getAttribute('data-name') === name)!
      expect(within(row).queryByTestId('machine-ops-edit')).toBeNull()
      expect(within(row).queryByTestId('machine-ops-remove')).toBeNull()
    }
  })

  it('reads runs only: no add, no action column, and says what starts a run', async () => {
    routes['GET /k8s/machinerun'] = list(obj('r1', { kind: 'patch', policyRef: { name: 'p1' } }))
    renderAt('/machine-operations/runs')
    await screen.findByTestId('machine-ops-table')
    expect(screen.queryByTestId('machine-ops-add')).toBeNull()
    expect(screen.queryByTestId('machine-ops-edit')).toBeNull()
    expect(screen.getByTestId('machine-ops-read-only').textContent).toBe('A run is started by its policy.')
  })

  it('says a read failed without the raw reply, and reads again', async () => {
    routes['GET /k8s/maintenancewindow'] = { status: 503, text: 'k8scache disabled', body: null }
    renderAt('/machine-operations')
    const failed = (await screen.findByTestId('machine-ops-error')).textContent ?? ''
    expect(failed).toBe('The list could not be read: The server answered 503.Read again')
    const before = reads('/k8s/maintenancewindow')
    routes['GET /k8s/maintenancewindow'] = list(W1)
    fireEvent.click(screen.getByTestId('machine-ops-error-retry'))
    await screen.findByTestId('machine-ops-table')
    expect(rowTexts().map((r) => r[0])).toEqual(['w1'])
    expect(reads('/k8s/maintenancewindow')).toBeGreaterThan(before)
  })
})

describe('who may change the policies', () => {
  it('disables every control, with the reason, for a person who is not a sovereign-admin of tier admin or owner', async () => {
    who.tier = 'developer'
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    expect((await screen.findByTestId('machine-ops-add-reason')).textContent).toBe('Changing a maintenance window needs a sovereign-admin of tier admin or owner.')
    expect((screen.getByTestId('machine-ops-add') as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByTestId('machine-ops-edit') as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByTestId('machine-ops-remove') as HTMLButtonElement).disabled).toBe(true)
  })

  it('treats a session of an Organization as no sovereign-admin, and the realm role catalyst-owner as one', async () => {
    who.orgScoped = true
    renderAt('/machine-operations/patch-policies')
    expect((await screen.findByTestId('machine-ops-add-reason')).textContent).toBe('Changing a patch policy needs a sovereign-admin of tier admin or owner.')
    cleanup()
    who.orgScoped = false
    who.tier = 'viewer'
    who.roles = ['catalyst-owner']
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    await waitFor(() => expect((screen.getByTestId('machine-ops-add') as HTMLButtonElement).disabled).toBe(false))
    expect((screen.getByTestId('machine-ops-edit') as HTMLButtonElement).disabled).toBe(false)
    expect(screen.queryByTestId('machine-ops-add-reason')).toBeNull()
  })

  it('says who you are could not be read, and offers nothing, when /whoami fails', async () => {
    routes['GET /whoami'] = { status: 401, body: { error: 'unauthenticated' } }
    renderAt('/machine-operations')
    expect((await screen.findByTestId('machine-ops-add-reason')).textContent).toBe('Who you are could not be read: Your session has expired: sign in again.')
    expect((screen.getByTestId('machine-ops-add') as HTMLButtonElement).disabled).toBe(true)
  })
})

describe('add', () => {
  it('starts from the template of the tab and writes the spec into every region with If-Match: absent', async () => {
    let lists = 0
    routes['GET /k8s/maintenancewindow'] = () => {
      lists++
      return list(W1)
    }
    routes['PUT /machine-ops/maintenancewindows/catalyst-infra/nightly'] = committed
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    await waitFor(() => expect((screen.getByTestId('machine-ops-add') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-add'))
    expect(JSON.parse(specText().value)).toEqual({ timeZone: 'UTC', spans: [{ days: ['sa'], start: '02:00', duration: '4h' }] })
    expect(screen.getByTestId('machine-ops-spec-hint').textContent).toBe('A span opens on its days at its start, in the time zone, for its duration.')
    fireEvent.change(screen.getByTestId('machine-ops-spec-name'), { target: { value: '  nightly ' } })
    fireEvent.change(specText(), { target: { value: '{"timeZone":"Asia/Muscat","spans":[{"days":["th"],"start":"23:00","duration":"3h"}]}' } })
    const before = lists
    fireEvent.click(primary())
    expect((await screen.findByTestId('machine-ops-notice')).textContent).toBe('Committed as 0123456789ab. Each region applies it on its next reconcile.')
    expect(writes().map((w) => [w.method, w.path, w.body])).toEqual([
      ['PUT', '/machine-ops/maintenancewindows/catalyst-infra/nightly', { timeZone: 'Asia/Muscat', spans: [{ days: ['th'], start: '23:00', duration: '3h' }] }],
    ])
    expect(writeHeader('If-Match')).toEqual(['absent'])
    expect(screen.queryByTestId('infrastructure-modal-machine-ops-spec')).toBeNull()
    await waitFor(() => expect(lists).toBeGreaterThan(before))
  })

  it('writes nothing while the name or the spec is wrong, and says what is wrong', async () => {
    renderAt('/machine-operations/sources')
    await screen.findByTestId('machine-ops-empty')
    await waitFor(() => expect((screen.getByTestId('machine-ops-add') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-add'))
    expect(JSON.parse(specText().value)).toEqual({ type: 'declared' })
    fireEvent.change(specText(), { target: { value: '[1]' } })
    fireEvent.click(primary())
    expect([...screen.getByTestId('machine-ops-spec-problems').querySelectorAll('li')].map((li) => li.textContent)).toEqual([
      'Give the object a name.',
      'The spec is one JSON object.',
    ])
    fireEvent.change(screen.getByTestId('machine-ops-spec-name'), { target: { value: 'Rack_7' } })
    fireEvent.change(specText(), { target: { value: '{"type":' } })
    expect([...screen.getByTestId('machine-ops-spec-problems').querySelectorAll('li')].map((li) => li.textContent)[0]).toBe(
      'A name holds lower-case letters, digits, "-" and ".", and starts and ends with a letter or a digit.',
    )
    expect(screen.getByTestId('machine-ops-spec-problems').textContent).toContain('The spec is not JSON: ')
    fireEvent.click(primary())
    fireEvent.change(specText(), { target: { value: '{"type":"declared"}' } })
    expect([...screen.getByTestId('machine-ops-spec-problems').querySelectorAll('li')].map((li) => li.textContent)).toEqual([
      'A name holds lower-case letters, digits, "-" and ".", and starts and ends with a letter or a digit.',
    ])
    fireEvent.click(primary())
    await new Promise((r) => setTimeout(r, 20))
    expect(writes()).toEqual([])
  })

  it('takes a name of the rule of the cluster: lower-case labels joined by ".", at most 253 characters', () => {
    const named = (...sizes: number[]) => sizes.map((n) => 'a'.repeat(n)).join('.')
    expect(named(63, 63, 63, 61)).toHaveLength(253)
    expect(nameProblem(named(63, 63, 63, 61))).toBe('')
    expect(nameProblem(named(63, 63, 63, 62))).toBe('A name has at most 253 characters.')
    for (const ok of ['a', 'rack-7', 'rack.7', '0a.b-1']) expect(nameProblem(ok)).toBe('')
    for (const bad of ['-a', 'a-', '.a', 'a.', 'a..b', 'a.-b', 'Rack', 'rack_7', 'rack 7']) {
      expect(nameProblem(bad)).toBe('A name holds lower-case letters, digits, "-" and ".", and starts and ends with a letter or a digit.')
    }
    expect(nameProblem('')).toBe('Give the object a name.')
  })

  it('never replaces an object that exists, applied or only committed: the 409 of If-Match absent says to edit it from its row', async () => {
    const conflict: Reply = { status: 409, body: { message: 'the file changed', error: 'conflict', currentRevision: 'abc' } }
    routes['PUT /machine-ops/maintenancewindows/catalyst-infra/w1'] = conflict
    // w9 is in a region folder of Git and not yet in any cluster: the list does not show it.
    routes['PUT /machine-ops/maintenancewindows/catalyst-infra/w9'] = conflict
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    expect(rowTexts().map((r) => r[0])).toEqual(['w1'])
    await waitFor(() => expect((screen.getByTestId('machine-ops-add') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-add'))
    for (const name of ['w1', 'w9']) {
      fireEvent.change(screen.getByTestId('machine-ops-spec-name'), { target: { value: name } })
      fireEvent.click(primary())
      await waitFor(() =>
        expect(screen.getByTestId('machine-ops-spec-failed').textContent).toBe(`A maintenance window ${name} exists, or is committed and not yet applied: edit it from its row.`),
      )
    }
    expect(writes().map((w) => w.path)).toEqual(['/machine-ops/maintenancewindows/catalyst-infra/w1', '/machine-ops/maintenancewindows/catalyst-infra/w9'])
    expect(writeHeader('If-Match')).toEqual(['absent', 'absent'])
    expect(screen.queryByTestId('machine-ops-notice')).toBeNull()
  })

  it('says a region still removes the earlier object of the name, in its own sentence, and to try again when a region cluster is not read', async () => {
    const still = 'the earlier MachineSource catalyst-infra/rack-7 of this name is still being removed in region t1-me-east-215-b; try again when it is gone'
    const answers: Reply[] = [
      { status: 409, body: { error: 'still-removing', detail: still, region: 't1-me-east-215-b' } },
      refusal(503, 'region-not-read', 'the region clusters could not be read: cluster t1-me-east-215-b: secret detail'),
    ]
    let n = 0
    routes['PUT /machine-ops/machinesources/catalyst-infra/rack-7'] = () => answers[n++]
    renderAt('/machine-operations/sources')
    await screen.findByTestId('machine-ops-empty')
    await waitFor(() => expect((screen.getByTestId('machine-ops-add') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-add'))
    fireEvent.change(screen.getByTestId('machine-ops-spec-name'), { target: { value: 'rack-7' } })
    for (const sentence of [still, TRY_AGAIN]) {
      const writesBefore = writes().length
      fireEvent.click(primary())
      await waitFor(() => expect(writes().length).toBe(writesBefore + 1))
      await waitFor(() => expect(screen.getByTestId('machine-ops-spec-failed').textContent).toBe(sentence))
    }
    expect(writeHeader('If-Match')).toEqual(['absent', 'absent'])
    expect(screen.queryByTestId('machine-ops-notice')).toBeNull()
  })

  it('shows the fields the schema of the kind refuses, and the route detail of a caller mistake, never another raw reply', async () => {
    const answers: Reply[] = [
      {
        status: 422,
        body: {
          message: 'schema',
          error: 'schema-invalid',
          fields: [{ path: 'spec.spans[0].duration', message: 'must match ^[0-9]+h$' }, { path: 3, message: 'not a path' }, { path: 'spec.timeZone', message: 'Required value' }, { path: 'spec.spans' }],
        },
      },
      refusal(422, 'reserved-label-key', 'the label key machines.openova.io/managed is reserved'),
      refusal(422, 'invalid-name', ' the name must be a DNS-1123 subdomain\n'),
      refusal(409, 'chart-default', '  '),
      refusal(403, 'forbidden', 'the machine operations policies are changed by a sovereign-admin of tier admin or owner'),
      { status: 503, body: { message: 'not applied', error: 'intent-not-ready' } },
      refusal(422, 'reference-missing', 'windowRef.name names MaintenanceWindow catalyst-infra/w7, which the region folders me-east-215-b do not hold; set it first'),
      refusal(503, 'intent-unavailable', 'list deployments: secret detail'),
      { status: 500, body: { message: 'git push: secret detail', error: 'intent-failed' } },
      refusal(503, 'git-unavailable', 'dial tcp: secret detail'),
    ]
    let n = 0
    routes['PUT /machine-ops/maintenancewindows/catalyst-infra/nightly'] = () => answers[n++]
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    await waitFor(() => expect((screen.getByTestId('machine-ops-add') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-add'))
    fireEvent.change(screen.getByTestId('machine-ops-spec-name'), { target: { value: 'nightly' } })
    const want = [
      'The spec does not match the schema of the kind: spec.spans[0].duration: must match ^[0-9]+h$; spec.timeZone: Required value.',
      'the label key machines.openova.io/managed is reserved',
      'the name must be a DNS-1123 subdomain',
      'The server answered 409.',
      NOT_ALLOWED,
      TRY_AGAIN,
      'windowRef.name names MaintenanceWindow catalyst-infra/w7, which the region folders me-east-215-b do not hold; set it first',
      TRY_AGAIN,
      'The server answered 500.',
      TRY_AGAIN,
    ]
    for (const sentence of want) {
      const writesBefore = writes().length
      fireEvent.click(primary())
      await waitFor(() => expect(writes().length).toBe(writesBefore + 1))
      await waitFor(() => expect(screen.getByTestId('machine-ops-spec-failed').textContent).toBe(sentence))
    }
  })
})

describe('edit', () => {
  async function openEdit() {
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    await waitFor(() => expect((screen.getByTestId('machine-ops-edit') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-edit'))
    await waitFor(() => expect(JSON.parse(specText().value)).toEqual(W1.spec))
  }

  it('starts from the spec the Sovereign holds, reads it again just before the save and writes the changed spec on the change-id it read', async () => {
    routes['PUT /machine-ops/maintenancewindows/catalyst-infra/w1'] = committed
    await openEdit()
    expect(screen.getByTestId('infrastructure-modal-machine-ops-spec-title').textContent).toBe('Edit maintenance window w1')
    expect(screen.queryByTestId('machine-ops-spec-name')).toBeNull()
    fireEvent.change(specText(), { target: { value: '{"timeZone":"UTC","spans":[{"days":["fr"],"start":"22:00","duration":"4h"}]}' } })
    const before = reads('/k8s/maintenancewindow/catalyst-infra/w1')
    fireEvent.click(primary())
    expect((await screen.findByTestId('machine-ops-notice')).textContent).toBe('Committed as 0123456789ab. Each region applies it on its next reconcile.')
    expect(reads('/k8s/maintenancewindow/catalyst-infra/w1')).toBe(before + 1)
    expect(writes().map((w) => [w.method, w.path, w.body])).toEqual([
      ['PUT', '/machine-ops/maintenancewindows/catalyst-infra/w1', { timeZone: 'UTC', spans: [{ days: ['fr'], start: '22:00', duration: '4h' }] }],
    ])
    expect(writeHeader('If-Match')).toEqual(['c0'])
  })

  it('saves nothing when someone else changed the object since the dialog opened, or its last change is not applied, and says so', async () => {
    routes['PUT /machine-ops/maintenancewindows/catalyst-infra/w1'] = committed
    await openEdit()
    // The keys in another order are the same spec; a changed value is not.
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = ok(obj('w1', { spans: [{ duration: '4h', start: '22:00', days: ['fr'] }], timeZone: 'Asia/Muscat' }))
    fireEvent.change(specText(), { target: { value: '{"timeZone":"UTC","spans":[]}' } })
    fireEvent.click(primary())
    await waitFor(() => expect(writes().length).toBe(1))
    cleanup()
    calls.length = 0
    heads.length = 0
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = ok(W1)
    await openEdit()
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = ok(obj('w1', { timeZone: 'Europe/Berlin', spans: [] }))
    fireEvent.change(specText(), { target: { value: '{"timeZone":"UTC","spans":[]}' } })
    fireEvent.click(primary())
    expect((await screen.findByTestId('machine-ops-spec-failed')).textContent).toBe(CHANGED)
    expect(writes()).toEqual([])
    cleanup()
    calls.length = 0
    heads.length = 0
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = ok(W1)
    await openEdit()
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = { status: 404, body: { error: 'resource-not-found' } }
    fireEvent.click(primary())
    expect((await screen.findByTestId('machine-ops-spec-failed')).textContent).toBe(CHANGED)
    expect(writes()).toEqual([])
    // A copy without a change-id was not applied from a region folder: the edit has nothing to match.
    cleanup()
    calls.length = 0
    heads.length = 0
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = ok(W1)
    await openEdit()
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = ok({ ...W1, metadata: { name: 'w1', namespace: 'catalyst-infra' } })
    fireEvent.click(primary())
    expect((await screen.findByTestId('machine-ops-spec-failed')).textContent).toBe(CHANGED)
    expect(writes()).toEqual([])
    // The region shows the spec the dialog opened with, and Git holds a change it has not applied:
    // the route compares the change-id with every region folder and refuses.
    cleanup()
    calls.length = 0
    heads.length = 0
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = ok(W1)
    routes['PUT /machine-ops/maintenancewindows/catalyst-infra/w1'] = { status: 409, body: { message: 'the file changed', error: 'conflict', currentRevision: 'c2' } }
    await openEdit()
    fireEvent.change(specText(), { target: { value: '{"timeZone":"UTC","spans":[]}' } })
    fireEvent.click(primary())
    expect((await screen.findByTestId('machine-ops-spec-failed')).textContent).toBe(CHANGED)
    expect(writes().map((w) => w.path)).toEqual(['/machine-ops/maintenancewindows/catalyst-infra/w1'])
    expect(writeHeader('If-Match')).toEqual(['c0'])
    expect(screen.queryByTestId('machine-ops-notice')).toBeNull()
  })

  it('edits the copy of the row it was opened from: a region of its own reads its own cluster and sends its own change-id', async () => {
    const B = '1c56518035a83e03-me-east-215-b-1'
    const W1B = { ...obj('w1', { timeZone: 'Asia/Dubai', spans: [] }, { open: false }), metadata: { name: 'w1', namespace: 'catalyst-infra', labels: { 'app.kubernetes.io/managed-by': 'flux' }, annotations: { [CHANGE_ID]: 'cb' } } }
    routes['GET /k8s/maintenancewindow'] = ok({
      kind: 'maintenancewindow',
      items: [{ ...W1B, cluster: B }, { ...W1, cluster: 'sovereign-x.example' }],
      clusters: ['sovereign-x.example', B],
    })
    routes[`GET @${B}/k8s/maintenancewindow/catalyst-infra/w1`] = ok(W1B)
    routes['PUT /machine-ops/maintenancewindows/catalyst-infra/w1'] = committed
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    const row = screen.getAllByTestId('machine-ops-row').find((r) => r.textContent?.includes('me-east-215-b-1'))!
    await waitFor(() => expect((within(row).getByTestId('machine-ops-edit') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(within(row).getByTestId('machine-ops-edit'))
    await waitFor(() => expect(JSON.parse(specText().value)).toEqual(W1B.spec))
    fireEvent.change(specText(), { target: { value: '{"timeZone":"UTC","spans":[]}' } })
    fireEvent.click(primary())
    expect((await screen.findByTestId('machine-ops-notice')).textContent).toBe('Committed as 0123456789ab. Each region applies it on its next reconcile.')
    expect(reads(`@${B}/k8s/maintenancewindow/catalyst-infra/w1`)).toBe(2)
    expect(reads('/k8s/maintenancewindow/catalyst-infra/w1')).toBe(0)
    expect(writeHeader('If-Match')).toEqual(['cb'])
  })

  it('says the object could not be read when its first read fails, and offers no save', async () => {
    routes['GET /k8s/maintenancewindow/catalyst-infra/w1'] = { status: 403, body: { error: 'forbidden' } }
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    await waitFor(() => expect((screen.getByTestId('machine-ops-edit') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-edit'))
    expect((await screen.findByTestId('machine-ops-spec-read-failed')).textContent).toBe(`The maintenance window could not be read: ${NOT_ALLOWED}`)
    expect((primary() as HTMLButtonElement).disabled).toBe(true)
  })
})

describe('remove', () => {
  it('removes the object from every region, and shows a refusal in place: a window a policy names stays', async () => {
    let n = 0
    routes['DELETE /machine-ops/maintenancewindows/catalyst-infra/w1'] = () =>
      n++ === 0 ? refusal(409, 'referenced', 'the maintenance window w1 is named by patchpolicies/nightly') : committed
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    await waitFor(() => expect((screen.getByTestId('machine-ops-remove') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-remove'))
    expect(screen.getByTestId('infrastructure-modal-machine-ops-remove-title').textContent).toBe('Remove maintenance window w1')
    fireEvent.click(screen.getByTestId('infrastructure-modal-machine-ops-remove-primary'))
    expect((await screen.findByTestId('machine-ops-remove-failed')).textContent).toBe('the maintenance window w1 is named by patchpolicies/nightly')
    expect(screen.queryByTestId('machine-ops-notice')).toBeNull()
    fireEvent.click(screen.getByTestId('infrastructure-modal-machine-ops-remove-primary'))
    expect((await screen.findByTestId('machine-ops-notice')).textContent).toBe('Committed as 0123456789ab. Each region applies it on its next reconcile.')
    expect(writes().map((w) => [w.method, w.path])).toEqual([
      ['DELETE', '/machine-ops/maintenancewindows/catalyst-infra/w1'],
      ['DELETE', '/machine-ops/maintenancewindows/catalyst-infra/w1'],
    ])
    expect(screen.queryByTestId('infrastructure-modal-machine-ops-remove')).toBeNull()
  })

  it('says no region folder holds the object when the route answers 404 not-found, and commits nothing', async () => {
    routes['DELETE /machine-ops/maintenancewindows/catalyst-infra/w1'] = refusal(404, 'not-found', 'no region folder holds MaintenanceWindow catalyst-infra/w1')
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    await waitFor(() => expect((screen.getByTestId('machine-ops-remove') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-remove'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-machine-ops-remove-primary'))
    expect((await screen.findByTestId('machine-ops-remove-failed')).textContent).toBe('no region folder holds MaintenanceWindow catalyst-infra/w1')
    expect(screen.queryByTestId('machine-ops-notice')).toBeNull()
    expect(writes().map((w) => [w.method, w.path])).toEqual([['DELETE', '/machine-ops/maintenancewindows/catalyst-infra/w1']])
  })

  it('says a commit without a revision is committed all the same', async () => {
    routes['DELETE /machine-ops/maintenancewindows/catalyst-infra/w1'] = { status: 202, body: { changeId: 'c1', commit: '', state: 'committed' } }
    renderAt('/machine-operations')
    await screen.findByTestId('machine-ops-table')
    await waitFor(() => expect((screen.getByTestId('machine-ops-remove') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('machine-ops-remove'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-machine-ops-remove-primary'))
    expect((await screen.findByTestId('machine-ops-notice')).textContent).toBe('Committed. Each region applies it on its next reconcile.')
  })
})

describe('the templates an add starts from', () => {
  // The repository root: vitest runs in products/catalyst/bootstrap/ui.
  const ROOT = join(process.cwd(), '..', '..', '..', '..')

  interface Schema {
    type?: string
    format?: string
    properties?: Record<string, Schema>
    additionalProperties?: Schema | boolean
    items?: Schema
    required?: string[]
    enum?: unknown[]
    pattern?: string
    minItems?: number
    maxItems?: number
    minLength?: number
    maxLength?: number
    minimum?: number
    maximum?: number
    maxProperties?: number
    'x-kubernetes-list-type'?: string
    'x-kubernetes-list-map-keys'?: string[]
    'x-kubernetes-validations'?: { rule: string; message?: string }[]
  }
  const schemas = JSON.parse(readFileSync(join(ROOT, 'products', 'catalyst', 'bootstrap', 'api', 'internal', 'intent', 'crds', 'schemas.json'), 'utf8')) as Record<string, { properties: { spec: Schema } }>

  type O = Record<string, unknown>
  const keysOf = (v: unknown) => Object.keys((v ?? {}) as O)
  const listOf = (v: unknown) => (Array.isArray(v) ? (v as unknown[]) : [])
  /** A Go duration in minutes: 4h, 30m, 1h30m, 90s. */
  const UNIT: Record<string, number> = { h: 60, m: 1, s: 1 / 60, ms: 1 / 60000 }
  const minutes = (d: string) => {
    let m = 0
    for (const [, n, u] of d.matchAll(/([0-9.]+)(h|ms|m|s)/g)) m += Number(n) * UNIT[u]
    return m
  }
  /**
   * Each CEL rule of the machine kinds, as the apiserver judges it. A rule the
   * schema carries that is not here fails the test: the mirror never lags the CRDs.
   */
  const CEL: Record<string, (self: unknown) => boolean> = {
    "self.type != 'cloud-account' || (has(self.provider) && self.provider != '' && has(self.cloudRegion) && self.cloudRegion != '')": (s) =>
      (s as O).type !== 'cloud-account' || (!!(s as O).provider && !!(s as O).cloudRegion),
    "self.type != 'hypervisor' || (has(self.hypervisor) && self.hypervisor.provider != '')": (s) =>
      (s as O).type !== 'hypervisor' || !!((s as O).hypervisor as O | undefined)?.provider,
    "self.type == 'hypervisor' || !has(self.hypervisor)": (s) => (s as O).type === 'hypervisor' || !('hypervisor' in (s as O)),
    "self.all(k, !k.startsWith('machines.openova.io/') || k == 'machines.openova.io/ring' || k == 'machines.openova.io/exposure')": (s) =>
      keysOf(s).every((k) => !k.startsWith('machines.openova.io/') || k === 'machines.openova.io/ring' || k === 'machines.openova.io/exposure'),
    // A rule of a change: an add has no old object.
    'self == oldSelf': () => true,
    'self.to > self.from': (s) => Date.parse(String((s as O).to)) > Date.parse(String((s as O).from)),
    "duration(self) >= duration('30m') && duration(self) <= duration('24h')": (s) => minutes(String(s)) >= 30 && minutes(String(s)) <= 24 * 60,
    '!self.required || (has(self.approvers) && self.approvers.size() > 0)': (s) => !(s as O).required || listOf((s as O).approvers).length > 0,
    "!self.exists(c, c == 'all') || self.size() == 1": (s) => !listOf(s).includes('all') || listOf(s).length === 1,
    "self.type == 'http' || (!has(self.path) && !has(self.expectStatus))": (s) => (s as O).type === 'http' || (!('path' in (s as O)) && !('expectStatus' in (s as O))),
    "!has(self.matchLabels) || !('machines.openova.io/class' in self.matchLabels) || self.matchLabels['machines.openova.io/class'] != 'node'": (s) =>
      ((s as O).matchLabels as O | undefined)?.['machines.openova.io/class'] !== 'node',
    '(has(self.matchLabels) && size(self.matchLabels) > 0) || (has(self.matchExpressions) && size(self.matchExpressions) > 0)': (s) =>
      keysOf((s as O).matchLabels).length > 0 || listOf((s as O).matchExpressions).length > 0,
    'self.all(r, self.exists_one(s, s.name == r.name))': (s) => listOf(s).every((r) => listOf(s).filter((x) => (x as O).name === (r as O).name).length === 1),
    "!self.profiles.exists(p, p == 'hardening') || has(self.hardeningBaselineRef)": (s) => !listOf((s as O).profiles).includes('hardening') || 'hardeningBaselineRef' in (s as O),
  }

  /** What the schema of the kind and its CEL rules refuse in v, by field path. */
  function refused(s: Schema, v: unknown, path = 'spec'): string[] {
    const out: string[] = []
    for (const r of s['x-kubernetes-validations'] ?? []) {
      const f = CEL[r.rule]
      if (!f) out.push(`${path}: the rule ${r.rule} has no mirror in this test`)
      else if (!f(v)) out.push(`${path}: ${r.message ?? r.rule}`)
    }
    if (s.enum && !s.enum.includes(v)) out.push(`${path}: not one of ${s.enum.join(', ')}`)
    if (s.type === 'object') {
      if (v === null || typeof v !== 'object' || Array.isArray(v)) return [...out, `${path}: not an object`]
      const o = v as O
      for (const k of s.required ?? []) if (!(k in o)) out.push(`${path}.${k}: required`)
      if (s.maxProperties !== undefined && keysOf(o).length > s.maxProperties) out.push(`${path}: more than ${s.maxProperties} fields`)
      for (const [k, x] of Object.entries(o)) {
        const p = s.properties?.[k] ?? (typeof s.additionalProperties === 'object' ? s.additionalProperties : undefined)
        if (p) out.push(...refused(p, x, `${path}.${k}`))
        else if (s.properties || s.additionalProperties === false) out.push(`${path}.${k}: not a field of the kind`)
      }
    } else if (s.type === 'array') {
      if (!Array.isArray(v)) return [...out, `${path}: not a list`]
      if (s.minItems !== undefined && v.length < s.minItems) out.push(`${path}: fewer than ${s.minItems} items`)
      if (s.maxItems !== undefined && v.length > s.maxItems) out.push(`${path}: more than ${s.maxItems} items`)
      const keys = s['x-kubernetes-list-type'] === 'set' ? v.map((x) => JSON.stringify(x)) : s['x-kubernetes-list-type'] === 'map' ? v.map((x) => JSON.stringify((s['x-kubernetes-list-map-keys'] ?? []).map((k) => (x as O)[k]))) : []
      if (new Set(keys).size !== keys.length) out.push(`${path}: an item twice`)
      v.forEach((x, i) => s.items && out.push(...refused(s.items, x, `${path}[${i}]`)))
    } else if (s.type === 'string') {
      if (typeof v !== 'string') return [...out, `${path}: not a string`]
      if (s.pattern && !new RegExp(s.pattern).test(v)) out.push(`${path}: does not match ${s.pattern}`)
      if (s.minLength !== undefined && v.length < s.minLength) out.push(`${path}: shorter than ${s.minLength}`)
      if (s.maxLength !== undefined && v.length > s.maxLength) out.push(`${path}: longer than ${s.maxLength}`)
    } else if (s.type === 'integer' || s.type === 'number') {
      if (typeof v !== 'number' || (s.type === 'integer' && !Number.isInteger(v))) return [...out, `${path}: not an ${s.type}`]
      if (s.minimum !== undefined && v < s.minimum) out.push(`${path}: below ${s.minimum}`)
      if (s.maximum !== undefined && v > s.maximum) out.push(`${path}: above ${s.maximum}`)
    } else if (s.type === 'boolean' && typeof v !== 'boolean') out.push(`${path}: not a boolean`)
    return out
  }

  const specOf = (kind: string) => {
    const key = Object.keys(schemas).find((k) => k.startsWith('machines.openova.io/') && k.split('/')[2].toLowerCase() === kind)
    expect(key, `the schema of ${kind}`).toBeDefined()
    return schemas[key!].properties.spec
  }
  const tabOf = (id: string) => TABS.find((t) => t.id === id)!

  it('refuses the bodies a region cannot apply: the mirror of the schema and its rules is not blind', () => {
    expect(refused(specOf('maintenancewindow'), { timeZone: 'UTC', spans: [{ days: ['sa'], start: '02:00', duration: '10m' }] })).toEqual([
      'spec.spans[0].duration: ' + (specOf('maintenancewindow').properties!.spans.items!.properties!.duration['x-kubernetes-validations']![0].message ?? ''),
    ])
    const where = (r: string[]) => r.map((x) => x.slice(0, x.indexOf(':')))
    expect(where(refused(specOf('scanpolicy'), { machineSelector: { matchLabels: { a: 'b' } }, profiles: ['hardening'] }))).toEqual(['spec'])
    expect(where(refused(specOf('patchpolicy'), { machineSelector: {}, windowRef: { name: 'w1' }, rings: [{ name: 'all', matchLabels: {} }] }))).toEqual(['spec.machineSelector'])
    const twice = { machineSelector: { matchLabels: { a: 'b' } }, windowRef: { name: 'w1' }, rings: [{ name: 'a', matchLabels: {} }, { name: 'a', matchLabels: {} }] }
    expect(where(refused(specOf('patchpolicy'), twice))).toEqual(['spec.rings'])
    expect(refused(specOf('machinesource'), { type: 'declared', stray: 1 })).toEqual(['spec.stray: not a field of the kind'])
    // The source type hypervisor: its provider is required, and only it carries one.
    expect(refused(specOf('machinesource'), { type: 'hypervisor', hypervisor: { provider: 'vc1' } })).toEqual([])
    expect(where(refused(specOf('machinesource'), { type: 'hypervisor' }))).toEqual(['spec'])
    expect(where(refused(specOf('machinesource'), { type: 'declared', hypervisor: { provider: 'vc1' } }))).toEqual(['spec'])
  })

  it('is a spec each kind admits, once the window of a patch policy and the machine of a worker are named', () => {
    const named: Record<string, object> = {
      'patch-policies': { windowRef: { name: 'w1' } },
      workers: { machineRef: { namespace: 'catalyst-infra', name: 'rack-7' } },
    }
    for (const tab of TABS) {
      if (!tab.template) continue
      const spec = { ...tab.template.spec, ...named[tab.id] }
      expect(refused(specOf(tab.kind), spec), tab.id).toEqual([])
    }
    // The patch policy names no window until the person sets one, and its hint says so.
    expect(refused(specOf('patchpolicy'), tabOf('patch-policies').template!.spec)).not.toEqual([])
    expect(tabOf('patch-policies').template!.hint).toContain('windowRef.name')
    expect(refused(specOf('machineworker'), tabOf('workers').template!.spec)).toEqual(['spec.machineRef.name: shorter than 1'])
    expect(tabOf('workers').template!.hint).toContain('machineRef.name')
  })

  it('names the release of the hardening content the machine runner carries', () => {
    const lock = readFileSync(join(ROOT, 'products', 'machine-runner', 'tools.lock.yaml'), 'utf8')
    const release = /- name: scap-security-guide\s*\n\s*version: "([^"]+)"/.exec(lock)?.[1]
    expect(release).toBeDefined()
    expect((tabOf('baselines').template!.spec.content as O).release).toBe(release)
  })
})
