/**
 * ExecPanel.test.tsx — EPIC-4 Slice E2 (#1099), ACC-123.
 *
 * The panel reads the access targets and grants of the Sovereign first, on a
 * stubbed catalyst-api whose replies are the access routes' own
 * (internal/accessintent routes.go: 404 access-not-installed, 503
 * cache-not-synced).
 *
 * ORDERING NOTE (#5633)
 * ---------------------
 * The WebSocket is dialled in a passive effect that React flushes in a
 * scheduler task AFTER the one that commits the terminal markup. So no
 * `waitFor` on a DOM node alone can imply that the socket exists. Every wait
 * in this file that precedes a socket assertion names the socket in the wait
 * condition itself.
 *
 * Coverage:
 *   - without the access kinds (access-not-installed) the direct shell as
 *     before: Open Shell dials /k8s/exec/{ns}/{pod}/{container}?command=/bin/sh
 *     with no reason, and the only HTTP requests are the two access reads; the
 *     socket stays open once it is open, unmount closes it; a dial failure, a
 *     socket error and a close by the server show an error with Retry; a
 *     change of the container dials the new container; canExec=false disables
 *     the button
 *   - any other refusal of a read: its sentence and Read again, never a shell
 *   - while a read or the session loads: neither a shell nor a request
 *   - with the kinds: a grant of the signed-in person in force on a pod target
 *     of the namespace links to the access client; without one Request access
 *     opens the dialog on the pod targets of the namespace and sends the
 *     request; a waiting request says so
 *   - an owner opens the emergency shell with a reason of at least 10
 *     characters, sent trimmed as &reason=; every other tier may not
 */

import { describe, it, expect, afterEach, vi, beforeEach } from 'vitest'
import { render, screen, cleanup, fireEvent, act, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactElement, ReactNode } from 'react'

import { ExecPanel, type ExecPanelProps } from './ExecPanel'
import type { AccessGrantRow, AccessTargetRow } from '@/pages/sovereign/access/access.api'

const who = vi.hoisted(() => ({ email: 'ana@example.org', tier: 'developer', roles: [] as string[], loading: false }))
const mode = vi.hoisted(() => ({ mode: 'sovereign', sovereignFQDN: 'x.example' as string | undefined }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))
vi.mock('@/shared/lib/useSession', () => ({
  useSession: () => ({ signedIn: true, email: who.email, sub: 's', tier: who.tier, roles: who.roles, loading: who.loading, refetch: () => {}, signOut: async () => {} }),
}))
vi.mock('@/shared/lib/detectMode', () => ({ DETECTED_MODE: mode, detectMode: async () => mode }))

const EXEC_PATH = '/v1/sovereigns/dep/k8s/exec/default/wp-1/web?command=%2Fbin%2Fsh'

class FakeWebSocket {
  url: string
  binaryType = 'arraybuffer'
  closed = false
  onopen: (() => void) | null = null
  onmessage: ((ev: { data: ArrayBuffer | string }) => void) | null = null
  onerror: (() => void) | null = null
  onclose: ((ev: { code: number; reason?: string }) => void) | null = null
  constructor(url: string) {
    this.url = url
  }
  // Stub — the panel only calls send() from the xterm stdin wiring, which
  // is off in these tests (disableTerminal).
  send() {}
  close() {
    this.closed = true
    this.onclose?.({ code: 1000 })
  }
}

interface Reply {
  status: number
  body?: unknown
  text?: string
}
// 'hold' is a read that never answers.
type Routes = Record<string, Reply | ((body: unknown) => Reply) | 'hold'>
let routes: Routes
let calls: { method: string; path: string; body: unknown }[]

const ok = (body: unknown): Reply => ({ status: 200, body })
const NOT_INSTALLED = (kind: string): Reply => ({
  status: 404,
  body: { error: 'access-not-installed', message: `the primary region serves no ${kind} (bp-guacamole is not installed): no matches for kind` },
})

