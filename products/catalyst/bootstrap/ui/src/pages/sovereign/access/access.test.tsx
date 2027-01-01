/**
 * access.test.tsx — the route group /access (ACC-122) on a stubbed catalyst-api:
 * the tab strip, the state of a Sovereign without bp-guacamole, the empty
 * state of each tab, a failed read that says so without the raw reply and
 * reads again, and the writes behind each primary action — add and edit a
 * target (the edit reads the target again just before its save and writes only
 * the fields the person changed, so another admin's change stays), request
 * access, approve, reject, end a grant — with Approve disabled and its reason
 * when the signed-in person may not give it, and Connect opening the access
 * client in a new tab. The replies are the routes' own (catalyst-api
 * internal/accessintent routes.go, targets.go, grants.go); the sentence of a
 * refusal is the route's only for a refusal of the caller's own mistake.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { AccessLayout } from './AccessLayout'
import { OWN_SESSION, SessionReviewPage } from './SessionReviewPage'
import { AccessError, CHANGED, NOT_ALLOWED, deleteTarget, type AccessGrantRow, type AccessSessionObject, type AccessTargetRow } from './access.api'

const who = vi.hoisted(() => ({ email: 'ana@example.org', tier: 'admin', roles: [] as string[], orgScoped: false }))
// The kinds each read of the access pages subscribes to, by the read's name in its query key.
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
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: who.orgScoped, org: who.orgScoped ? 'acme' : null, loading: false }) }))
vi.mock('@/shared/lib/useSession', () => ({ useSession: () => ({ signedIn: true, email: who.email, sub: 's', tier: who.tier, roles: who.roles, loading: false, refetch: () => {}, signOut: async () => {} }) }))
vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'x.example' },
  detectMode: async () => ({ mode: 'sovereign', sovereignFQDN: 'x.example' }),
}))

const DB: AccessTargetRow = {
  namespace: 'shop',
  name: 'db',
  displayName: 'Shop database',
  kind: 'pod',
  selector: { app: 'db' },
  approvalRequired: true,
  approvalCount: 1,
  approverMinTier: 'admin',
  requesterMinTier: 'developer',
  maxDuration: '2h',
  ready: 'True',
  mayRequest: true,
  mayApprove: true,
}

function grant(over: Partial<AccessGrantRow>): AccessGrantRow {
  return {
    namespace: 'shop',
    name: 'g1',
    target: 'db',
    subject: 'bo@example.org',
    reason: 'restore the orders table',
    notBefore: '2026-12-09T10:00:00Z',
    notAfter: '2026-12-09T11:00:00Z',
    approvals: [],
    approvalsNeeded: 1,
    suspended: false,
    phase: 'Pending',
    inForce: false,
    message: '',
    ...over,
  }
}

interface Reply {
  status: number
  body: unknown
  // A reply in plain text instead of JSON, as the generic routes can answer.
  text?: string
}
type Routes = Record<string, Reply | ((body: unknown) => Reply)>
let routes: Routes
let calls: { method: string; path: string; body: unknown }[]
// The headers of each call, by the index of the call.
let heads: Headers[]

function install() {
  calls = []
  heads = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://h')
      const method = (init?.method ?? 'GET').toUpperCase()
      const path = url.pathname.replace(/^.*\/v1\/sovereigns\/d1/, '')
      const body = init?.body ? JSON.parse(String(init.body)) : undefined
      calls.push({ method, path, body })
      heads.push(new Headers(init?.headers))
      const r = routes[`${method} ${path}`]
      const reply = typeof r === 'function' ? r(body) : (r ?? { status: 404, body: { error: 'no-route', message: `no route ${method} ${path}` } })
      return reply.text !== undefined
        ? new Response(reply.text, { status: reply.status, headers: { 'Content-Type': 'text/plain' } })
        : new Response(JSON.stringify(reply.body), { status: reply.status, headers: { 'Content-Type': 'application/json' } })
    }),
  )
}

const ok = (body: unknown): Reply => ({ status: 200, body })
// The 202 of a change the route committed and the cluster applied (accessintent routes.go submitted).
const applied = (extra: Record<string, unknown>): Reply => ({ status: 202, body: { ...extra, changeId: 'c1', commit: 'abc1234', noop: false, state: 'applied' } })
const NOT_SYNCED = (kind: string): Reply => ({ status: 503, body: { error: 'cache-not-synced', message: `the cache has not listed the ${kind} objects of the primary region yet` } })

beforeEach(() => {
  who.email = 'ana@example.org'
  who.tier = 'admin'
  who.roles = []
  who.orgScoped = false
  live.kinds.clear()
  routes = {
    'GET /access/targets': ok({ items: [DB] }),
    'GET /access/grants': ok({ items: [] }),
    'GET /k8s/accesssession': ok({ items: [], continue: '' }),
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
    createRoute({ getParentRoute: () => root, path: '/access', component: () => <AccessLayout tab="targets" /> }),
    createRoute({ getParentRoute: () => root, path: '/access/requests', component: () => <AccessLayout tab="requests" /> }),
    createRoute({ getParentRoute: () => root, path: '/access/mine', component: () => <AccessLayout tab="mine" /> }),
    createRoute({ getParentRoute: () => root, path: '/access/sessions', component: () => <AccessLayout tab="sessions" /> }),
    createRoute({ getParentRoute: () => root, path: '/access/sessions/shop/s1', component: () => <SessionReviewPage namespace="shop" name="s1" /> }),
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
const optionsOf = (testid: string) =>
  within(screen.getByTestId(testid))
    .getAllByRole('option')
    .map((o) => o.textContent)

describe('the route group /access', () => {
  it('has one tab strip whose tabs move to their own address, each read live on the kinds it shows', async () => {
    const router = renderAt('/access')
    expect((await screen.findByTestId('access-tab-targets')).getAttribute('aria-selected')).toBe('true')
    fireEvent.click(screen.getByTestId('access-tab-requests'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/access/requests'))
    expect((await screen.findByTestId('access-tab-requests')).getAttribute('aria-selected')).toBe('true')
    fireEvent.click(screen.getByTestId('access-tab-sessions'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/access/sessions'))
    await screen.findByTestId('access-session-empty')
    expect(Object.fromEntries(live.kinds)).toEqual({
      targets: ['accesstarget'],
      grants: ['accessgrant', 'accesstarget'],
      'session-list': ['accesssession'],
    })
  })

  it('says once that access is not installed when the routes answer access-not-installed', async () => {
    routes['GET /access/targets'] = { status: 404, body: { error: 'access-not-installed', message: 'bp-guacamole is not installed' } }
    renderAt('/access/requests')
    expect((await screen.findByTestId('access-not-installed')).textContent).toBe(
      'Access is not installed on this Sovereign.' +
        'Install the Blueprint bp-guacamole to grant time-bound, approved and recorded access to the pods of this Sovereign.',
    )
    expect(screen.queryByTestId('access-requests')).toBeNull()
  })

  it('shows the empty state of each tab, in its own words for the tier of the person', async () => {
    routes['GET /access/targets'] = ok({ items: [] })
    renderAt('/access')
    expect((await screen.findByTestId('access-targets-empty')).textContent).toBe('No target yet. A target names the pods a person may ask to reach; add the first one.')
    cleanup()
    who.tier = 'developer'
    renderAt('/access')
    expect((await screen.findByTestId('access-targets-empty')).textContent).toBe('No target yet. A target names the pods a person may ask to reach; an admin adds it.')
    cleanup()
    renderAt('/access/requests')
    expect((await screen.findByTestId('access-requests-empty')).textContent).toBe('No request waits for an approval.')
    cleanup()
    renderAt('/access/mine')
    expect((await screen.findByTestId('access-mine-empty')).textContent).toBe('You have no access yet. Ask for it on a target and another person approves it.')
    expect(((screen.getByTestId('access-mine-request')) as HTMLButtonElement).disabled).toBe(true)
    expect(screen.getByTestId('access-mine-request-reason').textContent).toBe('No target lets your tier ask for access.')
    cleanup()
    renderAt('/access/sessions')
    expect((await screen.findByTestId('access-session-empty')).textContent).toBe('No session yet. A session starts when a person with access connects.')
  })

  it('says a read failed without the raw reply, JSON or plain text, and reads again', async () => {
    routes['GET /access/grants'] = { status: 503, text: 'k8scache disabled', body: null }
    renderAt('/access/requests')
    let failed = (await screen.findByTestId('access-error')).textContent ?? ''
    expect(failed).toContain('The server answered 503.')
    expect(failed).not.toContain('k8scache')
    cleanup()
    routes['GET /access/grants'] = NOT_SYNCED('accessgrant')
    renderAt('/access/requests')
    failed = (await screen.findByTestId('access-error')).textContent ?? ''
    expect(failed).toContain('The server answered 503.')
    expect(failed).not.toContain('cache')
    const before = calls.filter((c) => c.path === '/access/grants').length
    routes['GET /access/grants'] = ok({ items: [] })
    fireEvent.click(screen.getByTestId('access-error-retry'))
    expect((await screen.findByTestId('access-requests-empty'))).toBeTruthy()
    expect(calls.filter((c) => c.path === '/access/grants').length).toBeGreaterThan(before)
  })
})

describe('Targets', () => {
  it('disables Add target below the admin tier, with the reason, and takes the tier from the realm roles too', async () => {
    // The buttons of a row the person sees, once the targets are read.
    const buttonsOf = (row: HTMLElement) => within(row).queryAllByRole('button').map((b) => b.getAttribute('data-testid'))
    who.tier = 'developer'
    renderAt('/access')
    let row = await screen.findByTestId('access-target-row')
    expect(buttonsOf(row)).toEqual(['access-target-request'])
    expect(((screen.getByTestId('access-target-add')) as HTMLButtonElement).disabled).toBe(true)
    expect((screen.getByTestId('access-target-add-reason')).textContent).toBe('Adding a target needs the admin tier or above.')
    cleanup()
    // A Sovereign session whose tier claim is developer and whose realm role is catalyst-admin: the route takes the higher, admin.
    who.roles = ['catalyst-admin']
    renderAt('/access')
    row = await screen.findByTestId('access-target-row')
    expect(buttonsOf(row)).toEqual(['access-target-request', 'access-target-edit', 'access-target-delete'])
    expect(((screen.getByTestId('access-target-add')) as HTMLButtonElement).disabled).toBe(false)
    expect(screen.queryByTestId('access-target-add-reason')).toBeNull()
    cleanup()
    // A Sovereign session without a tier claim whose realm role is catalyst-admin: admin too.
    who.tier = ''
    renderAt('/access')
    row = await screen.findByTestId('access-target-row')
    expect(buttonsOf(row)).toEqual(['access-target-request', 'access-target-edit', 'access-target-delete'])
    expect(((screen.getByTestId('access-target-add')) as HTMLButtonElement).disabled).toBe(false)
  })

  it('offers Request only on a target the person may request', async () => {
    routes['GET /access/targets'] = ok({ items: [DB, { ...DB, name: 'vault', mayRequest: false }] })
    renderAt('/access')
    const rows = await screen.findAllByTestId('access-target-row')
    expect(rows.map((r) => within(r).queryByTestId('access-target-request') !== null)).toEqual([true, false])
  })

  it('adds a target through a create-only PUT with the spec of the dialog, its defaults, and the conflict of one that exists', async () => {
    routes['PUT /access/targets/shop/cache'] = applied({ target: { ...DB, name: 'cache' } })
    renderAt('/access')
    fireEvent.click(await screen.findByTestId('access-target-add'))
    expect(optionsOf('access-target-approver-tier')).toEqual(['operator', 'admin', 'owner'])
    expect(optionsOf('access-target-requester-tier')).toEqual(['developer', 'operator', 'admin', 'owner'])
    fireEvent.change(screen.getByTestId('access-target-namespace'), { target: { value: 'shop' } })
    fireEvent.change(screen.getByTestId('access-target-name'), { target: { value: 'cache' } })
    fireEvent.change(screen.getByTestId('access-target-selector'), { target: { value: 'app=cache\ntier=hot' } })
    fireEvent.change(screen.getByTestId('access-target-count'), { target: { value: '2' } })
    fireEvent.change(screen.getByTestId('access-target-requester-tier'), { target: { value: 'developer' } })
    fireEvent.change(screen.getByTestId('access-target-max'), { target: { value: '30m' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    await waitFor(() => expect(writes()).toHaveLength(1))
    expect(writes()[0]).toEqual({
      method: 'PUT',
      path: '/access/targets/shop/cache',
      body: {
        spec: {
          kind: 'pod',
          pod: { selector: { app: 'cache', tier: 'hot' } },
          policy: { approval: { required: true, count: 2, approvers: { minTier: 'admin' } }, maxDuration: '30m', requesters: { minTier: 'developer' } },
        },
      },
    })
    expect(writeHeader('If-Match')).toEqual(['absent'])
    cleanup()
    // An untouched dialog: one approval of an admin, asked by an admin, for 1h. The target exists: the route answers 409.
    install()
    routes['PUT /access/targets/shop/web'] = {
      status: 409,
      body: { error: 'conflict', message: 'gitwrite: clusters/x.example/intent/access/accesstargets/shop/web.yaml changed: want absent, current 3f2a9c1', currentRevision: '3f2a9c1' },
    }
    renderAt('/access')
    fireEvent.click(await screen.findByTestId('access-target-add'))
    fireEvent.change(screen.getByTestId('access-target-namespace'), { target: { value: 'shop' } })
    fireEvent.change(screen.getByTestId('access-target-name'), { target: { value: 'web' } })
    fireEvent.change(screen.getByTestId('access-target-selector'), { target: { value: 'app=web' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    expect((await screen.findByTestId('access-target-failed')).textContent).toBe('A target shop/web exists: edit it from its row.')
    expect(writes()).toEqual([
      {
        method: 'PUT',
        path: '/access/targets/shop/web',
        body: {
          spec: {
            kind: 'pod',
            pod: { selector: { app: 'web' } },
            policy: { approval: { required: true, count: 1, approvers: { minTier: 'admin' } }, maxDuration: '1h', requesters: { minTier: 'admin' } },
          },
        },
      },
    ])
    expect(writeHeader('If-Match')).toEqual(['absent'])
  })

  it('refuses a bad name, a target without pods, a window out of 5m to 12h and a count out of 1 to 5 before it sends', async () => {
    renderAt('/access')
    fireEvent.click(await screen.findByTestId('access-target-add'))
    fireEvent.change(screen.getByTestId('access-target-namespace'), { target: { value: 'shop' } })
    fireEvent.change(screen.getByTestId('access-target-name'), { target: { value: 'cache' } })
    fireEvent.change(screen.getByTestId('access-target-max'), { target: { value: '13h' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    const p = await screen.findByTestId('access-target-problems')
    expect(within(p).getAllByRole('listitem').map((li) => li.textContent)).toEqual([
      'The pods are named by at least one label, one key=value a line.',
      'The longest window is between 5m and 12h, written like 30m or 2h.',
    ])
    fireEvent.change(screen.getByTestId('access-target-name'), { target: { value: 'Cache' } })
    fireEvent.change(screen.getByTestId('access-target-selector'), { target: { value: 'app=cache' } })
    fireEvent.change(screen.getByTestId('access-target-max'), { target: { value: '4m' } })
    fireEvent.change(screen.getByTestId('access-target-count'), { target: { value: '6' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    expect(within(screen.getByTestId('access-target-problems')).getAllByRole('listitem').map((li) => li.textContent)).toEqual([
      'The name is a lower-case name of letters, digits and dashes.',
      'The longest window is between 5m and 12h, written like 30m or 2h.',
      'The number of approvals is between 1 and 5.',
    ])
    expect(writes()).toHaveLength(0)
  })

  it('edits a target and keeps the fields the dialog does not show, without writing the name as its display name', async () => {
    const policy = {
      approval: { required: true, count: 1, approvers: { minTier: 'admin' } },
      maxDuration: '2h',
      requesters: { minTier: 'developer' },
      recording: { keystrokes: true, retentionDays: 30, reviewerGroups: ['sec'] },
      controls: { clipboardCopy: false, clipboardPaste: true },
      breakGlass: { allowed: false },
    }
    routes['GET /k8s/accesstarget/shop/db'] = ok({
      metadata: { namespace: 'shop', name: 'db' },
      spec: { kind: 'pod', displayName: 'Shop database', pod: { selector: { app: 'db' } }, policy },
    })
    routes['PUT /access/targets/shop/db'] = applied({ target: DB })
    renderAt('/access')
    const row = await screen.findByTestId('access-target-row')
    fireEvent.click(within(row).getByTestId('access-target-edit'))
    expect(((screen.getByTestId('access-target-namespace')) as HTMLButtonElement).disabled).toBe(true)
    // Every field of the dialog changes from the stored value: the dialog wins over the stored spec, field by field.
    fireEvent.change(screen.getByTestId('access-target-count'), { target: { value: '3' } })
    fireEvent.change(screen.getByTestId('access-target-approver-tier'), { target: { value: 'owner' } })
    fireEvent.change(screen.getByTestId('access-target-requester-tier'), { target: { value: 'operator' } })
    fireEvent.change(screen.getByTestId('access-target-max'), { target: { value: '4h' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    await waitFor(() => expect(writes()).toHaveLength(1))
    expect(writes()[0].body).toEqual({
      spec: {
        kind: 'pod',
        displayName: 'Shop database',
        pod: { selector: { app: 'db' } },
        policy: {
          ...policy,
          approval: { required: true, count: 3, approvers: { minTier: 'owner' } },
          maxDuration: '4h',
          requesters: { minTier: 'operator' },
        },
      },
    })
    expect(writeHeader('If-Match')).toEqual([null])
    cleanup()
    // A spec without a display name: the row shows the name, and the edit does not write it back.
    install()
    routes['GET /access/targets'] = ok({ items: [{ ...DB, displayName: 'db' }] })
    routes['GET /k8s/accesstarget/shop/db'] = ok({ metadata: { namespace: 'shop', name: 'db' }, spec: { kind: 'pod', pod: { selector: { app: 'db' } }, policy } })
    renderAt('/access')
    fireEvent.click(within(await screen.findByTestId('access-target-row')).getByTestId('access-target-edit'))
    expect((screen.getByTestId('access-target-display') as HTMLInputElement).value).toBe('db')
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    await waitFor(() => expect(writes()).toHaveLength(1))
    expect(writes()[0].body).toEqual({ spec: { kind: 'pod', pod: { selector: { app: 'db' } }, policy } })
  })

  it('writes nothing when the full target cannot be read for an edit, and says so without the raw reply', async () => {
    // The generic read of one object answers 404 with its sentence in detail (k8s_resources_get.go).
    routes['GET /k8s/accesstarget/shop/db'] = { status: 404, body: { error: 'resource-not-found', detail: 'accesstarget "shop/db" not found' } }
    routes['PUT /access/targets/shop/db'] = applied({ target: DB })
    renderAt('/access')
    fireEvent.click(within(await screen.findByTestId('access-target-row')).getByTestId('access-target-edit'))
    fireEvent.change(screen.getByTestId('access-target-max'), { target: { value: '4h' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    expect((await screen.findByTestId('access-target-failed')).textContent).toBe('The server answered 404.')
    expect(writes()).toEqual([])
  })

  it('writes an edit over the target read just before the save, so a change another admin made since the dialog opened stays', async () => {
    routes['PUT /access/targets/shop/db'] = applied({ target: DB })
    renderAt('/access')
    fireEvent.click(within(await screen.findByTestId('access-target-row')).getByTestId('access-target-edit'))
    // Another admin changes the target while the dialog is open: every field the dialog shows, and the ones it does not.
    const fresh = {
      kind: 'pod',
      displayName: 'Primary database',
      pod: { selector: { app: 'db', role: 'primary' }, container: 'psql' },
      policy: {
        approval: { required: false, count: 2, approvers: { minTier: 'owner' } },
        maxDuration: '3h',
        requesters: { minTier: 'admin' },
        recording: { keystrokes: true, retentionDays: 90, reviewerGroups: ['audit'] },
        controls: { clipboardCopy: true, clipboardPaste: false },
        breakGlass: { allowed: true },
        idleTimeout: '15m',
      },
      notes: 'kept by the route',
    }
    routes['GET /k8s/accesstarget/shop/db'] = ok({ metadata: { namespace: 'shop', name: 'db' }, spec: fresh })
    fireEvent.change(screen.getByTestId('access-target-max'), { target: { value: '4h' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    await waitFor(() => expect(writes()).toHaveLength(1))
    expect(writes()[0].body).toEqual({ spec: { ...fresh, policy: { ...fresh.policy, maxDuration: '4h' } } })
    expect(writeHeader('If-Match')).toEqual([null])
    // The read is the call just before the write.
    const put = calls.findIndex((c) => c.method === 'PUT')
    expect(calls[put - 1]).toEqual({ method: 'GET', path: '/k8s/accesstarget/shop/db', body: undefined })
  })

  it('says the last change is not applied yet when the route refuses an edit for it', async () => {
    routes['GET /k8s/accesstarget/shop/db'] = ok({ metadata: { namespace: 'shop', name: 'db' }, spec: { kind: 'pod', pod: { selector: { app: 'db' } }, policy: {} } })
    routes['PUT /access/targets/shop/db'] = {
      status: 503,
      body: { error: 'intent-not-ready', message: 'the last change of the target shop/db is committed and not applied in the primary region yet' },
    }
    renderAt('/access')
    fireEvent.click(within(await screen.findByTestId('access-target-row')).getByTestId('access-target-edit'))
    fireEvent.change(screen.getByTestId('access-target-max'), { target: { value: '4h' } })
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-target-primary'))
    expect((await screen.findByTestId('access-target-failed')).textContent).toBe('The last change to this target is not applied yet. Try again in a moment.')
  })

  it('shows the refusal of a delete in its dialog', async () => {
    routes['DELETE /access/targets/shop/db'] = { status: 409, body: { error: 'target-in-use', message: 'grants on the target have files: shop/g1; withdraw or revoke them first' } }
    renderAt('/access')
    fireEvent.click(await screen.findByTestId('access-target-delete'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-target-delete-primary'))
    expect((await screen.findByTestId('access-target-delete-failed')).textContent).toContain('grants on the target have files: shop/g1; withdraw or revoke them first')
  })

  it('requests access from the row with the reason, the ticket and a window of an hour from now, and offers the windows each target allows', async () => {
    routes['POST /access/grants'] = applied({ grant: grant({ message: 'requested, 0 of 1 approvals given' }) })
    renderAt('/access')
    fireEvent.click(await screen.findByTestId('access-target-request'))
    const send = () => screen.getByTestId('infrastructure-modal-access-request-primary') as HTMLButtonElement
    expect(send().disabled).toBe(true)
    fireEvent.change(screen.getByTestId('access-request-reason'), { target: { value: 'too short' } })
    expect(send().disabled).toBe(true)
    fireEvent.change(screen.getByTestId('access-request-reason'), { target: { value: 'restore the orders table' } })
    fireEvent.change(screen.getByTestId('access-request-ticket'), { target: { value: 'INC-42' } })
    expect(optionsOf('access-request-window')).toEqual(['15 minutes', '30 minutes', '1 hour', '2 hours'])
    expect((screen.getByTestId('access-request-window') as HTMLSelectElement).value).toBe('3600000')
    const before = Date.now()
    fireEvent.click(send())
    expect((await screen.findByTestId('access-request-sent')).textContent).toBe('requested, 0 of 1 approvals given')
    const w = writes()[0]
    expect(w.method).toBe('POST')
    expect(w.path).toBe('/access/grants')
    const b = w.body as Record<string, string>
    expect(Object.keys(b).sort()).toEqual(['namespace', 'notAfter', 'notBefore', 'reason', 'target', 'ticket'])
    expect([b.namespace, b.target, b.reason, b.ticket]).toEqual(['shop', 'db', 'restore the orders table', 'INC-42'])
    expect(b.notBefore).toMatch(/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/)
    expect(b.notAfter).toMatch(/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/)
    expect(Date.parse(b.notAfter) - Date.parse(b.notBefore)).toBe(3_600_000)
    expect(Math.abs(Date.parse(b.notBefore) - before)).toBeLessThan(2_000)
    cleanup()
    // From My access, the dialog lists the targets: under 15 minutes the longest window itself, under 1h the
    // longest that fits, and 1h for a target that names none.
    routes['GET /access/targets'] = ok({
      items: [
        { ...DB, name: 'quick', displayName: '', maxDuration: '10m' },
        { ...DB, name: 'half', displayName: '', maxDuration: '30m' },
        { ...DB, name: 'plain', displayName: '', maxDuration: '' },
      ],
    })
    renderAt('/access/mine')
    await screen.findByTestId('access-mine-empty')
    await waitFor(() => expect((screen.getByTestId('access-mine-request') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('access-mine-request'))
    expect(optionsOf('access-request-target')).toEqual(['quick (shop)', 'half (shop)', 'plain (shop)'])
    expect(optionsOf('access-request-window')).toEqual(['10 minutes'])
    fireEvent.change(screen.getByTestId('access-request-target'), { target: { value: 'shop/half' } })
    expect(optionsOf('access-request-window')).toEqual(['15 minutes', '30 minutes'])
    expect((screen.getByTestId('access-request-window') as HTMLSelectElement).value).toBe('1800000')
    fireEvent.change(screen.getByTestId('access-request-target'), { target: { value: 'shop/plain' } })
    expect(optionsOf('access-request-window')).toEqual(['15 minutes', '30 minutes', '1 hour'])
    expect((screen.getByTestId('access-request-window') as HTMLSelectElement).value).toBe('3600000')
  })
})

describe('Requests', () => {
  it('approves the request of another person', async () => {
    routes['GET /access/grants'] = ok({ items: [grant({})] })
    routes['POST /access/grants/shop/g1/approvals'] = applied({ grant: grant({ approvals: [{ by: 'ana@example.org', at: '2026-12-09T10:01:00Z' }] }) })
    renderAt('/access/requests')
    const row = await screen.findByTestId('access-request-row')
    expect((within(row).getByTestId('access-request-approvals')).textContent).toContain('0 of 1')
    expect(within(row).queryByTestId('access-request-approve-reason')).toBeNull()
    fireEvent.click(within(row).getByTestId('access-request-approve'))
    await waitFor(() => expect(writes()).toEqual([{ method: 'POST', path: '/access/grants/shop/g1/approvals', body: {} }]))
  })

  it('disables Approve with the reason for the subject, a second approval by the same person, an Organization session, a low tier and a target that is not read, the first that holds named', async () => {
    const byAna = [{ by: 'ana@example.org', at: '2026-12-09T10:01:00Z' }]
    const reasonOf = (row: HTMLElement) => within(row).getByTestId('access-request-approve-reason').textContent
    // The subject who also approved reads the subject's reason; a second approval by the same person its own.
    routes['GET /access/grants'] = ok({
      items: [grant({ name: 'own', subject: 'Ana@example.org', approvalsNeeded: 2, approvals: byAna }), grant({ name: 'twice', approvalsNeeded: 2, approvals: byAna })],
    })
    renderAt('/access/requests')
    let rows = await screen.findAllByTestId('access-request-row')
    expect(rows.map((r) => r.getAttribute('data-key'))).toEqual(['shop/own', 'shop/twice'])
    expect(((within(rows[0]).getByTestId('access-request-approve')) as HTMLButtonElement).disabled).toBe(true)
    expect(reasonOf(rows[0])).toBe('You asked for this access; another person approves it.')
    expect((within(rows[0]).getByTestId('access-request-reject')).textContent).toBe('Withdraw')
    expect(reasonOf(rows[1])).toBe('You approved it; another person gives the next approval.')
    cleanup()
    // An Organization session below the tier: its own approval first, then the Organization; no Reject.
    who.orgScoped = true
    routes['GET /access/targets'] = ok({ items: [{ ...DB, mayApprove: false, approverMinTier: 'owner' }] })
    routes['GET /access/grants'] = ok({ items: [grant({ name: 'seen', approvalsNeeded: 2, approvals: byAna }), grant({})] })
    renderAt('/access/requests')
    rows = await screen.findAllByTestId('access-request-row')
    expect(rows.map((r) => r.getAttribute('data-key'))).toEqual(['shop/seen', 'shop/g1'])
    expect(reasonOf(rows[0])).toBe('You approved it; another person gives the next approval.')
    expect(reasonOf(rows[1])).toBe('An Organization session does not approve access.')
    expect(within(rows[1]).queryByTestId('access-request-reject')).toBeNull()
    cleanup()
    // Below the tier in a session of the Sovereign: the tier the target names; no Reject.
    who.orgScoped = false
    routes['GET /access/grants'] = ok({ items: [grant({})] })
    renderAt('/access/requests')
    expect(reasonOf(await screen.findByTestId('access-request-row'))).toBe('Approving needs the owner tier or above.')
    expect(((screen.getByTestId('access-request-approve')) as HTMLButtonElement).disabled).toBe(true)
    expect(screen.queryByTestId('access-request-reject')).toBeNull()
    cleanup()
    // A target whose read failed names no tier; Reject stays for the route to decide.
    routes['GET /access/targets'] = NOT_SYNCED('accesstarget')
    renderAt('/access/requests')
    const row = await screen.findByTestId('access-request-row')
    expect(reasonOf(row)).toBe('The target could not be read.')
    expect(((within(row).getByTestId('access-request-approve')) as HTMLButtonElement).disabled).toBe(true)
    expect((within(row).getByTestId('access-request-reject')).textContent).toBe('Reject')
    expect(writes()).toHaveLength(0)
  })

  it('rejects a request through DELETE and lists only the grants that wait', async () => {
    routes['GET /access/grants'] = ok({
      items: [
        grant({}),
        grant({ name: 'done', approvals: [{ by: 'cy@example.org', at: 't' }], phase: 'Active', inForce: true }),
        grant({ name: 'held', suspended: true, suspendReason: 'the target is gone' }),
      ],
    })
    routes['DELETE /access/grants/shop/g1'] = applied({ action: 'rejected', message: 'rejected; removed in the primary region' })
    renderAt('/access/requests')
    const rows = await screen.findAllByTestId('access-request-row')
    expect(rows.map((r) => r.getAttribute('data-key'))).toEqual(['shop/g1'])
    fireEvent.click(within(rows[0]).getByTestId('access-request-reject'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-request-reject-primary'))
    await waitFor(() => expect(writes()).toEqual([{ method: 'DELETE', path: '/access/grants/shop/g1', body: undefined }]))
  })
})

describe('Refusals', () => {
  it('shows the sentence of the route only for a refusal for a mistake of the caller, and a fixed sentence for every other reply', async () => {
    const inUse = 'grants on the target have files: shop/g1; withdraw or revoke them first'
    const cases: [Reply, string, string][] = [
      [{ status: 401, body: { error: 'unauthenticated', message: 'no session' } }, NOT_ALLOWED, 'unauthenticated'],
      [{ status: 403, body: { error: 'tier-too-low', message: 'removing a target needs the admin tier' } }, NOT_ALLOWED, 'tier-too-low'],
      [{ status: 409, body: { error: 'target-in-use', message: inUse } }, inUse, 'target-in-use'],
      [{ status: 422, body: { error: 'reason-invalid', message: 'the reason is 10 to 500 characters' } }, 'the reason is 10 to 500 characters', 'reason-invalid'],
      [{ status: 409, body: { error: 'conflict', message: 'gitwrite: clusters/x.example/intent/access/accesstargets/shop/db.yaml changed: want 1a2b, current 3c4d' } }, CHANGED, 'conflict'],
      [{ status: 409, body: { error: 'locked', message: 'a raw sentence' } }, 'The server answered 409.', 'locked'],
      [{ status: 409, body: { error: 'reason-invalid', message: 'a 422 code under 409' } }, 'The server answered 409.', 'reason-invalid'],
      [{ status: 422, body: { message: 'no code' } }, 'The server answered 422.', 'http-422'],
      [{ status: 409, body: { error: 'target-in-use', message: 42 } }, 'The server answered 409.', 'target-in-use'],
      [{ status: 404, body: { error: 'resource-not-found', detail: 'accesstarget "shop/db" not found' } }, 'The server answered 404.', 'resource-not-found'],
      [{ status: 500, body: { error: 'list-failed', detail: 'Get "https://10.0.0.1:6443/apis": dial tcp: connection refused' } }, 'The server answered 500.', 'list-failed'],
      [NOT_SYNCED('accesstarget'), 'The server answered 503.', 'cache-not-synced'],
      [{ status: 503, text: 'k8scache disabled', body: null }, 'The server answered 503.', 'http-503'],
      [{ status: 502, body: ['a', 'raw', 'array'] }, 'The server answered 502.', 'http-502'],
    ]
    const got: [number, string, string][] = []
    for (const [reply] of cases) {
      routes['DELETE /access/targets/shop/db'] = reply
      const e = await deleteTarget('d1', 'shop', 'db').then(
        () => null,
        (x: unknown) => x,
      )
      expect(e).toBeInstanceOf(AccessError)
      const a = e as AccessError
      got.push([a.status, a.message, a.code])
    }
    expect(got).toEqual(cases.map(([r, sentence, code]) => [r.status, sentence, code]))
  })
})

describe('My access', () => {
  it('opens the access client in a new tab for a grant in force, and names the removal by the state', async () => {
    const approved = { subject: 'ana@example.org', approvals: [{ by: 'bo@example.org', at: '2026-12-09T10:01:00Z' }] }
    routes['GET /access/grants'] = ok({
      items: [
        grant({ name: 'live', ...approved, phase: 'Active', inForce: true }),
        grant({ name: 'wait', subject: 'ana@example.org' }),
        grant({ name: 'held', ...approved, phase: 'Active', inForce: true, suspended: true }),
        grant({ name: 'other', subject: 'bo@example.org', phase: 'Active', inForce: true }),
        grant({ name: 'gone', subject: 'ana@example.org', phase: 'Expired' }),
        grant({ name: 'bad', subject: 'ana@example.org', phase: 'Invalid' }),
        grant({ name: 'off', ...approved, phase: 'Active', inForce: false }),
        grant({ name: 'later', ...approved, phase: 'Scheduled' }),
        grant({ name: 'applied', ...approved, phase: 'Pending' }),
      ],
    })
    routes['DELETE /access/grants/shop/live'] = applied({ action: 'revoked', message: 'revoked; removed in the primary region' })
    renderAt('/access/mine')
    const rows = await screen.findAllByTestId('access-mine-row')
    const keys = ['live', 'wait', 'held', 'gone', 'bad', 'off', 'later', 'applied']
    expect(rows.map((r) => r.getAttribute('data-key'))).toEqual(keys.map((k) => `shop/${k}`))
    const at = (name: string) => rows[keys.indexOf(name)]
    const connect = within(at('live')).getByTestId('access-mine-connect')
    expect((connect).getAttribute('href')).toBe('https://guacamole.x.example/connect?namespace=shop&grant=live')
    expect((connect).getAttribute('target')).toBe('_blank')
    expect(connect.getAttribute('rel')).toBe('noopener noreferrer')
    // Connect only for the grant Active, in force and not suspended.
    expect(keys.filter((k) => within(at(k)).queryByTestId('access-mine-connect') !== null)).toEqual(['live'])
    expect(Object.fromEntries(keys.map((k) => [k, within(at(k)).getByTestId('access-mine-end').textContent]))).toEqual({
      live: 'End',
      wait: 'Withdraw',
      held: 'End',
      gone: 'Remove',
      bad: 'Remove',
      off: 'End',
      later: 'End',
      applied: 'End',
    })
    expect(((within(at('held')).getByTestId('access-mine-end')) as HTMLButtonElement).disabled).toBe(true)
    expect((within(at('held')).getByTestId('access-mine-end-reason')).textContent).toContain('A suspended grant stays until an approver resumes it.')
    fireEvent.click(within(rows[0]).getByTestId('access-mine-end'))
    fireEvent.click(screen.getByTestId('infrastructure-modal-mine-end-primary'))
    await waitFor(() => expect(writes()).toEqual([{ method: 'DELETE', path: '/access/grants/shop/live', body: undefined }]))
  })

  it('names the state of each grant, the approvals it waits for and why it is suspended, over the sentence of the route', async () => {
    // Rows as the grants route writes them at 2026-12-09T12:00Z (accessintent rowOf): phase, inForce and message together.
    const approved = { subject: 'ana@example.org', approvals: [{ by: 'bo@example.org', at: '2026-12-09T09:01:00Z' }] }
    routes['GET /access/grants'] = ok({
      items: [
        grant({ name: 'wait', subject: 'ana@example.org', notBefore: '2026-12-09T13:00:00Z', notAfter: '2026-12-09T14:00:00Z', approvals: approved.approvals, approvalsNeeded: 2, message: 'requested, 1 of 2 approvals given' }),
        grant({ name: 'held', ...approved, notBefore: '2026-12-09T11:30:00Z', notAfter: '2026-12-09T12:30:00Z', phase: 'Suspended', suspended: true, suspendReason: 'held for the audit of INC-42', message: 'suspended: held for the audit of INC-42' }),
        grant({ name: 'live', ...approved, notBefore: '2026-12-09T11:30:00Z', notAfter: '2026-12-09T12:30:00Z', phase: 'Active', inForce: true, message: 'in force until 2026-12-09T12:30:00Z' }),
        grant({ name: 'gone', ...approved, phase: 'Expired', message: 'ended at 2026-12-09T11:00:00Z' }),
        grant({ name: 'later', ...approved, notBefore: '2026-12-10T10:00:00Z', notAfter: '2026-12-10T11:00:00Z', phase: 'Scheduled', message: 'approved, not yet in force; the window opens at 2026-12-10T10:00:00Z' }),
        grant({ name: 'bad', subject: 'ana@example.org', target: 'cache', notBefore: '2026-12-09T13:00:00Z', notAfter: '2026-12-09T14:00:00Z', approvalsNeeded: 0, phase: 'Invalid', message: 'invalid: the target cache does not exist' }),
      ],
    })
    renderAt('/access/mine')
    const rows = await screen.findAllByTestId('access-mine-row')
    // The state, then the sentence of the route under it.
    const stateCell = (r: HTMLElement) => Array.from(within(r).getByTestId('access-mine-state').childNodes).map((n) => n.textContent)
    expect(Object.fromEntries(rows.map((r) => [r.getAttribute('data-key'), stateCell(r)]))).toEqual({
      'shop/wait': ['Waiting for approval (1 of 2)', 'requested, 1 of 2 approvals given'],
      'shop/held': ['Suspended: held for the audit of INC-42', 'suspended: held for the audit of INC-42'],
      'shop/live': ['Active', 'in force until 2026-12-09T12:30:00Z'],
      'shop/gone': ['Expired', 'ended at 2026-12-09T11:00:00Z'],
      'shop/later': ['Scheduled', 'approved, not yet in force; the window opens at 2026-12-10T10:00:00Z'],
      'shop/bad': ['Invalid', 'invalid: the target cache does not exist'],
    })
  })
})

describe('Sessions', () => {
  it('says of a recording whose keeping time has ended that it is no longer kept for replay, and of no other', async () => {
    const s = (name: string, startedAt: string, retainUntil: string): AccessSessionObject => ({
      metadata: { namespace: 'shop', name, uid: `uid-${name}` },
      spec: { targetRef: { name: 'db' }, grantRef: { name: 'g1' }, subject: { email: 'bo@example.org' }, controls: { keystrokes: true } },
      status: { phase: 'Closed', startedAt, recording: { state: 'sealed', retainUntil } },
    })
    routes['GET /k8s/accesssession'] = ok({ items: [s('kept', '2026-12-08T09:00:00Z', '2999-01-01T00:00:00Z'), s('ended', '2026-12-01T09:00:00Z', '2026-12-02T09:00:00Z')] })
    renderAt('/access/sessions')
    const rows = await screen.findAllByTestId('access-session-row')
    expect(rows.map((r) => [r.getAttribute('data-key'), r.querySelectorAll('td')[7].textContent])).toEqual([
      ['shop/kept', 'keystrokes recorded'],
      ['shop/ended', 'no longer kept for replay: its keeping time has ended'],
    ])
  })

  it('lists the sessions newest first with the person, the grant, the start, the end and the recording', async () => {
    // Sessions as the controller of bp-guacamole leaves them: end() sets Closing, the end reason and endedAt; the seal then sets Closed.
    const s = (name: string, email: string, grantName: string, keystrokes: boolean, status: AccessSessionObject['status']): AccessSessionObject => ({
      metadata: { namespace: 'shop', name, uid: `uid-${name}` },
      spec: { targetRef: { name: 'db' }, grantRef: { name: grantName }, subject: { email }, controls: { keystrokes } },
      status,
    })
    who.email = 'ANA@example.org' // the reader's address in another case than the subject of her own session
    routes['GET /k8s/accesssession'] = ok({
      items: [
        // Ended by its user, the recording sealed: the screen only.
        s('old', 'ana@example.org', 'g1', false, { phase: 'Closed', startedAt: '2026-12-08T09:00:00Z', endedAt: '2026-12-08T09:30:00Z', endReason: 'user', recording: { state: 'sealed', end: 'stated' } }),
        // Break-glass, under no grant, still open: observed live from its Watch link.
        {
          metadata: { namespace: 'shop', name: 'new', uid: '6f1c2a90-3b4d-4e5f-8a7b-9c0d1e2f3a4b' },
          spec: { targetRef: { name: 'db' }, subject: { email: 'bo@example.org' }, breakGlass: { reason: 'outage' }, controls: { keystrokes: true } },
          status: { phase: 'Active', startedAt: '2026-12-09T09:00:00Z', recording: { state: 'streaming' } },
        },
        // The reader's own session, still open: no person observes their own, so it has no Watch link.
        s('mine', 'Ana@example.org', 'g1', false, { phase: 'Active', startedAt: '2026-12-09T08:00:00Z', recording: { state: 'streaming' } }),
        // Open, its recording not streaming yet: nothing to observe, so no Watch link.
        s('quiet', 'bo@example.org', 'g1', false, { phase: 'Active', startedAt: '2026-12-09T07:00:00Z' }),
        // The recording volume filled: the session ended on it, and what was written is sealed.
        s('broken', 'ana@example.org', 'g1', false, { phase: 'Closed', startedAt: '2026-12-08T12:00:00Z', endedAt: '2026-12-08T12:45:00Z', endReason: 'recording-volume-full', recording: { state: 'sealed' } }),
        // Sealed, but its recorder never stated the last piece.
        s('short', 'ana@example.org', 'g1', true, { phase: 'Closed', startedAt: '2026-12-08T11:00:00Z', endedAt: '2026-12-08T11:30:00Z', endReason: 'user', recording: { state: 'sealed', end: 'missing' } }),
        // Ended by idleness, then its recording failed the integrity check.
        s('lost', 'ana@example.org', 'g1', true, { phase: 'Closed', startedAt: '2026-12-08T10:00:00Z', endedAt: '2026-12-08T10:30:00Z', endReason: 'idle', recording: { state: 'failed' } }),
        // The recorder failed: closing, its recording not sealed yet.
        s('cut', 'cy@example.org', 'g2', false, { phase: 'Closing', startedAt: '2026-12-08T14:00:00Z', endedAt: '2026-12-08T14:20:00Z', endReason: 'recording-failed', recording: { state: 'streaming' } }),
      ],
    })
    renderAt('/access/sessions')
    const rows = await screen.findAllByTestId('access-session-row')
    // Person, Target (its namespace under it), Grant, Phase, Started, Ended, End reason, Recording, Watch.
    expect(rows.map((r) => [r.getAttribute('data-key'), ...Array.from(r.querySelectorAll('td')).map((td) => td.textContent)])).toEqual([
      ['shop/new', 'bo@example.org', 'dbshop', 'break-glass: outage', 'Active', '2026-12-09 09:00 UTC', '', '', 'keystrokes recorded', 'Watch'],
      ['shop/mine', 'Ana@example.org', 'dbshop', 'g1', 'Active', '2026-12-09 08:00 UTC', '', '', 'screen only', ''],
      ['shop/quiet', 'bo@example.org', 'dbshop', 'g1', 'Active', '2026-12-09 07:00 UTC', '', '', 'screen only', ''],
      ['shop/cut', 'cy@example.org', 'dbshop', 'g2', 'Closing', '2026-12-08 14:00 UTC', '2026-12-08 14:20 UTC', 'recording-failed', 'recording failed', ''],
      ['shop/broken', 'ana@example.org', 'dbshop', 'g1', 'Closed', '2026-12-08 12:00 UTC', '2026-12-08 12:45 UTC', 'recording-volume-full', 'recording failed', ''],
      ['shop/short', 'ana@example.org', 'dbshop', 'g1', 'Closed', '2026-12-08 11:00 UTC', '2026-12-08 11:30 UTC', 'user', 'end of the recording missing', ''],
      ['shop/lost', 'ana@example.org', 'dbshop', 'g1', 'Closed', '2026-12-08 10:00 UTC', '2026-12-08 10:30 UTC', 'idle', 'recording failed', ''],
      ['shop/old', 'ana@example.org', 'dbshop', 'g1', 'Closed', '2026-12-08 09:00 UTC', '2026-12-08 09:30 UTC', 'user', 'screen only', ''],
    ])
    expect(rows.map((r) => within(r).getByTestId('access-session-phase').textContent)).toEqual(['Active', 'Active', 'Active', 'Closing', 'Closed', 'Closed', 'Closed', 'Closed'])
    // The one link: the player of bp-guacamole in its live mode, by the session's UID, in a page of its own.
    const watch = screen.getAllByTestId('access-session-watch')
    expect(watch.map((a) => [a.closest('tr')?.getAttribute('data-key'), a.getAttribute('href'), a.getAttribute('target'), a.getAttribute('rel')])).toEqual([
      ['shop/new', 'https://guacamole.x.example/replay/6f1c2a90-3b4d-4e5f-8a7b-9c0d1e2f3a4b?follow=true', '_blank', 'noopener noreferrer'],
    ])
  })
})

describe('Session review', () => {
  // A session its target reviews, as the access-controller leaves it: a rule finding on the session's clock that
  // held the subject's grants, a model finding on the recording's clock, and a rule finding already disposed.
  const reviewed = (findings: NonNullable<NonNullable<AccessSessionObject['status']>['review']>['findings']): AccessSessionObject => ({
    metadata: { namespace: 'shop', name: 's1', uid: 'uid-s1' },
    spec: { targetRef: { name: 'db' }, grantRef: { name: 'g1' }, subject: { email: 'bo@example.org' }, controls: { keystrokes: true } },
    status: { phase: 'Closed', startedAt: '2026-12-09T09:00:00Z', endReason: 'review', recording: { state: 'sealed' }, review: { state: 'reviewed', findings } },
  })
  const MODEL = { id: 'f-model', ruleId: 'model', severity: 'medium' as const, offsetSeconds: 5, clock: 'recording' as const, source: 'model', evidence: 'reads a key file' }
  const HOLD = { id: 'f-hold', ruleId: 'drop-table', severity: 'critical' as const, offsetSeconds: 83, clock: 'session' as const, source: 'rule', evidence: 'DROP TABLE', action: 'hold' as const }
  const DONE = {
    id: 'f-done',
    ruleId: 'rm-rf',
    severity: 'high' as const,
    offsetSeconds: 3725,
    clock: 'session' as const,
    source: 'rule',
    action: 'end-session' as const,
    disposition: { by: 'cy@example.org', decision: 'confirmed' as const, comment: 'seen' },
  }

  it('lists the rule findings before the model finding, each with its source and its clock, and opens only the recording clock at its moment', async () => {
    routes['GET /k8s/accesssession'] = ok({ items: [reviewed([MODEL, DONE, HOLD])], continue: '' })
    renderAt('/access/sessions/shop/s1')
    const rows = await screen.findAllByTestId('access-review-finding')
    expect(rows.map((r) => [r.getAttribute('data-key'), r.getAttribute('data-clock'), r.getAttribute('data-state')])).toEqual([
      ['f-hold', 'session', 'pending'],
      ['f-done', 'session', 'reviewed'],
      ['f-model', 'recording', 'pending'],
    ])
    expect(rows.map((r) => within(r).getByTestId('access-review-source').textContent)).toEqual(['rule', 'rule', 'model'])
    expect(rows.map((r) => within(r).getByTestId('access-review-moment').textContent)).toEqual([
      "1:23 on the session's clock",
      "1:02:05 on the session's clock",
      "0:05 on the recording's clockOpen the recording",
    ])
    expect(rows.map((r) => within(r).getByTestId('access-review-action').textContent)).toEqual([
      "held: the subject's grants are suspended",
      'ended the session',
      '',
    ])
    // The one jump: the player of bp-guacamole at the model finding's moment on the recording's clock.
    expect(screen.getAllByTestId('access-review-jump').map((a) => a.getAttribute('href'))).toEqual(['https://guacamole.x.example/replay/uid-s1?t=5'])
    expect(within(rows[1]).getByTestId('access-review-disposition').textContent).toBe('confirmed by cy@example.orgseen')
    expect(within(rows[1]).queryByTestId('access-review-confirm')).toBeNull()
  })

  it.each([
    ['2026-12-02T09:00:00Z', undefined, 0, ['The recording is no longer kept for replay: its keeping time ended on 2026-12-02 09:00 UTC. Its removal is due by 2026-12-03 09:00 UTC.']],
    // Sealed in time: the chunks are the last to be free, up to a day after the keeping time.
    ['2026-12-02T09:00:00Z', '2026-12-02T09:00:00Z', 0, ['The recording is no longer kept for replay: its keeping time ended on 2026-12-02 09:00 UTC. Its removal is due by 2026-12-03 09:00 UTC.']],
    // Sealed ten days after its keeping time: the lock of the seal is the last to end (ACC-651).
    ['2026-12-02T09:00:00Z', '2026-12-13T09:30:00Z', 0, ['The recording is no longer kept for replay: its keeping time ended on 2026-12-02 09:00 UTC. Its removal is due by 2026-12-13 09:30 UTC.']],
    ['2999-01-01T00:00:00Z', undefined, 1, []],
  ])('offers the recording only inside its keeping time (kept until %s, locked until %s)', async (retainUntil, lockedUntil, links, sentences) => {
    const s = reviewed([MODEL])
    Object.assign(s.status!.recording!, { retainUntil, lockedUntil })
    routes['GET /k8s/accesssession'] = ok({ items: [s], continue: '' })
    renderAt('/access/sessions/shop/s1')
    await screen.findByTestId('access-review-finding')
    expect(screen.queryAllByTestId('access-review-jump')).toHaveLength(links)
    expect(screen.queryAllByTestId('access-review-not-kept').map((p) => p.textContent)).toEqual(sentences)
  })

  it('sends a disposition through catalyst-api and shows it committed until the controller writes it', async () => {
    routes['GET /k8s/accesssession'] = ok({ items: [reviewed([HOLD])], continue: '' })
    routes['POST /access/sessions/shop/s1/findings/f-hold/disposition'] = ok({ disposition: { by: 'ana@example.org', decision: 'confirmed', comment: 'a real drop' } })
    renderAt('/access/sessions/shop/s1')
    const row = await screen.findByTestId('access-review-finding')
    expect(within(row).getByTestId('access-review-comment').getAttribute('maxlength')).toBe('300')
    fireEvent.change(within(row).getByTestId('access-review-comment'), { target: { value: 'a real drop' } })
    fireEvent.click(within(row).getByTestId('access-review-confirm'))
    await waitFor(() => expect(screen.getByTestId('access-review-finding').getAttribute('data-state')).toBe('committed'))
    expect(screen.getByTestId('access-review-finding-state').textContent).toBe('committed, not yet applied')
    expect(writes()).toEqual([{ method: 'POST', path: '/access/sessions/shop/s1/findings/f-hold/disposition', body: { decision: 'confirmed', comment: 'a real drop' } }])
    // A committed finding offers no second disposition.
    expect(screen.queryByTestId('access-review-comment')).toBeNull()
    expect(screen.queryByTestId('access-review-confirm')).toBeNull()
  })

  it("says the subject never reviews their own session, and offers them no disposition", async () => {
    who.email = 'Bo@example.org'
    routes['GET /k8s/accesssession'] = ok({ items: [reviewed([HOLD])], continue: '' })
    renderAt('/access/sessions/shop/s1')
    expect((await screen.findByTestId('access-review-own')).textContent).toBe(OWN_SESSION)
    expect(screen.queryByTestId('access-review-confirm')).toBeNull()
  })

  it('shows the 403 own-session refusal in its own sentence', async () => {
    routes['GET /k8s/accesssession'] = ok({ items: [reviewed([HOLD])], continue: '' })
    routes['POST /access/sessions/shop/s1/findings/f-hold/disposition'] = { status: 403, body: { error: 'own-session', message: 'the subject of a session does not review it' } }
    renderAt('/access/sessions/shop/s1')
    fireEvent.click(await screen.findByTestId('access-review-dismiss'))
    expect((await screen.findByTestId('access-review-error')).textContent).toBe(OWN_SESSION)
    expect(screen.getByTestId('access-review-finding').getAttribute('data-state')).toBe('pending')
  })

  it('opens the review from the session list of a reviewed session', async () => {
    routes['GET /k8s/accesssession'] = ok({ items: [reviewed([HOLD])], continue: '' })
    const router = renderAt('/access/sessions')
    fireEvent.click(await screen.findByTestId('access-session-review'))
    await waitFor(() => expect(router.state.location.pathname).toBe('/access/sessions/shop/s1'))
    expect(await screen.findByTestId('access-review-finding')).toBeTruthy()
  })
})
