/**
 * sources.test.tsx — the Sources tab of /migration on a stubbed catalyst-api:
 * the tab strip, the live list of the kind in the namespace of the migration
 * objects over every page, the cells of a source, the empty and failed states,
 * the new-source write and the login stored next at the epoch the spec names,
 * the login of a higher epoch that commits the spec with the new epoch and the
 * list read again after it, the retry that only commits the spec, the refusals as
 * sentences, and the controls disabled with their reason for a person who may
 * not change the migration objects or whose session has expired. The replies are
 * the migration routes' own.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { MigrationLayout } from './MigrationLayout'
import { NOT_AN_ADMIN, READING_RIGHTS } from './SourcesPage'
import { EMPTY_SOURCE, credentialProblems, proposedEpoch, sourceCells, sourceProblems, sourceSpec } from './model'
import { NOT_ALLOWED, TRY_AGAIN, nameProblem, readyText, refusalSentence, type MigrationObject } from './migration.api'

const who = vi.hoisted(() => ({ email: 'ana@example.org', tier: 'admin', roles: [] as string[], orgScoped: false }))
const dep = vi.hoisted(() => ({ id: 'd1' as string | null, loading: false }))
// The kinds each list subscribes to, by the kind in its query key.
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

const THUMB = Array.from({ length: 20 }, (_, i) => (i + 10).toString(16).padStart(2, '0')).join(':')
const DIGEST = `harbor.example/vm/vddk@sha256:${'a'.repeat(64)}`

function source(name: string, spec: Record<string, unknown>, status?: MigrationObject['status'], extra: Partial<MigrationObject['metadata']> = {}): MigrationObject {
  return { metadata: { name, namespace: 'vm-migration-system', ...extra }, spec, ...(status ? { status } : {}) }
}

const VC = source(
  'vc1',
  { type: 'vsphere', url: 'https://vc1.example/sdk', thumbprint: THUMB, credentials: { name: 'vc1', epoch: 2 } },
  { conditions: [{ type: 'Ready', status: 'True', reason: 'Connected', message: 'reached' }], product: 'VMware vCenter Server 8.0.2' },
)
const IMG = source('disks', { type: 'image', limits: { connectionsPerHost: 2, machinesInFlight: 4 } }, { conditions: [{ type: 'Ready', status: 'False', reason: 'NoImages' }] })

interface Reply {
  status: number
  body?: unknown
}
type Route = (body: unknown, query: URLSearchParams) => Reply | Promise<Reply>
type Routes = Record<string, Reply | Route>
let routes: Routes
let calls: { method: string; path: string; query: URLSearchParams; body: unknown; ifMatch: string | null }[]

/** The path of a call after the API base: /k8s/<kind> of the Sovereign, /migration/…, /whoami. */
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
const list = (...items: MigrationObject[]): Reply => ok({ kind: 'sourceprovider', cluster: 'sovereign-x.example', items, ageSeconds: 1 })
const committed: Reply = { status: 202, body: { changeId: 'c1', commit: '0123456789abcdef0123', state: 'committed' } }
const stored: Reply = { status: 204 }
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
    'GET /k8s/sourceprovider': list(VC, IMG),
    'GET /k8s/migrationplan': list(),
    'GET /k8s/networkmap': list(),
    'GET /k8s/storagemap': list(),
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
    createRoute({ getParentRoute: () => root, path: '/migration/sources', component: () => <MigrationLayout tab="sources" /> }),
    createRoute({ getParentRoute: () => root, path: '/migration/plans', component: () => <MigrationLayout tab="plans" /> }),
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
const rowTexts = () => screen.getAllByTestId('migration-source-row').map((tr) => [...tr.querySelectorAll('td')].map((td) => td.textContent))
const type = (id: string, value: string) => fireEvent.change(screen.getByTestId(id), { target: { value } })
const save = (id: string) => fireEvent.click(screen.getByTestId(`infrastructure-modal-${id}-primary`))

/** Clicks a control once the person's rights are read and it is enabled. */
async function press(id: string) {
  const b = (await screen.findByTestId(id)) as HTMLButtonElement
  await waitFor(() => expect(b.disabled).toBe(false))
  fireEvent.click(b)
}

/** Fills the new-source dialog with a valid vCenter server. */
function fillVsphere(name: string) {
  type('migration-source-name', name)
  type('migration-source-url', ' https://vc2.example/sdk ')
  type('migration-source-thumbprint', THUMB)
  type('migration-source-epoch', '3')
  type('migration-source-library', DIGEST)
  type('migration-source-cidrs', '192.0.2.10/32, 192.0.2.64/27\n2001:db8::/64')
}

