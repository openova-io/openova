/**
 * migrations.test.tsx — the Migrations tab of /migration on a stubbed
 * catalyst-api: the live list of migrations with the cells of each, the empty
 * and failed states, the page of one migration with one row per machine
 * (migrated only once landed), and its four actions — each dialog's
 * consequence, the exact body it commits, a refusal kept in the dialog as a
 * sentence naming the machines, the done sentence and the list read again —
 * and the reasons an action is not offered.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { MigrationLayout } from '../sources/MigrationLayout'
import { NOT_AN_ADMIN } from '../sources/SourcesPage'
import { refusalSentence, type MigrationObject } from '../sources/migration.api'
import { ActionDialog } from './ActionDialog'
import { actionSentence } from './migrations.api'
import {
  CONSEQUENCE,
  NO_CUTOVER,
  blockedOf,
  cutoverAt,
  durationText,
  inputOf,
  machineRows,
  migrated,
  pastNote,
  reasonProblem,
  timeText,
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
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: dep.id, isLoading: dep.loading }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: who.orgScoped, org: who.orgScoped ? 'acme' : null, loading: false }) }))
vi.mock('@/shared/lib/useSession', () => ({ useSession: () => ({ signedIn: true, email: who.email, sub: 's', tier: who.tier, roles: who.roles, loading: false, refetch: () => {}, signOut: async () => {} }) }))
vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'x.example' },
  detectMode: async () => ({ mode: 'sovereign', sovereignFQDN: 'x.example' }),
}))

const GiB = 2 ** 30

function obj(name: string, spec: Record<string, unknown>, status?: MigrationObject['status']): MigrationObject {
  return { metadata: { name, namespace: 'vm-migration-system' }, spec, ...(status ? { status } : {}) }
}

// Cutting over: one machine landed, one stopped on the source, one syncing whose
// cancel is in Git, and one only the status names.
const M1 = obj(
  'm1',
  { plan: 'p1', vms: ['vm-1', 'vm-2', 'vm-3'], cutover: '2026-12-21T02:00:00Z', cancel: ['vm-3'] },
  {
    phase: 'CuttingOver',
    startedAt: '2026-12-18T09:30:00Z',
    vms: [
      {
        id: 'vm-1',
        name: 'web1',
        phase: 'Landed',
        syncCount: 4,
        lastSyncAt: '2026-12-21T01:55:00Z',
        disks: [
          { copiedBytes: 6 * GiB, capacityBytes: 8 * GiB },
          { copiedBytes: 4 * GiB, capacityBytes: 12 * GiB },
        ],
        downtime: { startedAt: '2026-12-21T02:00:00Z', endedAt: '2026-12-21T02:05:12Z', seconds: 312 },
      },
      { id: 'vm-2', name: 'db1', phase: 'Fencing', syncCount: 3, lastSyncAt: '2026-12-21T01:56:00Z', downtime: { startedAt: '2026-12-21T02:00:00Z' } },
      { id: 'vm-3', name: 'app1', phase: 'Syncing', syncCount: 2, error: { message: 'The source datastore answers slowly.', reason: 'SlowRead' } },
      { id: 'vm-9', phase: 'Pending', error: { reason: 'NoFlavor' } },
    ],
  },
)
// Running with a cutover time and no machine stopped yet: every action but Accept.
const M2 = obj(
  'm2',
  { plan: 'p2', vms: ['vm-4', 'vm-5'], cutover: '2026-12-22T03:00:00Z' },
  {
    phase: 'Running',
    startedAt: '2026-12-19T08:00:00Z',
    vms: [
      { id: 'vm-4', name: 'mail1', phase: 'Syncing', syncCount: 1 },
      { id: 'vm-5', name: 'files1', phase: 'InitialCopy', syncCount: 0 },
    ],
  },
)
// Landed, one machine canceled: only Accept and Roll back.
const M3 = obj(
  'm3',
  { plan: 'p3', vms: ['vm-6', 'vm-7'], cancel: ['vm-7'] },
  {
    phase: 'Landed',
    vms: [
      { id: 'vm-6', name: 'lb1', phase: 'Landed', syncCount: 5 },
      { id: 'vm-7', name: 'old1', phase: 'Canceled' },
    ],
  },
)
// A migration with no status yet and no machine list (every machine of its plan).
const M0 = obj('m0', { plan: 'p0' })

interface Reply {
  status: number
  body?: unknown
}
type Route = (body: unknown, query: URLSearchParams) => Reply | Promise<Reply>
type Routes = Record<string, Reply | Route>
let routes: Routes
let calls: { method: string; path: string; query: URLSearchParams; body: unknown; type: string | null }[]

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
      calls.push({ method, path, query: url.searchParams, body, type: new Headers(init?.headers).get('Content-Type') })
      const r = routes[`${method} ${path}`]
      const reply = typeof r === 'function' ? await r(body, url.searchParams) : (r ?? { status: 404, body: { error: 'no-route', message: `no route ${method} ${path}` } })
      return new Response(JSON.stringify(reply.body), { status: reply.status, headers: { 'Content-Type': 'application/json' } })
    }),
  )
}

const ok = (body: unknown): Reply => ({ status: 200, body })
const list = (...items: MigrationObject[]): Reply => ok({ kind: 'migration', cluster: 'sovereign-x.example', items, ageSeconds: 1 })
const committed: Reply = { status: 202, body: { changeId: 'c1', commit: '0123456789abcdef0123', state: 'committed' } }
const refusal = (status: number, body: Record<string, unknown>): Reply => ({ status, body })

beforeEach(() => {
  who.tier = 'admin'
  who.roles = []
  who.orgScoped = false
  dep.id = 'd1'
  dep.loading = false
  live.kinds.clear()
  routes = {
    'GET /whoami': () => ok({ email: who.email, tier: who.tier, orgScoped: who.orgScoped, realm_access: { roles: who.roles } }),
    'GET /k8s/migration': list(M2, M1, M3, M0),
  }
  install()
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderAt(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const migrationRoute = createRoute({
    getParentRoute: () => root,
    path: '/migration/migrations/$name',
    component: function Migration() {
      const { name } = migrationRoute.useParams() as { name: string }
      return <MigrationLayout tab="migrations" migration={name} />
    },
  })
  const children = [
    createRoute({ getParentRoute: () => root, path: '/migration/sources', component: () => <MigrationLayout tab="sources" /> }),
    createRoute({ getParentRoute: () => root, path: '/migration/plans', component: () => <MigrationLayout tab="plans" /> }),
    createRoute({ getParentRoute: () => root, path: '/migration/migrations', component: () => <MigrationLayout tab="migrations" /> }),
    migrationRoute,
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
const reads = () => calls.filter((c) => c.path === '/k8s/migration').length
const cellsOf = (testid: string) => screen.getAllByTestId(testid).map((tr) => [...tr.querySelectorAll('td')].map((td) => td.textContent))
const type = (id: string, value: string) => fireEvent.change(screen.getByTestId(id), { target: { value } })
const primaryOf = (action: string) => screen.getByTestId(`infrastructure-modal-migration-${action}-primary`) as HTMLButtonElement
const button = (id: string) => screen.getByTestId(id) as HTMLButtonElement

async function press(id: string) {
  const b = (await screen.findByTestId(id)) as HTMLButtonElement
  await waitFor(() => expect(b.disabled).toBe(false))
  fireEvent.click(b)
}

/** Opens the page of one migration and the dialog of one action on it. */
async function openAction(name: string, action: string) {
  renderAt(`/migration/migrations/${name}`)
  await screen.findByTestId('migration-machines-table')
  await press(`migration-action-${action}`)
  await screen.findByTestId(`infrastructure-modal-migration-${action}`)
}