function target(over: Partial<AccessTargetRow> = {}): AccessTargetRow {
  return {
    namespace: 'default',
    name: 'shell',
    kind: 'pod',
    selector: { app: 'wp' },
    approvalRequired: true,
    approvalCount: 1,
    approverMinTier: 'admin',
    requesterMinTier: 'developer',
    maxDuration: '2h',
    ready: 'True',
    mayRequest: true,
    mayApprove: false,
    ...over,
  }
}

function grant(over: Partial<AccessGrantRow> = {}): AccessGrantRow {
  return {
    namespace: 'default',
    name: 'g1',
    target: 'shell',
    subject: 'ana@example.org',
    reason: 'restore the orders table',
    notBefore: '2026-12-09T10:00:00Z',
    notAfter: '2026-12-09T11:00:00Z',
    approvals: [{ by: 'bo@example.org', at: '2026-12-09T10:01:00Z' }],
    approvalsNeeded: 1,
    suspended: false,
    phase: 'Active',
    inForce: true,
    message: '',
    ...over,
  }
}

function installed(targets: AccessTargetRow[], grants: AccessGrantRow[]) {
  routes['GET /access/targets'] = ok({ items: targets })
  routes['GET /access/grants'] = ok({ items: grants })
}

beforeEach(() => {
  who.email = 'ana@example.org'
  who.tier = 'developer'
  who.roles = []
  who.loading = false
  mode.mode = 'sovereign'
  mode.sovereignFQDN = 'x.example'
  calls = []
  routes = {
    'GET /access/targets': NOT_INSTALLED('AccessTarget'),
    'GET /access/grants': NOT_INSTALLED('AccessGrant'),
  }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://h')
      const method = (init?.method ?? 'GET').toUpperCase()
      const path = url.pathname.replace(/^.*\/v1\/sovereigns\/dep/, '')
      const body = init?.body ? JSON.parse(String(init.body)) : undefined
      calls.push({ method, path, body })
      const r = routes[`${method} ${path}`]
      if (r === 'hold') return new Promise<Response>(() => {})
      const reply = typeof r === 'function' ? r(body) : (r ?? { status: 404, body: { error: 'no-route', message: `no route ${method} ${path}` } })
      return reply.text !== undefined
        ? new Response(reply.text, { status: reply.status, headers: { 'Content-Type': 'text/plain' } })
        : new Response(JSON.stringify(reply.body), { status: reply.status, headers: { 'Content-Type': 'application/json' } })
    }),
  )
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function mount(ui: ReactElement) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  const Wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>
  return render(ui, { wrapper: Wrapper })
}

function factoryFor(sockets: FakeWebSocket[]) {
  return (url: string) => {
    const ws = new FakeWebSocket(url)
    sockets.push(ws)
    return ws as unknown as WebSocket
  }
}

function panel(sockets: FakeWebSocket[], over: Partial<ExecPanelProps> = {}) {
  return <ExecPanel deploymentId="dep" ns="default" pod="wp-1" container="web" websocketFactory={factoryFor(sockets)} disableTerminal {...over} />
}

const accessOf = () => screen.getByTestId('exec-panel').getAttribute('data-access')
const reads = (path: string) => calls.filter((c) => c.method === 'GET' && c.path === path).length
const optionsOf = (testid: string) =>
  within(screen.getByTestId(testid))
    .getAllByRole('option')
    .map((o) => o.textContent)

