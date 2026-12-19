/**
 * plans.test.tsx — the Plans tab of /migration on a stubbed catalyst-api: the
 * live list of plans with the cells of each, the empty and failed states, the
 * new-plan dialog (the maps of the chosen source only, the machine search of a
 * vCenter server, the flavor of each machine, warm, the hooks, the exact spec
 * committed, the refusal of an unknown flavor as a sentence, the list read
 * again after the write), a new source starting the maps and machines again
 * and dropping the late answer of a search, the plan of disk image files
 * refused with its reason, and the page of one plan with each inspected
 * machine's facts and concerns, the critical ones first.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { MigrationLayout } from '../sources/MigrationLayout'
import { NOT_AN_ADMIN, READING_RIGHTS } from '../sources/SourcesPage'
import { nameProblem, searchMachines, type MigrationObject } from '../sources/migration.api'
import {
  EMPTY_HOOK,
  EMPTY_PLAN,
  bytesText,
  concernCounts,
  mapsOf,
  planCells,
  planProblems,
  planSpec,
  sortedConcerns,
  validatedText,
  type PlanForm,
} from './model'

const who = vi.hoisted(() => ({ email: 'ana@example.org', tier: 'admin', roles: [] as string[], orgScoped: false }))
const dep = vi.hoisted(() => ({ id: 'd1' as string | null, loading: false }))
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
// The search the dialog awaits, so a test can wait for the dialog to take its answer.
vi.mock('../sources/migration.api', async (importOriginal) => {
  const real = await importOriginal<typeof import('../sources/migration.api')>()
  return { ...real, searchMachines: vi.fn(real.searchMachines) }
})
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: dep.id, isLoading: dep.loading }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: who.orgScoped, org: who.orgScoped ? 'acme' : null, loading: false }) }))
vi.mock('@/shared/lib/useSession', () => ({ useSession: () => ({ signedIn: true, email: who.email, sub: 's', tier: who.tier, roles: who.roles, loading: false, refetch: () => {}, signOut: async () => {} }) }))
vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'x.example' },
  detectMode: async () => ({ mode: 'sovereign', sovereignFQDN: 'x.example' }),
}))

const DIGEST = `harbor.example/hooks/quiesce@sha256:${'b'.repeat(64)}`
const GiB = 2 ** 30

function obj(name: string, spec: Record<string, unknown>, status?: MigrationObject['status']): MigrationObject {
  return { metadata: { name, namespace: 'vm-migration-system' }, spec, ...(status ? { status } : {}) }
}

const VC = obj('vc1', { type: 'vsphere', url: 'https://vc1.example/sdk' })
const IMG = obj('disks', { type: 'image', limits: { connectionsPerHost: 2, machinesInFlight: 4 } })
const NETS = [obj('nm1', { provider: 'vc1' }), obj('nm-disks', { provider: 'disks' })]
const STORES = [obj('sm1', { provider: 'vc1' }), obj('sm-disks', { provider: 'disks' })]

// An inspected plan: two machines, one with four concerns out of order, one clean.
const P1 = obj(
  'p1',
  { provider: 'vc1', type: 'warm', target: { route: 'cloud-server', region: 'r1', zone: 'a', organization: 'acme' }, vms: [{ id: 'vm-1' }, { id: 'vm-2' }] },
  {
    conditions: [
      { type: 'Ready', status: 'True', reason: 'Validated' },
      { type: 'Validated', status: 'True', reason: 'Inspected' },
    ],
    validatedAt: '2026-12-18T10:00:00Z',
    vms: [
      {
        id: 'vm-1',
        name: 'web1',
        firmware: 'efi',
        guestFamily: 'linux',
        disks: [{ key: 1 }, { key: 2 }],
        nics: 1,
        concerns: [
          { category: 'Information', code: 'I1', message: 'VMware tools are installed.' },
          { category: 'Critical', code: 'C2', message: 'A disk is shared with another machine.' },
          { category: 'Warning', code: 'W1', message: '' },
          { category: 'Critical', code: 'C1', message: 'A disk is an independent disk.' },
        ],
      },
      { id: 'vm-2', name: 'db1', firmware: 'bios', guestFamily: 'windows', disks: 1, nics: 2, concerns: [] },
    ],
  },
)
// A plan the controller has not inspected yet.
const P0 = obj('p0', { provider: 'disks', type: 'cold', target: { region: 'r2' } })

interface Reply {
  status: number
  body?: unknown
}
type Route = (body: unknown, query: URLSearchParams) => Reply | Promise<Reply>
type Routes = Record<string, Reply | Route>
let routes: Routes
let calls: { method: string; path: string; query: URLSearchParams; body: unknown; ifMatch: string | null }[]

function pathOf(pathname: string): string {
  return pathname
    .replace(/^.*\/v1\/sovereigns\/d1\//, '/')
    .replace(/^.*\/v1\/migration\//, '/migration/')
    .replace(/^.*\/v1\/whoami$/, '/whoami')
}

function install() {
  calls = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://h')
      const method = (init?.method ?? 'GET').toUpperCase()
      const path = pathOf(url.pathname)
      const body = init?.body ? JSON.parse(String(init.body)) : undefined
      calls.push({ method, path, query: url.searchParams, body, ifMatch: new Headers(init?.headers).get('If-Match') })
      const r = routes[`${method} ${path}`]
      const reply = typeof r === 'function' ? await r(body, url.searchParams) : (r ??{ status: 404, body: { error: 'no-route', message: `no route ${method} ${path}` } })
      return reply.status === 204
        ? new Response(null, { status: 204 })
        : new Response(JSON.stringify(reply.body), { status: reply.status, headers: { 'Content-Type': 'application/json' } })
    }),
  )
}

const ok = (body: unknown): Reply => ({ status: 200, body })
const list = (...items: MigrationObject[]): Reply => ok({ kind: 'migrationplan', cluster: 'sovereign-x.example', items, ageSeconds: 1 })
const committed: Reply = { status: 202, body: { changeId: 'c1', commit: '0123456789abcdef0123', state: 'committed' } }
const refusal = (status: number, body: Record<string, unknown>): Reply => ({ status, body })
const MACHINES = 'GET /migration/source-providers/vc1/machines'

beforeEach(() => {
  who.tier = 'admin'
  who.roles = []
  who.orgScoped = false
  dep.id = 'd1'
  dep.loading = false
  live.kinds.clear()
  routes = {
    'GET /whoami': () => ok({ email: who.email, tier: who.tier, orgScoped: who.orgScoped, realm_access: { roles: who.roles } }),
    'GET /k8s/sourceprovider': list(VC, IMG),
    'GET /k8s/migrationplan': list(P1, P0),
    'GET /k8s/networkmap': list(...NETS),
    'GET /k8s/storagemap': list(...STORES),
  }
  install()
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderAt(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const planRoute = createRoute({
    getParentRoute: () => root,
    path: '/migration/plans/$name',
    component: function Plan() {
      const { name } = planRoute.useParams() as { name: string }
      return <MigrationLayout tab="plans" plan={name} />
    },
  })
  const children = [
    createRoute({ getParentRoute: () => root, path: '/migration/sources', component: () => <MigrationLayout tab="sources" /> }),
    createRoute({ getParentRoute: () => root, path: '/migration/plans', component: () => <MigrationLayout tab="plans" /> }),
    planRoute,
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
const cellsOf = (testid: string) => screen.getAllByTestId(testid).map((tr) => [...tr.querySelectorAll('td')].map((td) => td.textContent))
const optionsOf = (testid: string) => [...(screen.getByTestId(testid) as HTMLSelectElement).options].map((o) => o.value)
const type = (id: string, value: string) => fireEvent.change(screen.getByTestId(id), { target: { value } })
const save = () => fireEvent.click(screen.getByTestId('infrastructure-modal-migration-plan-primary'))
const problemsShown = () => [...screen.getByTestId('migration-plan-problems').querySelectorAll('li')].map((li) => li.textContent)

async function press(id: string) {
  const b = (await screen.findByTestId(id)) as HTMLButtonElement
  await waitFor(() => expect(b.disabled).toBe(false))
  fireEvent.click(b)
}

/** Opens the new-plan dialog once the maps are read. */
async function openDialog() {
  renderAt('/migration/plans')
  await screen.findByTestId('migration-plans-table')
  await press('migration-new-plan')
  await screen.findByTestId('migration-plan-name')
  // The sources and maps arrive with the lists; wait for the source to be offered.
  await waitFor(() => expect(optionsOf('migration-plan-provider')).toEqual(['', 'disks', 'vc1']))
}