describe('the Migrations tab of /migration', () => {
  it('reads the migrations live and shows the cells of each, as the third tab', async () => {
    renderAt('/migration/migrations')
    await screen.findByTestId('migration-migrations-table')
    expect(screen.getByTestId('migration-tab-migrations').getAttribute('aria-selected')).toBe('true')
    expect(screen.getByTestId('migration-tab-migrations').textContent).toBe('Migrations')
    expect(live.kinds.get('migration')).toEqual(['migration'])
    expect(calls.find((c) => c.path === '/k8s/migration')?.query.get('namespace')).toBe('vm-migration-system')
    // Sorted by name; a migration is never called migrated before its machines land.
    expect(cellsOf('migration-migration-row')).toEqual([
      ['m0', 'p0', 'not started', '0 of 0 landed', 'not set', '—'],
      ['m1', 'p1', 'cutting over', '1 of 4 landed', '2026-12-21 02:00 UTC', '2026-12-18 09:30 UTC'],
      ['m2', 'p2', 'running', '0 of 2 landed', '2026-12-22 03:00 UTC', '2026-12-19 08:00 UTC'],
      ['m3', 'p3', 'landed', '1 of 2 landed', 'not set', '—'],
    ])
  })

  it('says no migration is started, and why the list could not be read until it is read again', async () => {
    routes['GET /k8s/migration'] = list()
    renderAt('/migration/migrations')
    expect((await screen.findByTestId('migration-migrations-empty')).textContent).toBe('No migration has been started. A migration is started from a plan.')
    cleanup()
    routes['GET /k8s/migration'] = refusal(503, { error: 'cache-not-ready', message: 'The cluster cache is not ready.' })
    renderAt('/migration/migrations')
    const failed = await screen.findByTestId('migration-migrations-error')
    expect(failed.querySelector('p')?.textContent).toBe('The list could not be read: The cluster cache is not ready.')
    routes['GET /k8s/migration'] = list(M1)
    fireEvent.click(screen.getByText('Read again'))
    await screen.findByTestId('migration-migrations-table')
    expect(cellsOf('migration-migration-row').map((r) => r[0])).toEqual(['m1'])
  })

  it('opens a migration from the list and shows one row per machine, migrated only once landed', async () => {
    const router = renderAt('/migration/migrations')
    await press('migration-open-m1')
    await screen.findByTestId('migration-migration-detail')
    expect(router.state.location.pathname).toBe('/migration/migrations/m1')
    expect(screen.getByTestId('migration-migration-phase').textContent).toBe('cutting over')
    expect(screen.getByTestId('migration-migration-cutover').textContent).toBe('2026-12-21 02:00 UTC')
    expect(cellsOf('migration-machine-row')).toEqual([
      ['web1', 'landed', '4', '2026-12-21 01:55 UTC', '10 GiB of 20 GiB', '5 min 12 s', 'yes', '—'],
      ['db1', 'fencing', '3', '2026-12-21 01:56 UTC', '—', 'down since 2026-12-21 02:00 UTC', 'not yet', '—'],
      ['app1', 'syncing (cancel requested)', '2', '—', '—', '—', 'not yet', 'The source datastore answers slowly.'],
      ['vm-9', 'pending', '0', '—', '—', '—', 'not yet', 'NoFlavor'],
    ])
    // The cutover has begun on two machines: its time cannot change; nothing is landed everywhere: no accept.
    await waitFor(() => expect(button('migration-action-rollback').disabled).toBe(false))
    expect(button('migration-action-cutover').disabled).toBe(true)
    expect(button('migration-action-cutover').title).toBe('The cutover of web1, db1 has begun; the time cannot change.')
    expect(button('migration-action-accept').title).toBe('A migration is accepted when every machine has landed or was canceled, and one has landed.')
    expect(button('migration-action-cancel').disabled).toBe(false)
    fireEvent.click(screen.getByTestId('migration-migration-back'))
    await screen.findByTestId('migration-migrations-table')
  })

  it('says a migration of no name is missing, and a migration without machines takes every machine of its plan', async () => {
    renderAt('/migration/migrations/nope')
    expect((await screen.findByTestId('migration-migration-missing')).textContent).toBe('No migration is named nope.')
    cleanup()
    renderAt('/migration/migrations/m0')
    expect((await screen.findByTestId('migration-machines-empty')).textContent).toBe(
      'No machine of the migration is reported yet: without a list it takes every machine of its plan.',
    )
    expect(screen.getByTestId('migration-migration-cutover').textContent).toBe('not set: the machines keep syncing')
    cleanup()
    routes['GET /k8s/migration'] = refusal(503, { error: 'cache-not-ready', message: 'The cluster cache is not ready.' })
    renderAt('/migration/migrations/m1')
    expect((await screen.findByTestId('migration-migration-error')).querySelector('p')?.textContent).toBe(
      'The migration could not be read: The cluster cache is not ready.',
    )
  })

  it('disables every action with its reason for a person who may not change the migrations', async () => {
    who.tier = 'viewer'
    renderAt('/migration/migrations/m2')
    await screen.findByTestId('migration-machines-table')
    await waitFor(() => expect(button('migration-action-cutover').title).toBe(NOT_AN_ADMIN))
    for (const a of ['cutover', 'accept', 'rollback', 'cancel']) expect(button(`migration-action-${a}`).disabled).toBe(true)
    expect(screen.getByTestId('migration-migration-why').textContent).toBe(NOT_AN_ADMIN)
  })

  it('commits a new cutover time as RFC 3339 in UTC, then reads the list again', async () => {
    routes['POST /migration/migrations/m2/cutover'] = committed
    await openAction('m2', 'cutover')
    expect(screen.getByTestId('migration-action-consequence').textContent).toBe(CONSEQUENCE.cutover)
    expect((screen.getByTestId('migration-cutover-at') as HTMLInputElement).value).toBe('2026-12-22T03:00')
    type('migration-cutover-at', '')
    expect(primaryOf('cutover').disabled).toBe(true)
    type('migration-cutover-at', '2999-01-01T10:00')
    expect(primaryOf('cutover').textContent).toContain('Save the time')
    const before = reads()
    fireEvent.click(primaryOf('cutover'))
    expect((await screen.findByTestId('migration-action-done')).textContent).toBe('The cutover time is committed; the migration follows it.')
    expect(writes().map((c) => [c.path, c.body, c.type])).toEqual([['/migration/migrations/m2/cutover', { at: '2999-01-01T10:00:00Z' }, 'application/json']])
    expect(screen.queryByTestId('infrastructure-modal-migration-cutover')).toBeNull()
    await waitFor(() => expect(reads()).toBeGreaterThan(before))
  })

  it('removes the cutover time with null and says the machines keep syncing', async () => {
    routes['POST /migration/migrations/m2/cutover'] = committed
    await openAction('m2', 'cutover')
    fireEvent.click(screen.getByTestId('migration-cutover-remove'))
    expect(screen.getByTestId('migration-action-consequence').textContent).toBe(NO_CUTOVER)
    expect((screen.getByTestId('migration-cutover-at') as HTMLInputElement).disabled).toBe(true)
    expect(primaryOf('cutover').textContent).toContain('Remove the time')
    fireEvent.click(primaryOf('cutover'))
    await screen.findByTestId('migration-action-done')
    expect(writes().map((c) => c.body)).toEqual([{ at: null }])
  })

  it('keeps a refused cutover in the dialog as a sentence naming the machines', async () => {
    routes['POST /migration/migrations/m2/cutover'] = refusal(409, { error: 'already-cutting-over', detail: 'vm-4 is fencing', vms: ['vm-4'] })
    await openAction('m2', 'cutover')
    type('migration-cutover-at', '2999-01-01T10:00')
    fireEvent.click(primaryOf('cutover'))
    expect((await screen.findByTestId('migration-action-failed')).textContent).toBe(
      'The cutover time was not saved: The cutover of mail1 has begun; the cutover time cannot change.',
    )
    expect(screen.queryByTestId('migration-action-done')).toBeNull()
    expect(primaryOf('cutover').disabled).toBe(false)
  })

  it('accepts a landed migration with no body, and names the machines a refusal says have not landed', async () => {
    routes['POST /migration/migrations/m3/accept'] = refusal(409, { error: 'not-landed', detail: 'vm-6 has not landed', vms: ['vm-6'] })
    await openAction('m3', 'accept')
    expect(screen.getByTestId('migration-action-consequence').textContent).toBe(CONSEQUENCE.accept)
    fireEvent.click(primaryOf('accept'))
    expect((await screen.findByTestId('migration-action-failed')).textContent).toBe(
      'The migration was not accepted: A migration is accepted when every machine has landed or was canceled, and one has landed. Not landed yet: lb1.',
    )
    routes['POST /migration/migrations/m3/accept'] = committed
    fireEvent.click(primaryOf('accept'))
    expect((await screen.findByTestId('migration-action-done')).textContent).toBe(
      'The acceptance is committed; the migration ends once the controller takes it.',
    )
    expect(writes().map((c) => [c.path, c.body, c.type])).toEqual([
      ['/migration/migrations/m3/accept', undefined, null],
      ['/migration/migrations/m3/accept', undefined, null],
    ])
  })

  it('rolls back only with a reason of 1 to 200 characters, says data written since cutover is lost, and commits the trimmed reason', async () => {
    routes['POST /migration/migrations/m2/rollback'] = committed
    await openAction('m2', 'rollback')
    expect(screen.getByTestId('migration-action-consequence').textContent).toBe('Data written on the target since cutover will be lost.')
    expect(primaryOf('rollback').disabled).toBe(true)
    type('migration-rollback-reason', '   ')
    expect(screen.getByTestId('migration-rollback-problem').textContent).toBe('Say why, in 1 to 200 characters.')
    type('migration-rollback-reason', 'x'.repeat(201))
    expect(primaryOf('rollback').disabled).toBe(true)
    type('migration-rollback-reason', '  The application fails on the target.  ')
    expect(screen.queryByTestId('migration-rollback-problem')).toBeNull()
    fireEvent.click(primaryOf('rollback'))
    expect((await screen.findByTestId('migration-action-done')).textContent).toBe('The rollback is committed; the machines go back to the source.')
    expect(writes().map((c) => [c.path, c.body])).toEqual([['/migration/migrations/m2/rollback', { reason: 'The application fails on the target.' }]])
  })

  it('cancels only the chosen machines, offering none whose cutover has begun or whose cancel is asked', async () => {
    routes['POST /migration/migrations/m1/cancel'] = committed
    await openAction('m1', 'cancel')
    expect(screen.getByTestId('migration-action-consequence').textContent).toBe(CONSEQUENCE.cancel)
    // web1 landed, db1 is stopped on the source, app1's cancel is already in Git.
    expect([...screen.getByTestId('migration-cancel-machines').querySelectorAll('input')].map((i) => i.getAttribute('data-testid'))).toEqual(['migration-cancel-vm-9'])
    expect(primaryOf('cancel').disabled).toBe(true)
    fireEvent.click(screen.getByTestId('migration-cancel-vm-9'))
    fireEvent.click(primaryOf('cancel'))
    expect((await screen.findByTestId('migration-action-done')).textContent).toBe('The cancel is committed; the chosen machines stop being copied.')
    expect(writes().map((c) => [c.path, c.body])).toEqual([['/migration/migrations/m1/cancel', { vms: ['vm-9'] }]])
  })

  it('says why a cancel was refused, naming the machine whose cutover began', async () => {
    routes['POST /migration/migrations/m2/cancel'] = refusal(409, { error: 'already-cutting-over', detail: 'vm-5', vms: ['vm-5'] })
    await openAction('m2', 'cancel')
    fireEvent.click(screen.getByTestId('migration-cancel-vm-4'))
    fireEvent.click(screen.getByTestId('migration-cancel-vm-5'))
    fireEvent.click(screen.getByTestId('migration-cancel-vm-4'))
    fireEvent.click(primaryOf('cancel'))
    expect((await screen.findByTestId('migration-action-failed')).textContent).toBe(
      'The machines were not canceled: The cutover of files1 has begun; a machine whose cutover has begun cannot be canceled.',
    )
    expect(writes().map((c) => c.body)).toEqual([{ vms: ['vm-5'] }])
  })

  it('offers no cutover time on a rehearsal, which ignores it and never stops a machine on the source', async () => {
    const r1 = obj('r1', { plan: 'p1', vms: ['vm-1'], rehearsal: true }, { phase: 'Running', vms: [{ id: 'vm-1', name: 'web1', phase: 'Syncing' }] })
    routes['GET /k8s/migration'] = list(r1)
    renderAt('/migration/migrations/r1')
    await screen.findByTestId('migration-machines-table')
    await waitFor(() => expect(button('migration-action-cancel').disabled).toBe(false))
    expect(button('migration-action-cutover').disabled).toBe(true)
    expect(button('migration-action-cutover').title).toBe('A rehearsal ignores the cutover time: it lands copies and never stops a machine on the source.')
    // Landed, the rehearsal still says why, not that a cutover has begun.
    const landed = blockedOf(obj('r2', { rehearsal: true }, { phase: 'Landed', vms: [{ id: 'a', name: 'web1', phase: 'Landed' }] }))
    expect(landed.cutover).toBe('A rehearsal ignores the cutover time: it lands copies and never stops a machine on the source.')
  })

  it('says the migration reports no machine when the cancel has none to offer', async () => {
    const none = 'The migration reports no machine, so none can be chosen to cancel.'
    renderAt('/migration/migrations/m0')
    await screen.findByTestId('migration-machines-empty')
    await waitFor(() => expect(button('migration-action-rollback').disabled).toBe(false))
    expect(button('migration-action-cancel').disabled).toBe(true)
    expect(button('migration-action-cancel').title).toBe(none)
    expect(blockedOf(M0).cancel).toBe(none)
    // A failed migration that reported no machine: no promise that one comes.
    expect(blockedOf(obj('m8', { plan: 'p8' }, { phase: 'Failed' })).cancel).toBe(none)
  })
})