describe('ExecPanel without the access kinds', () => {
  it('renders Open Shell idle state that claims no recording', async () => {
    mount(panel([]))
    expect(await screen.findByTestId('exec-panel-open')).toBeTruthy()
    expect(accessOf()).toBe('direct')
    expect(screen.getByTestId('exec-panel').textContent).toContain('The session is not recorded.')
    expect(screen.getByTestId('exec-panel').textContent).not.toContain('Guacamole')
    expect(screen.queryByTestId('exec-panel-request')).toBeNull()
    expect(screen.queryByTestId('exec-panel-emergency')).toBeNull()
  })

  // As on the route (package execaccess), one served kind of the two is not
  // the access kinds installed, whatever the other read answers.
  const oneKind: { name: string; targets: Reply; grants: Reply }[] = [
    { name: 'only AccessTarget is served', targets: ok({ items: [target()] }), grants: NOT_INSTALLED('AccessGrant') },
    { name: 'only AccessGrant is served', targets: NOT_INSTALLED('AccessTarget'), grants: ok({ items: [grant()] }) },
    { name: 'the other read fails', targets: { status: 503, body: { error: 'cache-not-synced', message: 'not yet' } }, grants: NOT_INSTALLED('AccessGrant') },
  ]
  for (const row of oneKind) {
    it(`${row.name}: the direct shell, even for an owner`, async () => {
      who.tier = 'owner'
      routes['GET /access/targets'] = row.targets
      routes['GET /access/grants'] = row.grants
      mount(panel([]))
      expect(await screen.findByTestId('exec-panel-open')).toBeTruthy()
      expect(accessOf()).toBe('direct')
      for (const id of ['exec-panel-emergency', 'exec-panel-request', 'exec-panel-connect', 'exec-panel-access-error']) {
        expect(screen.queryByTestId(id)).toBeNull()
      }
    })
  }

  it('disables button when canExec is false', async () => {
    mount(panel([], { canExec: false }))
    const btn = (await screen.findByTestId('exec-panel-open')) as HTMLButtonElement
    expect(btn.disabled).toBe(true)
  })

  it('Open Shell dials the exec WebSocket directly, with no reason, and sends no HTTP request but the two access reads', async () => {
    const sockets: FakeWebSocket[] = []
    mount(panel(sockets))
    fireEvent.click(await screen.findByTestId('exec-panel-open'))
    await waitFor(() => {
      expect(screen.getByTestId('exec-panel-terminal')).toBeTruthy()
      expect(sockets.length).toBe(1)
    })
    const url = new URL(sockets[0].url)
    expect(['ws:', 'wss:']).toContain(url.protocol)
    expect(url.pathname + url.search).toBe('/api' + EXEC_PATH)
    expect(calls.map((c) => `${c.method} ${c.path}`).sort()).toEqual(['GET /access/grants', 'GET /access/targets'])
    expect(screen.queryByTestId('exec-panel-iframe')).toBeNull()
  })

  it('keeps the socket open once it is open, and closes it on unmount', async () => {
    const sockets: FakeWebSocket[] = []
    const view = mount(panel(sockets))
    fireEvent.click(await screen.findByTestId('exec-panel-open'))
    await waitFor(() => expect(sockets.length).toBe(1))
    expect(screen.getByTestId('exec-panel').getAttribute('data-phase')).toBe('connecting')
    act(() => sockets[0].onopen?.())
    await waitFor(() => {
      expect(screen.getByTestId('exec-panel').getAttribute('data-phase')).toBe('ready')
    })
    expect(screen.getByTestId('exec-panel-banner').textContent).toBe('Connected — direct shell, not recorded.')
    expect(sockets[0].closed).toBe(false)
    expect(sockets.length).toBe(1)
    view.unmount()
    expect(sockets[0].closed).toBe(true)
  })

  it('surfaces a WebSocket dial failure and Retry dials again', async () => {
    let dials = 0
    mount(
      panel([], {
        websocketFactory: () => {
          dials++
          throw new Error('SecurityError: ws dial blocked')
        },
      }),
    )
    fireEvent.click(await screen.findByTestId('exec-panel-open'))
    await waitFor(() => {
      expect(screen.getByTestId('exec-panel-error').textContent).toContain('SecurityError: ws dial blocked')
    })
    expect(dials).toBe(1)
    expect(screen.queryByTestId('exec-panel-terminal')).toBeNull()
    fireEvent.click(screen.getByText('Retry'))
    await waitFor(() => expect(dials).toBe(2))
  })

  it('shows an error when the open socket fails', async () => {
    const sockets: FakeWebSocket[] = []
    mount(panel(sockets))
    fireEvent.click(await screen.findByTestId('exec-panel-open'))
    await waitFor(() => expect(sockets.length).toBe(1))
    act(() => sockets[0].onopen?.())
    await waitFor(() => {
      expect(screen.getByTestId('exec-panel').getAttribute('data-phase')).toBe('ready')
    })
    act(() => sockets[0].onerror?.())
    // A browser follows the error event with an abnormal close.
    act(() => sockets[0].onclose?.({ code: 1006, reason: '' }))
    await waitFor(() => {
      expect(screen.getByTestId('exec-panel-error').textContent).toContain('WebSocket error')
    })
    expect(screen.queryByTestId('exec-panel-terminal')).toBeNull()
  })

  it('shows the close code and reason and Retry when the server closes the open socket', async () => {
    const sockets: FakeWebSocket[] = []
    mount(panel(sockets))
    fireEvent.click(await screen.findByTestId('exec-panel-open'))
    await waitFor(() => expect(sockets.length).toBe(1))
    act(() => sockets[0].onopen?.())
    await waitFor(() => {
      expect(screen.getByTestId('exec-panel-banner').textContent).toBe('Connected — direct shell, not recorded.')
    })
    act(() => sockets[0].onclose?.({ code: 1011, reason: 'container not found' }))
    await waitFor(() => {
      expect(screen.getByTestId('exec-panel-error').textContent).toContain('the shell closed: 1011 container not found')
    })
    expect(screen.getByTestId('exec-panel').textContent).not.toContain('Connected')
    expect(screen.queryByTestId('exec-panel-terminal')).toBeNull()
    fireEvent.click(screen.getByText('Retry'))
    await waitFor(() => expect(sockets.length).toBe(2))
    expect(sockets[1].url).toBe(sockets[0].url)
  })

  it('dials the new container and shows Connecting when the container changes after an attempt', async () => {
    const sockets: FakeWebSocket[] = []
    const factory = factoryFor(sockets)
    const view = mount(panel(sockets, { container: 'main', websocketFactory: factory }))
    fireEvent.click(await screen.findByTestId('exec-panel-open'))
    await waitFor(() => expect(sockets.length).toBe(1))
    act(() => sockets[0].onopen?.())
    await waitFor(() => {
      expect(screen.getByTestId('exec-panel').getAttribute('data-phase')).toBe('ready')
    })
    view.rerender(panel(sockets, { container: 'web', websocketFactory: factory }))
    await waitFor(() => expect(sockets.length).toBe(2))
    expect(sockets[0].closed).toBe(true)
    const url = new URL(sockets[1].url)
    expect(url.pathname + url.search).toBe('/api' + EXEC_PATH)
    expect(screen.getByTestId('exec-panel').getAttribute('data-phase')).toBe('connecting')
    expect(screen.getByTestId('exec-panel-banner').textContent).toBe('Connecting… — direct shell, not recorded.')
  })
})