function form(over: Partial<PlanForm> = {}): PlanForm {
  return {
    ...EMPTY_PLAN,
    name: 'p9',
    provider: 'vc1',
    network: 'nm1',
    storage: 'sm1',
    region: 'r1',
    organization: 'acme',
    vms: [{ id: 'vm-1', name: 'web1', flavor: 's1.large', group: '' }],
    ...over,
  }
}

describe('the Plans tab of /migration', () => {
  it('reads the plans live and shows the cells of each', async () => {
    renderAt('/migration/plans')
    await screen.findByTestId('migration-plans-table')
    expect(screen.getByTestId('migration-tab-plans').getAttribute('aria-selected')).toBe('true')
    expect(live.kinds.get('migrationplan')).toEqual(['migrationplan'])
    const read = calls.find((c) => c.path === '/k8s/migrationplan')
    expect(read?.query.get('namespace')).toBe('vm-migration-system')
    // Sorted by name; the first cell is the plan's name as a link.
    expect(cellsOf('migration-plan-row')).toEqual([
      ['p0', 'disks', 'cold', '0', 'r2', '—', 'not inspected yet'],
      ['p1', 'vc1', 'warm', '2', 'r1 / acme', 'ready', '2 critical, 1 warning'],
    ])
  })

  it('says no plan is defined, and why a list could not be read', async () => {
    routes['GET /k8s/migrationplan'] = list()
    renderAt('/migration/plans')
    expect((await screen.findByTestId('migration-plans-empty')).textContent).toBe('No plan is defined. A plan names the machines of one source and where they land.')
    cleanup()
    routes['GET /k8s/migrationplan'] = refusal(503, { error: 'cache-not-ready', message: 'The cluster cache is not ready.' })
    routes['GET /k8s/networkmap'] = refusal(503, { error: 'cache-not-ready', message: 'The maps are not cached yet.' })
    renderAt('/migration/plans')
    expect((await screen.findByTestId('migration-plans-error')).querySelector('p')?.textContent).toBe('The list could not be read: The cluster cache is not ready.')
    expect((await screen.findByTestId('migration-plans-refs-error')).textContent).toBe('The sources or maps could not be read: The maps are not cached yet.')
  })

  it('disables New plan with its reason for a person who may not change the plans', async () => {
    who.tier = 'viewer'
    // Until the rights are read the button says so, never that the person may not.
    let answer: () => void = () => undefined
    const asked = new Promise<void>((resolve) => {
      answer = () => resolve()
    })
    const whoami = routes['GET /whoami'] as Route
    routes['GET /whoami'] = async (b, q) => {
      await asked
      return whoami(b, q)
    }
    renderAt('/migration/plans')
    await screen.findByTestId('migration-plans-table')
    await waitFor(() => expect(calls.some((c) => c.path === '/whoami')).toBe(true))
    const b = screen.getByTestId('migration-new-plan') as HTMLButtonElement
    expect(b.title).toBe(READING_RIGHTS)
    expect(b.disabled).toBe(true)
    answer()
    await waitFor(() => expect(b.title).toBe(NOT_AN_ADMIN))
    expect(b.disabled).toBe(true)
  })

  it('builds a warm plan of a vCenter server from searched machines and commits its exact spec', async () => {
    routes[MACHINES] = (_b, q) =>
      ok({
        machines:
          q.get('name') === 'web'
            ? [
                { id: 'vm-1', name: 'web1', poweredOn: true, guestFamily: 'linux', diskBytes: 3.5 * GiB, nics: 1 },
                { id: 'vm-3', name: 'web3', poweredOn: false, diskBytes: 2048 * GiB },
              ]
            : [],
      })
    routes['PUT /migration/plans/p2'] = refusal(422, { error: 'flavor-unknown', flavors: ['s1.small', 's1.medium'] })
    await openDialog()
    expect(screen.getByTestId('migration-plan-search-off').textContent).toBe('Choose the source to search its machines.')
    expect(optionsOf('migration-plan-network')).toEqual([''])

    type('migration-plan-name', 'p2')
    type('migration-plan-provider', 'vc1')
    // Only the maps of the chosen source are offered.
    expect(optionsOf('migration-plan-network')).toEqual(['', 'nm1'])
    expect(optionsOf('migration-plan-storage')).toEqual(['', 'sm1'])
    type('migration-plan-network', 'nm1')
    type('migration-plan-storage', 'sm1')

    type('migration-plan-search', ' nothing ')
    fireEvent.click(screen.getByTestId('migration-plan-search-go'))
    expect((await screen.findByTestId('migration-plan-search-empty')).textContent).toBe('No machine of the source holds that name.')
    type('migration-plan-search', ' web ')
    fireEvent.click(screen.getByTestId('migration-plan-search-go'))
    await screen.findByTestId('migration-plan-found')
    const searched = calls.filter((c) => c.path === '/migration/source-providers/vc1/machines').at(-1)
    expect(searched?.query.get('name')).toBe('web')
    expect(searched?.query.get('limit')).toBe('50')
    expect([...screen.getByTestId('migration-plan-found').querySelectorAll('tr')].map((tr) => [...tr.querySelectorAll('td')].map((td) => td.textContent))).toEqual([
      ['web1', 'running', 'linux', '3.5 GiB', 'Add'],
      ['web3', 'stopped', '—', '2.0 TiB', 'Add'],
    ])
    fireEvent.click(screen.getByTestId('migration-plan-add-vm-1'))
    const added = screen.getByTestId('migration-plan-add-vm-1') as HTMLButtonElement
    expect(added.textContent).toBe('Added')
    expect(added.disabled).toBe(true)
    // A machine added and removed again is not in the plan.
    fireEvent.click(screen.getByTestId('migration-plan-add-vm-3'))
    fireEvent.click(screen.getByTestId('migration-plan-remove-vm-3'))
    expect(screen.getByTestId('migration-plan-add-vm-3').textContent).toBe('Add')
    expect(screen.queryByTestId('migration-plan-flavor-vm-3')).toBeNull()

    // Saved with gaps: every gap as a sentence, nothing written.
    save()
    expect(problemsShown()).toEqual(['Give the region the machines land in.', 'Give the Organization the machines land in.', 'Give the flavor of web1.'])
    expect(writes()).toEqual([])

    type('migration-plan-flavor-vm-1', ' s1.large ')
    type('migration-plan-group-vm-1', 'wave-a')
    type('migration-plan-region', ' r1 ')
    type('migration-plan-organization', 'acme')
    type('migration-plan-type', 'warm')
    type('migration-plan-precopy', '30')
    fireEvent.click(screen.getByTestId('migration-plan-add-hook'))
    type('migration-plan-hook-0-name', 'quiesce')
    type('migration-plan-hook-0-image', DIGEST)
    type('migration-plan-hook-0-phase', 'PostCutover')
    type('migration-plan-hook-0-scope', 'PerMigration')
    type('migration-plan-hook-0-timeout', '900')
    type('migration-plan-hook-0-failure', 'Continue')
    type('migration-plan-hook-0-args', 'a\n\n b ')
    // A hook added and removed again is not in the plan.
    fireEvent.click(screen.getByTestId('migration-plan-add-hook'))
    fireEvent.click(screen.getByTestId('migration-plan-hook-1-remove'))
    expect(screen.queryByTestId('migration-plan-hook-1')).toBeNull()

    save()
    expect((await screen.findByTestId('migration-plan-failed')).textContent).toBe(
      'The plan was not saved: A flavor is not offered for virtual machines. Offered: s1.small, s1.medium.',
    )
    expect(screen.getByTestId('migration-plan-name')).toBeTruthy()

    // A plan of the same name already exists: the create is refused, never a replace.
    routes['PUT /migration/plans/p2'] = refusal(409, { error: 'conflict', detail: 'the file changed since it was read' })
    save()
    await waitFor(() =>
      expect(screen.getByTestId('migration-plan-failed').textContent).toBe('The plan was not saved: A plan named p2 already exists. Choose another name.'),
    )
    expect(screen.getByTestId('migration-plan-name')).toBeTruthy()

    routes['PUT /migration/plans/p2'] = committed
    const reads = calls.filter((c) => c.path === '/k8s/migrationplan').length
    routes['GET /k8s/migrationplan'] = list(P1, P0, obj('p2', { provider: 'vc1', type: 'warm', target: { region: 'r1', organization: 'acme' }, vms: [{ id: 'vm-1' }] }))
    save()
    await waitFor(() => expect(screen.queryByTestId('migration-plan-name')).toBeNull())
    // The list is read again after the write, ahead of its event.
    await waitFor(() => expect(cellsOf('migration-plan-row').map((r) => r[0])).toEqual(['p0', 'p1', 'p2']))
    expect(calls.filter((c) => c.path === '/k8s/migrationplan').length).toBeGreaterThan(reads)
    const put = writes().at(-1)
    expect(put?.method).toBe('PUT')
    expect(put?.path).toBe('/migration/plans/p2')
    expect(writes().map((w) => w.ifMatch)).toEqual(['absent', 'absent', 'absent'])
    expect(put?.body).toEqual({
      spec: {
        provider: 'vc1',
        target: { route: 'cloud-server', region: 'r1', organization: 'acme' },
        map: { network: 'nm1', storage: 'sm1' },
        type: 'warm',
        warm: { precopyIntervalMinutes: 30, lagAlarmFactor: 3 },
        shutdownGraceSeconds: 300,
        vms: [{ id: 'vm-1', name: 'web1', flavor: 's1.large', group: 'wave-a' }],
        hooks: [{ name: 'quiesce', phase: 'PostCutover', image: DIGEST, args: ['a', 'b'], scope: 'PerMigration', timeoutSeconds: 900, onFailure: 'Continue' }],
      },
    })
  })

  it('says why the machines of a source could not be read', async () => {
    routes[MACHINES] = refusal(502, { error: 'source-unreachable' })
    await openDialog()
    type('migration-plan-provider', 'vc1')
    type('migration-plan-search', 'web')
    fireEvent.click(screen.getByTestId('migration-plan-search-go'))
    expect((await screen.findByTestId('migration-plan-search-failed')).textContent).toBe('The machines could not be read: The source cannot be reached.')
    expect(screen.queryByTestId('migration-plan-found')).toBeNull()
  })

  it('starts the maps and machines again on a new source, and drops the late answer of a source no longer chosen', async () => {
    let release: () => void = () => undefined
    const held = new Promise<void>((resolve) => {
      release = () => resolve()
    })
    routes[MACHINES] = async (_b, q) => {
      if (q.get('name') === 'late') await held
      return ok({ machines: [{ id: 'vm-1', name: 'web1', poweredOn: true, diskBytes: GiB, nics: 1 }] })
    }
    const value = (id: string) => (screen.getByTestId(id) as HTMLSelectElement).value
    await openDialog()
    type('migration-plan-provider', 'vc1')
    type('migration-plan-network', 'nm1')
    type('migration-plan-storage', 'sm1')
    type('migration-plan-type', 'warm')
    type('migration-plan-search', 'web')
    fireEvent.click(screen.getByTestId('migration-plan-search-go'))
    await screen.findByTestId('migration-plan-found')
    fireEvent.click(screen.getByTestId('migration-plan-add-vm-1'))
    expect(screen.getByTestId('migration-plan-vms')).toBeTruthy()

    // Another source: the maps, the machines, the type and the search start again.
    type('migration-plan-provider', 'disks')
    expect(value('migration-plan-type')).toBe('cold')
    expect(screen.queryByTestId('migration-plan-vms')).toBeNull()
    expect(screen.queryByTestId('migration-plan-found')).toBeNull()
    type('migration-plan-provider', 'vc1')
    expect([value('migration-plan-network'), value('migration-plan-storage')]).toEqual(['', ''])

    // A search of vc1 still running when the source changes: its answer is dropped when it lands.
    type('migration-plan-search', 'late')
    fireEvent.click(screen.getByTestId('migration-plan-search-go'))
    await waitFor(() => expect(calls.some((c) => c.query.get('name') === 'late')).toBe(true))
    type('migration-plan-provider', 'disks')
    const late = vi.mocked(searchMachines).mock.results.at(-1)?.value as Promise<unknown>
    await act(async () => {
      release()
      await late
    })
    expect(screen.queryByTestId('migration-plan-found')).toBeNull()
    expect(screen.queryByTestId('migration-plan-search-empty')).toBeNull()
  })

  it('refuses a plan of disk image files with its reason, and offers it no warm type', async () => {
    await openDialog()
    type('migration-plan-name', 'p3')
    type('migration-plan-provider', 'disks')
    expect(screen.getByTestId('migration-plan-search-off').textContent).toBe('This source lists no machines to search.')
    expect(screen.queryByTestId('migration-plan-search')).toBeNull()
    expect(optionsOf('migration-plan-network')).toEqual(['', 'nm-disks'])
    const warm = [...(screen.getByTestId('migration-plan-type') as HTMLSelectElement).options].find((o) => o.value === 'warm')
    expect(warm?.disabled).toBe(true)
    save()
    expect(problemsShown()).toEqual([
      'A plan of disk image files names the disks of each machine; it is written in Git, not in this dialog.',
      'Choose the network map.',
      'Choose the storage map.',
      'Give the region the machines land in.',
      'Give the Organization the machines land in.',
      'Add at least one machine.',
    ])
    expect(writes()).toEqual([])
  })

  it('opens a plan and shows each inspected machine, the critical concerns first', async () => {
    const router = renderAt('/migration/plans')
    await press('migration-plan-open-p1')
    await screen.findByTestId('migration-plan-detail')
    expect(router.state.location.pathname).toBe('/migration/plans/p1')
    expect(screen.getByTestId('migration-plan-source').textContent).toBe('vc1')
    expect(screen.getByTestId('migration-plan-ready').textContent).toBe('ready')
    expect(screen.getByTestId('migration-plan-validated').textContent).toBe('validated at 2026-12-18T10:00:00Z')
    expect(screen.getAllByTestId('migration-plan-machine-facts').map((p) => p.textContent)).toEqual([
      'firmware efi, guest linux, 2 disks, 1 network card',
      'firmware bios, guest windows, 1 disk, 2 network cards',
    ])
    const concerns = screen.getAllByTestId('migration-plan-concern')
    expect(concerns.map((li) => [li.getAttribute('data-category'), li.getAttribute('title'), li.textContent])).toEqual([
      ['Critical', 'C1', 'Critical: A disk is an independent disk.'],
      ['Critical', 'C2', 'Critical: A disk is shared with another machine.'],
      ['Warning', 'W1', 'Warning: W1'],
      ['Information', 'I1', 'Information: VMware tools are installed.'],
    ])
    expect(screen.getByTestId('migration-plan-clean').textContent).toBe('No concern.')
  })

  it('says a plan is not inspected yet, says a missing plan, and goes back to all plans', async () => {
    renderAt('/migration/plans/p0')
    expect((await screen.findByTestId('migration-plan-unvalidated')).textContent).toBe('The plan has not been validated yet: the machines have not been inspected.')
    expect(screen.getByTestId('migration-plan-validated').textContent).toBe('not validated yet')
    expect(screen.getByTestId('migration-plan-ready').textContent).toBe('—')
    cleanup()
    const router = renderAt('/migration/plans/nope')
    expect((await screen.findByTestId('migration-plan-missing')).textContent).toBe('No plan is named nope.')
    fireEvent.click(screen.getByTestId('migration-plan-back'))
    await screen.findByTestId('migration-plans-table')
    expect(router.state.location.pathname).toBe('/migration/plans')
  })

  it('says why the plan could not be read on its page', async () => {
    routes['GET /k8s/migrationplan'] = refusal(503, { error: 'cache-not-ready', message: 'The cluster cache is not ready.' })
    renderAt('/migration/plans/p1')
    expect((await screen.findByTestId('migration-plan-error')).querySelector('p')?.textContent).toBe('The plan could not be read: The cluster cache is not ready.')
  })
})