describe('the Sources tab of /migration', () => {
  it('reads the sources of the namespace live and shows the cells of each', async () => {
    renderAt('/migration/sources')
    await screen.findByTestId('migration-sources-table')
    expect(screen.getByTestId('migration-tab-sources').getAttribute('aria-selected')).toBe('true')
    expect(screen.getByTestId('migration-tab-plans').getAttribute('aria-selected')).toBe('false')
    expect(live.kinds.get('sourceprovider')).toEqual(['sourceprovider'])
    const read = calls.find((c) => c.path === '/k8s/sourceprovider')
    expect(read?.query.get('namespace')).toBe('vm-migration-system')
    expect(read?.query.get('limit')).toBe('5000')
    // Sorted by name: disks before vc1.
    expect(rowTexts()).toEqual([
      ['disks', 'disk image files', '—', 'not ready: NoImages', '—', '—', ''],
      ['vc1', 'vCenter server', 'https://vc1.example/sdk', 'ready', 'vc1, epoch 2', 'VMware vCenter Server 8.0.2', 'Set login'],
    ])
  })

  it('switches to the Plans tab by its route', async () => {
    const router = renderAt('/migration/sources')
    fireEvent.click(await screen.findByTestId('migration-tab-plans'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/migration/plans'))
    await screen.findByTestId('migration-plans-empty')
  })

  it('says when no source is registered and when the list cannot be read', async () => {
    routes['GET /k8s/sourceprovider'] = list()
    renderAt('/migration/sources')
    expect((await screen.findByTestId('migration-sources-empty')).textContent).toBe(
      'No source is registered. A source is a vCenter server, or disk image files fetched by address.',
    )
    cleanup()
    routes['GET /k8s/sourceprovider'] = refusal(503, { error: 'cache-unavailable', detail: 'The cluster cache is not ready.' })
    renderAt('/migration/sources')
    expect((await screen.findByTestId('migration-sources-error')).querySelector('p')?.textContent).toBe(
      'The list could not be read: The cluster cache is not ready.',
    )
  })

  it('shows the Sovereign being read, and no Sovereign', async () => {
    dep.loading = true
    renderAt('/migration/sources')
    expect((await screen.findByTestId('migration-loading')).textContent).toBe('Reading the Sovereign…')
    cleanup()
    dep.loading = false
    dep.id = null
    renderAt('/migration/sources')
    expect((await screen.findByTestId('migration-no-sovereign')).textContent).toBe('No Sovereign is selected.')
    expect(calls.filter((c) => c.path.startsWith('/k8s/'))).toEqual([])
  })

  it('registers a vCenter server, then stores its login at the epoch the spec names', async () => {
    routes['PUT /migration/source-providers/vc2'] = committed
    routes['PUT /migration/source-providers/vc2/credentials'] = stored
    renderAt('/migration/sources')
    await screen.findByTestId('migration-sources-table')
    await press('migration-new-source')
    fillVsphere('vc2')
    save('migration-source')
    await screen.findByTestId('migration-credential-epoch')
    expect(writes()).toEqual([
      {
        method: 'PUT',
        path: '/migration/source-providers/vc2',
        query: expect.anything(),
        body: {
          spec: {
            type: 'vsphere',
            url: 'https://vc2.example/sdk',
            thumbprint: THUMB.toUpperCase(),
            // The credential is named by the source: the route refuses any other name.
            credentials: { name: 'vc2', epoch: 3 },
            readPath: 'vddk',
            diskLibrary: { image: DIGEST },
            limits: { connectionsPerHost: 2, machinesInFlight: 4 },
            networkCIDRs: ['192.0.2.10/32', '192.0.2.64/27', '2001:db8::/64'],
          },
        },
        // A create: a source of the same name is refused, never replaced.
        ifMatch: 'absent',
      },
    ])
    expect(screen.queryByTestId('infrastructure-modal-migration-source')).toBeNull()
    expect((screen.getByTestId('migration-credential-epoch') as HTMLInputElement).value).toBe('3')
    type('migration-credential-username', ' svc-migrate@vsphere.local ')
    type('migration-credential-password', 's3cret pass')
    save('migration-credential')
    await waitFor(() => expect(screen.queryByTestId('migration-credential-epoch')).toBeNull())
    // The epoch the spec names: the spec is not written again.
    expect(writes().slice(1).map((c) => [c.method, c.path, c.body])).toEqual([
      ['PUT', '/migration/source-providers/vc2/credentials', { epoch: 3, username: 'svc-migrate@vsphere.local', password: 's3cret pass' }],
    ])
  })

  it('registers disk image files without a login and without the fields of a server', async () => {
    routes['PUT /migration/source-providers/imgs'] = committed
    renderAt('/migration/sources')
    await screen.findByTestId('migration-sources-table')
    await press('migration-new-source')
    type('migration-source-type', 'image')
    expect(screen.queryByTestId('migration-source-url')).toBeNull()
    type('migration-source-name', 'imgs')
    type('migration-source-inflight', '10')
    save('migration-source')
    await waitFor(() => expect(screen.queryByTestId('infrastructure-modal-migration-source')).toBeNull())
    expect(writes().map((c) => [c.path, c.body])).toEqual([['/migration/source-providers/imgs', { spec: { type: 'image', limits: { connectionsPerHost: 2, machinesInFlight: 10 } } }]])
    expect(screen.queryByTestId('migration-credential-epoch')).toBeNull()
  })

  it('writes nothing while the form has problems, and says each', async () => {
    renderAt('/migration/sources')
    await screen.findByTestId('migration-sources-table')
    await press('migration-new-source')
    expect(screen.queryByTestId('migration-source-problems')).toBeNull()
    type('migration-source-name', 'VC_2')
    type('migration-source-url', 'http://vc2.example')
    type('migration-source-cidrs', '192.0.2.300/32')
    save('migration-source')
    const items = [...(await screen.findByTestId('migration-source-problems')).querySelectorAll('li')].map((li) => li.textContent)
    expect(items).toEqual([
      'The name holds only lower-case letters, digits and hyphens, and begins and ends with a letter or a digit.',
      'The address of the server begins with https://.',
      'The thumbprint is the SHA-1 fingerprint of the certificate: 20 hex pairs joined by colons.',
      'The disk library image is pinned by digest: it ends in @sha256: and 64 hex digits.',
      '192.0.2.300/32 is not an address range such as 192.0.2.10/32.',
    ])
    expect(writes()).toEqual([])
  })

  it('says the refusal of the route as a sentence and keeps the dialog open', async () => {
    routes['PUT /migration/source-providers/vc2'] = refusal(422, { error: 'schema-invalid', fields: [{ path: 'spec.networkCIDRs[0]', message: 'must be a CIDR' }] })
    renderAt('/migration/sources')
    await screen.findByTestId('migration-sources-table')
    await press('migration-new-source')
    fillVsphere('vc2')
    save('migration-source')
    expect((await screen.findByTestId('migration-source-failed')).textContent).toBe(
      'The spec does not match the schema of the kind: spec.networkCIDRs[0]: must be a CIDR.',
    )
    expect(screen.queryByTestId('migration-credential-epoch')).toBeNull()
    // A source of the same name already exists: the create is refused, never a replace.
    routes['PUT /migration/source-providers/vc2'] = refusal(409, { error: 'conflict', detail: 'the file changed since it was read' })
    save('migration-source')
    await waitFor(() => expect(screen.getByTestId('migration-source-failed').textContent).toBe('A source named vc2 already exists. Choose another name.'))
    expect(screen.getByTestId('infrastructure-modal-migration-source')).toBeTruthy()
    expect(screen.queryByTestId('migration-credential-epoch')).toBeNull()
    expect(writes().map((c) => [c.path, c.ifMatch])).toEqual([
      ['/migration/source-providers/vc2', 'absent'],
      ['/migration/source-providers/vc2', 'absent'],
    ])
  })

  it('replaces a login at the next epoch and commits the spec with it', async () => {
    routes['PUT /migration/source-providers/vc1/credentials'] = stored
    routes['PUT /migration/source-providers/vc1'] = committed
    renderAt('/migration/sources')
    await press('migration-source-login-vc1')
    // vc1 is connected at epoch 2: the replacement is proposed at 3.
    expect((screen.getByTestId('migration-credential-epoch') as HTMLInputElement).value).toBe('3')
    type('migration-credential-username', 'svc')
    type('migration-credential-password', 'p')
    const reads = calls.filter((c) => c.path === '/k8s/sourceprovider').length
    const next = { ...VC.spec, credentials: { name: 'vc1', epoch: 3 } }
    routes['GET /k8s/sourceprovider'] = list(source('vc1', next, VC.status), IMG)
    save('migration-credential')
    await waitFor(() => expect(screen.queryByTestId('migration-credential-epoch')).toBeNull())
    expect(writes().map((c) => [c.path, c.body])).toEqual([
      ['/migration/source-providers/vc1/credentials', { epoch: 3, username: 'svc', password: 'p' }],
      ['/migration/source-providers/vc1', { spec: next }],
    ])
    // The list is read again after the write, ahead of the event.
    await waitFor(() => expect(rowTexts()[1][4]).toBe('vc1, epoch 3'))
    expect(calls.filter((c) => c.path === '/k8s/sourceprovider').length).toBeGreaterThan(reads)
  })

  it('reads every page of the list and never shows an object of another namespace', async () => {
    routes['GET /k8s/sourceprovider'] = (_body, query) =>
      query.get('continue') === 'p2'
        ? list(source('elsewhere', { type: 'image' }, undefined, { namespace: 'other' }), VC)
        : ok({ kind: 'sourceprovider', items: [IMG], continue: 'p2' })
    renderAt('/migration/sources')
    await screen.findByTestId('migration-sources-table')
    expect(rowTexts().map((r) => r[0])).toEqual(['disks', 'vc1'])
    expect(screen.queryByText('elsewhere')).toBeNull()
    const pages = calls.filter((c) => c.path === '/k8s/sourceprovider')
    expect(pages.map((c) => [c.query.get('continue'), c.query.get('namespace')])).toEqual([
      [null, 'vm-migration-system'],
      ['p2', 'vm-migration-system'],
    ])
  })

  it('stops at a stored epoch, and says a spec left at the old epoch', async () => {
    routes['PUT /migration/source-providers/vc1/credentials'] = refusal(409, { error: 'epoch-exists' })
    renderAt('/migration/sources')
    await press('migration-source-login-vc1')
    type('migration-credential-username', 'svc')
    type('migration-credential-password', 'p')
    save('migration-credential')
    expect((await screen.findByTestId('migration-credential-failed')).textContent).toBe('A credential of this epoch is already stored. Choose a higher epoch.')
    expect(writes().map((c) => c.path)).toEqual(['/migration/source-providers/vc1/credentials'])

    routes['PUT /migration/source-providers/vc1/credentials'] = stored
    routes['PUT /migration/source-providers/vc1'] = refusal(503, { error: 'git-unavailable' })
    type('migration-credential-epoch', '4')
    type('migration-credential-password', 'p')
    save('migration-credential')
    await waitFor(() =>
      expect(screen.getByTestId('migration-credential-failed').textContent).toBe(`The login is stored at epoch 4, but the source still names epoch 2: ${TRY_AGAIN}`),
    )

    // The retry stores nothing again (the route would refuse the stored epoch): it only commits the spec.
    routes['PUT /migration/source-providers/vc1/credentials'] = refusal(409, { error: 'epoch-exists' })
    routes['PUT /migration/source-providers/vc1'] = committed
    expect(screen.getByTestId('infrastructure-modal-migration-credential-primary').textContent).toBe('Commit the epoch')
    save('migration-credential')
    await waitFor(() => expect(screen.queryByTestId('migration-credential-epoch')).toBeNull())
    const spec = { spec: { ...VC.spec, credentials: { name: 'vc1', epoch: 4 } } }
    expect(writes().slice(1).map((c) => [c.path, c.body])).toEqual([
      ['/migration/source-providers/vc1/credentials', { epoch: 4, username: 'svc', password: 'p' }],
      ['/migration/source-providers/vc1', spec],
      ['/migration/source-providers/vc1', spec],
    ])
  })

  it('refuses an epoch below the one the source names, without writing', async () => {
    renderAt('/migration/sources')
    await press('migration-source-login-vc1')
    type('migration-credential-epoch', '1')
    save('migration-credential')
    const items = [...(await screen.findByTestId('migration-credential-problems')).querySelectorAll('li')].map((li) => li.textContent)
    expect(items).toEqual(['The source names epoch 2: a login is stored at that epoch or a higher one.', 'Give the user name.', 'Give the password.'])
    expect(writes()).toEqual([])
  })

  it('disables the changes with the reason for a viewer', async () => {
    who.tier = 'viewer'
    let answer: () => void = () => undefined
    const asked = new Promise<void>((resolve) => {
      answer = () => resolve()
    })
    const whoami = routes['GET /whoami'] as Route
    routes['GET /whoami'] = async (body, query) => {
      await asked
      return whoami(body, query)
    }
    renderAt('/migration/sources')
    const login = await screen.findByTestId('migration-source-login-vc1')
    // While the session is read, the reason says so.
    expect(screen.getByTestId('migration-new-source').getAttribute('title')).toBe(READING_RIGHTS)
    expect(login.getAttribute('title')).toBe(READING_RIGHTS)
    answer()
    await waitFor(() => expect(screen.getByTestId('migration-new-source').getAttribute('title')).toBe(NOT_AN_ADMIN))
    expect((screen.getByTestId('migration-new-source') as HTMLButtonElement).disabled).toBe(true)
    expect((login as HTMLButtonElement).disabled).toBe(true)
    expect(login.getAttribute('title')).toBe(NOT_AN_ADMIN)
  })

  it('says an expired session as the reason of the disabled controls', async () => {
    routes['GET /whoami'] = refusal(401, { error: 'unauthorized' })
    renderAt('/migration/sources')
    const login = await screen.findByTestId('migration-source-login-vc1')
    const expired = 'Your session has expired: sign in again.'
    await waitFor(() => expect(screen.getByTestId('migration-new-source').getAttribute('title')).toBe(expired))
    expect((screen.getByTestId('migration-new-source') as HTMLButtonElement).disabled).toBe(true)
    expect((login as HTMLButtonElement).disabled).toBe(true)
    expect(login.getAttribute('title')).toBe(expired)
  })
})

describe('the functions of the Sources tab', () => {
  it('reads the Ready condition against the observed generation', () => {
    expect(readyText(source('a', {}, { observedGeneration: 1, conditions: [{ type: 'Ready', status: 'True' }] }, { generation: 2 }))).toBe('not observed yet')
    expect(readyText(source('a', {}))).toBe('—')
    expect(readyText(source('a', {}, { conditions: [{ type: 'Ready', status: 'Unknown' }] }))).toBe('unknown')
    expect(sourceCells(source('a', { type: 'ova' }))).toEqual(['a', 'ova', '—', '—', '—', '—'])
  })

  it('proposes the epoch of a source never logged in, the next one otherwise', () => {
    expect(proposedEpoch(source('a', { credentials: { epoch: 2 } }))).toBe(2)
    expect(proposedEpoch(source('a', { credentials: { epoch: 2 } }, { conditions: [{ type: 'Ready', status: 'False', reason: 'CredentialNotMounted' }] }))).toBe(2)
    expect(proposedEpoch(VC)).toBe(3)
    expect(proposedEpoch(source('a', {}))).toBe(1)
    expect(credentialProblems(0, '0', 'u', 'p')).toEqual(['The epoch is a whole number of at least 1.'])
    // The login of the epoch is stored already: the retry asks for neither the user name nor the password.
    expect(credentialProblems(2, '4', '', '', 4)).toEqual([])
    expect(credentialProblems(2, '5', '', '', 4)).toEqual(['Give the user name.', 'Give the password.'])
  })

  it('checks the limits and keeps a forbidden field out of the spec', () => {
    const img = { ...EMPTY_SOURCE, name: 'i', type: 'image' as const, connectionsPerHost: '9', machinesInFlight: '0', url: 'https://x' }
    expect(sourceProblems(img)).toEqual(['Disks read at once from one host is a whole number from 1 to 8.', 'Machines in flight is a whole number from 1 to 50.'])
    expect(sourceSpec({ ...img, connectionsPerHost: '1', machinesInFlight: '1' })).toEqual({ type: 'image', limits: { connectionsPerHost: 1, machinesInFlight: 1 } })
    expect(nameProblem('a'.repeat(64))).toBe('The name is longer than 63 characters.')
  })

  it('says every refusal of the routes as a sentence', () => {
    expect(refusalSentence(403, {})).toBe(NOT_ALLOWED)
    expect(refusalSentence(422, { error: 'flavor-unknown', flavors: ['s3.large', 'c7.xlarge'] })).toBe('A flavor is not offered for virtual machines. Offered: s3.large, c7.xlarge.')
    expect(refusalSentence(409, { error: 'in-use', by: [{ kind: 'MigrationPlan', name: 'p1' }, { kind: 'Migration', name: 'm1' }] })).toBe('It is still used by plan p1, migration m1.')
    expect(refusalSentence(503, { error: 'secret-store-unavailable' })).toBe('The secret store cannot be reached. Try again in a moment.')
    expect(refusalSentence(503, { error: 'source-unreachable' })).toBe('The source cannot be reached.')
    expect(refusalSentence(504, { error: 'source-timeout' })).toBe('The source did not answer within 30 seconds.')
    expect(refusalSentence(422, { error: 'credentials-name' })).toBe('The credential of a source is named by the source itself.')
    expect(refusalSentence(409, { error: 'conflict' })).toBe('Someone else changed this object. Read it again before saving.')
    expect(refusalSentence(500, { message: ' boom ' })).toBe('boom')
    expect(refusalSentence(502, {})).toBe('The server answered 502.')
  })
})