describe('ExecPanel when the access state cannot be read', () => {
  const rows: { name: string; targets: Reply; grants?: Reply; sentence: string }[] = [
    {
      name: 'the cache has not listed the targets',
      targets: { status: 503, body: { error: 'cache-not-synced', message: 'the cache has not listed the AccessTarget objects of the primary region yet' } },
      sentence: 'The server answered 503.',
    },
    { name: 'the grants read fails', targets: ok({ items: [target()] }), grants: { status: 500, body: { error: 'internal', message: 'boom' } }, sentence: 'The server answered 500.' },
    { name: 'the targets read is refused', targets: { status: 403, body: { error: 'forbidden', message: 'tier' } }, sentence: 'You are not allowed to do this.' },
    { name: 'a 404 of another code', targets: { status: 404, body: { error: 'no-route', message: 'no route' } }, sentence: 'The server answered 404.' },
    { name: 'a 404 in plain text', targets: { status: 404, text: '404 page not found' }, sentence: 'The server answered 404.' },
  ]
  for (const row of rows) {
    it(`${row.name}: says so, opens no shell even for an owner, and reads again`, async () => {
      who.tier = 'owner'
      routes['GET /access/targets'] = row.targets
      routes['GET /access/grants'] = row.grants ?? ok({ items: [] })
      const sockets: FakeWebSocket[] = []
      mount(panel(sockets))
      const box = await screen.findByTestId('exec-panel-access-error')
      expect(box.querySelector('p')?.textContent).toBe(`The access state could not be read, so no shell opens: ${row.sentence}`)
      expect(accessOf()).toBe('failed')
      for (const id of ['exec-panel-open', 'exec-panel-emergency', 'exec-panel-request', 'exec-panel-connect']) {
        expect(screen.queryByTestId(id)).toBeNull()
      }
      expect(sockets.length).toBe(0)
      const before = reads('/access/targets')
      routes['GET /access/targets'] = NOT_INSTALLED('AccessTarget')
      routes['GET /access/grants'] = NOT_INSTALLED('AccessGrant')
      fireEvent.click(screen.getByTestId('exec-panel-access-retry'))
      expect(await screen.findByTestId('exec-panel-open')).toBeTruthy()
      expect(reads('/access/targets')).toBe(before + 1)
      expect(accessOf()).toBe('direct')
    })
  }
})