describe('the plan form, the spec and the inspection', () => {
  it('checks warm, the grace, the machines and every hook', () => {
    expect(planProblems(form(), 'vsphere')).toEqual([])
    expect(planProblems(form({ type: 'warm', precopy: '4', lagFactor: '25', grace: '3601' }), 'vsphere')).toEqual([
      'The pre-copy interval is a whole number of minutes from 5 to 1440.',
      'The lag alarm factor is a whole number from 2 to 24.',
      'The shutdown grace is a whole number of seconds from 0 to 3600.',
    ])
    // Cold never reads the warm fields.
    expect(planProblems(form({ precopy: 'x', lagFactor: 'y' }), 'vsphere')).toEqual([])
    const many = Array.from({ length: 201 }, (_, i) => ({ id: `vm-${i}`, name: `m${i}`, flavor: 'f', group: '' }))
    expect(planProblems(form({ vms: many }), 'vsphere')).toEqual(['A plan names at most 200 machines.'])
    expect(planProblems(form({ hooks: [{ ...EMPTY_HOOK, image: 'harbor.example/h:latest', timeout: '5' }] }), 'vsphere')).toEqual([
      `Hook 1: ${nameProblem('')}`,
      'The image of hook 1 is pinned by digest: it ends in @sha256: and 64 hex digits.',
      'The timeout of hook 1 is a whole number of seconds from 10 to 7200.',
    ])
    const twice = [{ ...EMPTY_HOOK, name: 'h', image: DIGEST }, { ...EMPTY_HOOK, name: 'h', image: DIGEST }]
    expect(planProblems(form({ hooks: twice }), 'vsphere')).toEqual(['Hook 2: an earlier hook has the name h.'])
    const hooks = Array.from({ length: 11 }, (_, i) => ({ ...EMPTY_HOOK, name: `h${i}`, image: DIGEST }))
    expect(planProblems(form({ hooks }), 'vsphere')).toEqual(['A plan runs at most 10 hooks.'])
    expect(planProblems({ ...EMPTY_PLAN }, '')[1]).toBe('Choose the source.')
  })

  it('commits a cold plan without the keys it does not use, in a stable order', () => {
    const spec = planSpec(form({ zone: ' a ', vms: [{ id: 'vm-2', name: 'db1', flavor: 'f1', group: ' ' }] }))
    expect(Object.keys(spec)).toEqual(['provider', 'target', 'map', 'type', 'shutdownGraceSeconds', 'vms'])
    expect(spec.target).toEqual({ route: 'cloud-server', region: 'r1', zone: 'a', organization: 'acme' })
    expect(spec.vms).toEqual([{ id: 'vm-2', name: 'db1', flavor: 'f1' }])
    const hooked = planSpec(form({ hooks: [{ ...EMPTY_HOOK, name: 'h', image: DIGEST, args: ' \n ' }] }))
    expect(hooked.hooks).toEqual([{ name: 'h', phase: 'PreCutover', image: DIGEST, scope: 'PerVM', timeoutSeconds: 600, onFailure: 'Abort' }])
  })

  it('keeps the maps of one source, and says the size of a disk total', () => {
    expect(mapsOf(NETS, 'vc1').map((m) => m.metadata.name)).toEqual(['nm1'])
    expect(mapsOf(NETS, '')).toEqual([])
    expect([undefined, -1, Number.NaN, 0.5 * GiB, 10 * GiB, 120.4 * GiB, 1536 * GiB].map(bytesText)).toEqual([
      '—',
      '—',
      '—',
      '0.5 GiB',
      '10 GiB',
      '120 GiB',
      '1.5 TiB',
    ])
  })

  it('orders concerns, counts them, and says the Validated condition', () => {
    expect(
      sortedConcerns([
        { category: 'Other', code: 'A', message: '' },
        { category: 'Warning', code: 'B', message: '' },
        { category: 'Critical', code: 'Z', message: '' },
        { category: 'Critical', code: 'Y', message: '' },
      ]).map((c) => c.code),
    ).toEqual(['Y', 'Z', 'B', 'A'])
    expect(concernCounts(P1)).toEqual({ critical: 2, warning: 1, information: 1 })
    expect(concernCounts(P0)).toBeNull()
    expect(planCells(P0)).toEqual(['disks', 'cold', '0', 'r2', '—', 'not inspected yet'])
    expect(validatedText(obj('x', {}, { conditions: [{ type: 'Validated', status: 'False', reason: 'SourceUnreachable' }] }))).toBe('not valid: SourceUnreachable')
    expect(validatedText(obj('x', {}, { conditions: [{ type: 'Validated', status: 'True' }] }))).toBe('validated')
  })
})