describe('the action dialog while a request is in flight', () => {
  it('stays open on Escape, the backdrop, the cross and Close, and shows the refusal that arrives after', async () => {
    let answer: (r: Reply) => void = () => {}
    routes['POST /migration/migrations/m2/accept'] = () =>
      new Promise<Reply>((resolve) => {
        answer = resolve
      })
    const onClose = vi.fn()
    render(<ActionDialog action="accept" name="m2" cutover="" rows={[]} onClose={onClose} onDone={() => {}} />)
    fireEvent.click(primaryOf('accept'))
    await waitFor(() => expect(writes().map((c) => c.path)).toEqual(['/migration/migrations/m2/accept']))
    expect(primaryOf('accept').disabled).toBe(true)
    fireEvent.keyDown(document, { key: 'Escape' })
    fireEvent.click(screen.getByTestId('infrastructure-modal-migration-accept'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-migration-accept-close'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-migration-accept-secondary'))
    expect(onClose).not.toHaveBeenCalled()
    answer(refusal(409, { error: 'rollback-requested' }))
    expect((await screen.findByTestId('migration-action-failed')).textContent).toBe(
      'The migration was not accepted: A rollback is requested; the migration can no longer be accepted.',
    )
    // Once the answer is in, the dialog closes again.
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(onClose).toHaveBeenCalledTimes(1)
  })
})