// catalyst-zero has no SOVEREIGN_FQDN, so no intent configuration and no
// access plane: the access routes answer 404 access-not-installed for good
// (accessintent notConfigured) and the console behaves as before. A
// transient failure of the same routes stays 503 and is unknown, never absent.
describe('ExecPanel on catalyst-zero', () => {
  const noPlane = (kind: string): Reply => ({
    status: 404,
    body: {
      error: 'access-not-installed',
      message: `this installation has no intent configuration, so it has no access plane: intent: CATALYST_GITEA_URL, CATALYST_OPENBAO_ADDR and SOVEREIGN_FQDN are required (${kind})`,
    },
  })
  const notReady: Reply = { status: 503, body: { error: 'intent-not-ready', message: 'intent: the informer cache has not started' } }

  beforeEach(() => {
    mode.mode = 'catalyst-zero'
    mode.sovereignFQDN = undefined
  })

  it('no intent configuration: not installed, the direct shell as before, even for an owner', async () => {
    who.tier = 'owner'
    routes['GET /access/targets'] = noPlane('AccessTarget')
    routes['GET /access/grants'] = noPlane('AccessGrant')
    const sockets: FakeWebSocket[] = []
    mount(panel(sockets))
    fireEvent.click(await screen.findByTestId('exec-panel-open'))
    expect(accessOf()).toBe('direct')
    for (const id of ['exec-panel-emergency', 'exec-panel-request', 'exec-panel-connect', 'exec-panel-access-error']) {
      expect(screen.queryByTestId(id)).toBeNull()
    }
    await waitFor(() => expect(sockets.length).toBe(1))
    expect(new URL(sockets[0].url).pathname + new URL(sockets[0].url).search).toBe('/api' + EXEC_PATH)
  })

  it('intent not ready: the access state is unknown, no shell, and Read again', async () => {
    who.tier = 'owner'
    routes['GET /access/targets'] = notReady
    routes['GET /access/grants'] = notReady
    const sockets: FakeWebSocket[] = []
    mount(panel(sockets))
    const box = await screen.findByTestId('exec-panel-access-error')
    expect(box.querySelector('p')?.textContent).toBe('The access state could not be read, so no shell opens: The server answered 503.')
    expect(accessOf()).toBe('failed')
    for (const id of ['exec-panel-open', 'exec-panel-emergency', 'exec-panel-request', 'exec-panel-connect']) {
      expect(screen.queryByTestId(id)).toBeNull()
    }
    expect(screen.getByTestId('exec-panel-access-retry')).toBeTruthy()
    expect(sockets.length).toBe(0)
  })
})

describe('ExecPanel while the access state loads', () => {
  for (const held of ['/access/targets', '/access/grants']) {
    it(`a read that has not answered (${held}) offers no shell and no request`, async () => {
      who.tier = 'owner'
      installed([target()], [])
      routes[`GET ${held}`] = 'hold'
      mount(panel([]))
      await waitFor(() => expect(reads('/access/grants') + reads('/access/targets')).toBe(2))
      await act(async () => {})
      expect(screen.getByTestId('exec-panel-loading').textContent).toBe('Reading the access state of this pod…')
      expect(accessOf()).toBe('loading')
      for (const id of ['exec-panel-open', 'exec-panel-emergency', 'exec-panel-request']) {
        expect(screen.queryByTestId(id)).toBeNull()
      }
    })
  }

  it('a session that loads offers nothing until it has loaded', async () => {
    who.tier = 'owner'
    who.loading = true
    installed([target()], [])
    const sockets: FakeWebSocket[] = []
    const view = mount(panel(sockets))
    await waitFor(() => expect(reads('/access/grants') + reads('/access/targets')).toBe(2))
    await act(async () => {})
    expect(accessOf()).toBe('loading')
    expect(screen.queryByTestId('exec-panel-emergency')).toBeNull()
    who.loading = false
    view.rerender(panel(sockets))
    expect(await screen.findByTestId('exec-panel-emergency')).toBeTruthy()
    expect(accessOf()).toBe('installed')
  })
})