describe('the cutover dialog clock', () => {
  it('says a cutover time that has passed starts the cutover at once, by the injected clock', () => {
    const now = () => Date.parse('2026-12-20T12:00:00Z')
    render(<ActionDialog action="cutover" name="m2" cutover="2026-12-20T10:00:00Z" rows={[]} onClose={() => {}} onDone={() => {}} now={now} />)
    const note = 'This time has passed: the cutover starts as soon as the change is committed.'
    expect(screen.getByTestId('infrastructure-modal-migration-cutover').textContent).toContain(note)
    type('migration-cutover-at', '2026-12-20T12:01')
    expect(screen.getByTestId('infrastructure-modal-migration-cutover').textContent).not.toContain(note)
    type('migration-cutover-at', '2026-12-20T12:00')
    expect(screen.getByTestId('infrastructure-modal-migration-cutover').textContent).toContain(note)
  })
})

describe('what the page shows of a migration', () => {
  it('calls a machine migrated only in phase Landed or Accepted', () => {
    const before = ['', 'Pending', 'InitialCopy', 'Syncing', 'AwaitingCutover', 'Fencing', 'FinalSync', 'Converting', 'Landing', 'Validating']
    const after = ['RollingBack', 'RolledBack', 'Failed', 'Canceled']
    for (const p of [...before, ...after]) expect([p, migrated(p)]).toEqual([p, false])
    expect(migrated('Landed')).toBe(true)
    expect(migrated('Accepted')).toBe(true)
    const rows = machineRows(obj('m', { vms: before.filter(Boolean).map((_, i) => `v${i}`) }, { vms: before.filter(Boolean).map((p, i) => ({ id: `v${i}`, phase: p })) }))
    expect(rows.map((r) => r.migrated)).toEqual(before.filter(Boolean).map(() => false))
    // A machine whose cancel is asked and done reads canceled, no longer "cancel requested".
    expect(machineRows(M3).map((r) => [r.name, r.phase, r.cancelRequested])).toEqual([
      ['lb1', 'Landed', false],
      ['old1', 'Canceled', false],
    ])
    expect(machineRows(M1).find((r) => r.name === 'app1')?.cancelRequested).toBe(true)
  })

  it('writes times, lengths of time and reasons as the page shows them', () => {
    expect(timeText('')).toBe('—')
    expect(timeText('soon')).toBe('soon')
    expect(timeText('2026-12-21T06:00:30+04:00')).toBe('2026-12-21 02:00 UTC')
    expect([0, 59.4, 60, 3599, 3600, 7380, -5].map(durationText)).toEqual(['0 s', '59 s', '1 min 0 s', '59 min 59 s', '1 h 0 min', '2 h 3 min', '0 s'])
    expect(cutoverAt('2026-12-21T02:00')).toBe('2026-12-21T02:00:00Z')
    expect(['', '2026-12-21', '2026-13-40T02:00', '2026-12-21T02:00:00'].map(cutoverAt)).toEqual(['', '', '', ''])
    expect(inputOf('2026-12-21T06:00:00+04:00')).toBe('2026-12-21T02:00')
    expect(inputOf('')).toBe('')
    const at = '2026-12-20T10:00:00Z'
    expect(pastNote(at, Date.parse(at))).not.toBe('')
    expect(pastNote(at, Date.parse(at) - 60_000)).toBe('')
    expect(pastNote('', Date.parse(at))).toBe('')
    // Counted in characters, not in UTF-16 units.
    expect(['', '   ', 'a', 'x'.repeat(200), 'x'.repeat(201), '😀'.repeat(200), '😀'.repeat(201)].map(reasonProblem)).toEqual([
      'Say why, in 1 to 200 characters.',
      'Say why, in 1 to 200 characters.',
      '',
      '',
      'Say why, in 1 to 200 characters.',
      '',
      'Say why, in 1 to 200 characters.',
    ])
  })

  it('offers no action on a closed migration, and never accepts a rehearsal or a migration being rolled back', () => {
    const closed = blockedOf(obj('m4', { accept: true }, { phase: 'Accepted', vms: [{ id: 'a', phase: 'Accepted' }] }))
    expect(new Set(Object.values(closed))).toEqual(new Set(['The migration is accepted; it takes no more action.']))
    const rehearsal = blockedOf(obj('m5', { rehearsal: true }, { phase: 'Landed', vms: [{ id: 'a', phase: 'Landed' }] }))
    expect(rehearsal.accept).toBe('A rehearsal is never accepted.')
    expect(rehearsal.rollback).toBe('')
    const back = blockedOf(obj('m6', { rollback: { requested: true, reason: 'r' } }, { phase: 'RollingBack', vms: [{ id: 'a', phase: 'RollingBack' }] }))
    expect(back.accept).toBe('A rollback is requested; the migration can no longer be accepted.')
    expect(back.rollback).toBe('A rollback is already requested.')
    expect(back.cancel).toBe('No machine can be canceled: each is canceled or its cutover has begun.')
    const accepted = blockedOf(obj('m7', { accept: true }, { phase: 'Landed', vms: [{ id: 'a', phase: 'Landed' }] }))
    expect(accepted.accept).toBe('The migration is already accepted.')
    expect(accepted.rollback).toBe('The migration is accepted; it can no longer be rolled back.')
    expect(blockedOf(M3)).toEqual({
      cutover: 'The cutover of lb1 has begun; the time cannot change.',
      accept: '',
      rollback: '',
      cancel: 'No machine can be canceled: each is canceled or its cutover has begun.',
    })
  })

  it('turns each refusal code of the action routes into its sentence', () => {
    const nameOf = (id: string) => ({ 'vm-1': 'web1', 'vm-2': 'db1' })[id] ?? id
    expect(actionSentence('cancel', 422, { error: 'vm-not-in-migration', vms: ['vm-1', 'vm-8'] }, nameOf)).toBe('The migration holds no machine web1, vm-8.')
    expect(actionSentence('cancel', 422, { error: 'invalid-vms' })).toBe('Choose at least one machine.')
    expect(actionSentence('rollback', 409, { error: 'already-accepted' })).toBe('The migration is accepted; it can no longer be rolled back.')
    expect(actionSentence('rollback', 422, { error: 'invalid-reason' })).toBe('Say why, in 1 to 200 characters.')
    expect(actionSentence('accept', 409, { error: 'rehearsal' })).toBe('A rehearsal is never accepted. Start a migration that is not a rehearsal.')
    expect(actionSentence('accept', 409, { error: 'rollback-requested' })).toBe('A rollback is requested; the migration can no longer be accepted.')
    expect(actionSentence('cutover', 422, { error: 'invalid-cutover' })).toBe('The cutover time is not a time the route takes.')
    expect(actionSentence('cutover', 404, { error: 'migration-not-found' })).toBe('This migration is no longer in Git.')
    expect(actionSentence('accept', 403, { error: 'migration-not-found' })).toBe(refusalSentence(403, {}))
    const other = { error: 'commit-failed', message: 'Git refused the push.' }
    expect(actionSentence('accept', 502, other)).toBe(refusalSentence(502, other))
  })
})