describe('ExecPanel with the access kinds', () => {
  it('links a grant in force to the access client in a new tab, and opens no shell', async () => {
    installed([target()], [grant()])
    const sockets: FakeWebSocket[] = []
    mount(panel(sockets))
    const link = (await screen.findByTestId('exec-panel-connect')) as HTMLAnchorElement
    expect(link.getAttribute('href')).toBe('https://guacamole.x.example/connect?namespace=default&grant=g1')
    expect(link.getAttribute('target')).toBe('_blank')
    expect(link.getAttribute('rel')).toBe('noopener noreferrer')
    expect(accessOf()).toBe('installed')
    expect(screen.getByTestId('exec-panel').textContent).toContain('On this Sovereign a shell into wp-1/web opens as an access session in the access client.')
    for (const id of ['exec-panel-request', 'exec-panel-open', 'exec-panel-emergency']) {
      expect(screen.queryByTestId(id)).toBeNull()
    }
    expect(screen.getByTestId('exec-panel-owner-only').textContent).toBe('Only an owner may open a shell without an access session.')
    expect(sockets.length).toBe(0)
  })

  it('says why the access session cannot open when the address of the Sovereign is not known', async () => {
    mode.sovereignFQDN = undefined
    installed([target()], [grant()])
    mount(panel([]))
    expect((await screen.findByTestId('exec-panel-connect-reason')).textContent).toBe(
      'The address of this Sovereign is not known here, so the access session cannot open.',
    )
    expect(screen.queryByTestId('exec-panel-connect')).toBeNull()
    expect(screen.queryByTestId('exec-panel-request')).toBeNull()
  })

  const matches: { name: string; targets?: AccessTargetRow[]; grant: Partial<AccessGrantRow>; link: boolean }[] = [
    { name: 'the subject in other letters', grant: { subject: 'ANA@example.org' }, link: true },
    { name: 'another subject', grant: { subject: 'bo@example.org' }, link: false },
    { name: 'another namespace', targets: [target(), target({ namespace: 'shop' })], grant: { namespace: 'shop' }, link: false },
    { name: 'a target that is not a pod', targets: [target(), target({ name: 'site', kind: 'database' })], grant: { target: 'site' }, link: false },
    { name: 'a target that does not exist', grant: { target: 'gone' }, link: false },
    { name: 'active but not in force', grant: { inForce: false }, link: false },
    { name: 'suspended', grant: { suspended: true }, link: false },
    { name: 'in force but no longer active', grant: { phase: 'Expired' }, link: false },
    { name: 'pending', grant: { phase: 'Pending', inForce: false, approvals: [] }, link: false },
  ]
  for (const m of matches) {
    it(`a grant: ${m.name} ${m.link ? 'links' : 'does not link'} to the access client`, async () => {
      installed(m.targets ?? [target()], [grant(m.grant)])
      mount(panel([]))
      await waitFor(() => expect(accessOf()).toBe('installed'))
      if (m.link) {
        expect(screen.getByTestId('exec-panel-connect')).toBeTruthy()
        expect(screen.queryByTestId('exec-panel-request')).toBeNull()
      } else {
        expect(screen.queryByTestId('exec-panel-connect')).toBeNull()
        expect((screen.getByTestId('exec-panel-request') as HTMLButtonElement).disabled).toBe(false)
      }
    })
  }

  it('a person without a session email matches no grant', async () => {
    who.email = ''
    installed([target()], [grant({ subject: '' })])
    mount(panel([]))
    await waitFor(() => expect(accessOf()).toBe('installed'))
    expect(screen.queryByTestId('exec-panel-connect')).toBeNull()
    expect(screen.getByTestId('exec-panel-request')).toBeTruthy()
  })

  it('Request access opens the dialog on the pod targets of the namespace and sends the request', async () => {
    installed(
      [
        target(),
        target({ name: 'second' }),
        target({ name: 'locked', mayRequest: false }),
        target({ namespace: 'shop', name: 'db' }),
        target({ name: 'site', kind: 'database' }),
      ],
      [],
    )
    routes['POST /access/grants'] = { status: 202, body: { grant: grant({ phase: 'Pending', message: 'requested, 0 of 1 approvals given' }), changeId: 'c1', commit: 'abc1234', noop: false, state: 'applied' } }
    mount(panel([]))
    fireEvent.click(await screen.findByTestId('exec-panel-request'))
    expect(optionsOf('access-request-target')).toEqual(['shell (default)', 'second (default)'])
    fireEvent.change(screen.getByTestId('access-request-target'), { target: { value: 'default/second' } })
    fireEvent.change(screen.getByTestId('access-request-reason'), { target: { value: '  restore the orders table  ' } })
    const before = reads('/access/targets')
    fireEvent.click(screen.getByTestId('infrastructure-modal-access-request-primary'))
    expect((await screen.findByTestId('access-request-sent')).textContent).toBe('requested, 0 of 1 approvals given')
    const posts = calls.filter((c) => c.method === 'POST')
    expect(posts.length).toBe(1)
    expect(posts[0].path).toBe('/access/grants')
    expect(posts[0].body).toMatchObject({ namespace: 'default', target: 'second', reason: 'restore the orders table' })
    await waitFor(() => expect(reads('/access/targets')).toBe(before + 1))
  })

  const refusals: { name: string; targets: AccessTargetRow[]; canExec: boolean; why: string | null }[] = [
    { name: 'no pod target in the namespace', targets: [target({ namespace: 'shop' }), target({ name: 'site', kind: 'database' })], canExec: true, why: 'No access target covers the pods of the namespace default.' },
    { name: 'no pod target the tier may ask for', targets: [target({ mayRequest: false }), target({ namespace: 'shop' })], canExec: true, why: 'No access target of these pods lets your tier ask for access.' },
    { name: 'canExec false', targets: [target()], canExec: false, why: null },
  ]
  for (const r of refusals) {
    it(`Request access is disabled: ${r.name}`, async () => {
      installed(r.targets, [])
      mount(panel([], { canExec: r.canExec }))
      const btn = (await screen.findByTestId('exec-panel-request')) as HTMLButtonElement
      expect(btn.disabled).toBe(true)
      if (r.why === null) expect(screen.queryByTestId('exec-panel-request-reason')).toBeNull()
      else expect(screen.getByTestId('exec-panel-request-reason').textContent).toBe(r.why)
    })
  }

  it('says that a request waits for approval', async () => {
    installed([target()], [grant({ phase: 'Pending', inForce: false, approvals: [], approvalsNeeded: 2 }), grant({ name: 'g0', subject: 'bo@example.org', phase: 'Pending', inForce: false, approvals: [] })])
    mount(panel([]))
    expect((await screen.findByTestId('exec-panel-waiting')).textContent).toBe('Your request for shell waits for approval (0 of 2).')
  })

  it('an owner opens the emergency shell with a trimmed reason of at least 10 characters, and Retry keeps it', async () => {
    who.tier = 'owner'
    installed([target()], [])
    const sockets: FakeWebSocket[] = []
    mount(panel(sockets))
    const input = await screen.findByTestId('exec-panel-reason')
    const button = () => screen.getByTestId('exec-panel-emergency') as HTMLButtonElement
    const reasons: [string, boolean][] = [
      ['', true],
      ['   short   ', true],
      ['abcdefghi', true],
      ['  abcdefghi  ', true],
      ['abcdefghij', false],
    ]
    for (const [value, disabled] of reasons) {
      fireEvent.change(input, { target: { value } })
      expect([value, button().disabled]).toEqual([value, disabled])
    }
    fireEvent.change(input, { target: { value: '  restart the db pod & cache #2  ' } })
    fireEvent.click(button())
    await waitFor(() => expect(sockets.length).toBe(1))
    const url = new URL(sockets[0].url)
    expect(url.pathname + url.search).toBe('/api' + EXEC_PATH + '&reason=restart%20the%20db%20pod%20%26%20cache%20%232')
    expect(url.searchParams.get('reason')).toBe('restart the db pod & cache #2')
    const kind = 'emergency shell: its opening is audited as break-glass, the session is not recorded.'
    expect(screen.getByTestId('exec-panel-banner').textContent).toBe(`Connecting… — ${kind}`)
    act(() => sockets[0].onopen?.())
    await waitFor(() => expect(screen.getByTestId('exec-panel-banner').textContent).toBe(`Connected — ${kind}`))
    act(() => sockets[0].onclose?.({ code: 1011, reason: 'container not found' }))
    fireEvent.click(await screen.findByText('Retry'))
    await waitFor(() => expect(sockets.length).toBe(2))
    expect(sockets[1].url).toBe(sockets[0].url)
  })

  it('an emergency shell is disabled when canExec is false', async () => {
    who.tier = 'owner'
    installed([target()], [])
    mount(panel([], { canExec: false }))
    fireEvent.change(await screen.findByTestId('exec-panel-reason'), { target: { value: 'restart the db pod' } })
    expect((screen.getByTestId('exec-panel-emergency') as HTMLButtonElement).disabled).toBe(true)
  })

  const tiers: { tier: string; roles: string[]; owner: boolean }[] = [
    { tier: 'viewer', roles: [], owner: false },
    { tier: 'developer', roles: [], owner: false },
    { tier: 'operator', roles: [], owner: false },
    { tier: 'admin', roles: [], owner: false },
    { tier: 'admin', roles: ['catalyst-admin'], owner: false },
    { tier: 'owner', roles: [], owner: true },
    { tier: 'admin', roles: ['catalyst-owner'], owner: true },
  ]
  for (const t of tiers) {
    it(`tier ${t.tier} with roles [${t.roles.join(',')}] ${t.owner ? 'may' : 'may not'} open the emergency shell`, async () => {
      who.tier = t.tier
      who.roles = t.roles
      installed([target()], [])
      mount(panel([]))
      await waitFor(() => expect(accessOf()).toBe('installed'))
      expect(screen.queryByTestId('exec-panel-emergency') !== null).toBe(t.owner)
      expect(screen.queryByTestId('exec-panel-owner-only') !== null).toBe(!t.owner)
    })
  }
})
