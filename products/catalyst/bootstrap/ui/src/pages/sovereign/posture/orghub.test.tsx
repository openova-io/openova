/**
 * orghub.test.tsx — the posture hub on the host of an Organization (CMP-141),
 * on the routes of fixture.ts: an Organization session reads only the routes
 * under /api/v1/org/compliance, with no scope of its own in the address (the
 * API takes it from the session), shows neither the screens of the Sovereign
 * nor its filter of Organizations, sends no comparison with the Sovereign,
 * and reads the waiver policy of each region from the route of the
 * Organization: its numbers, its codes, a check it does not let be waived,
 * and the sentence of a read that failed. Its writes act: the waiver it sends
 * and the request it withdraws go to the routes of the Organization with the
 * body the screen filled, and an Organization with nothing shows each list
 * empty.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { installFetch, ORG_POLICY, type FixtureOptions } from './fixture'
import { readOrgPolicy } from './decisions'
import { complianceBase, complianceStreamURL, ORGANIZATION_HUB } from '@/lib/liveStream'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: true, org: 'acme', loading: false }) }))

const NOW = Date.parse('2026-12-05T10:00:00Z')
const WL = '/posture?wl=c1/acme/Deployment/web'
const TABS = ['overview', 'readiness', 'vulnerabilities', 'runtime', 'hardening', 'network-secrets', 'frameworks', 'decisions', 'history', 'resilience'] as const

let asked: string[]
beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  vi.setSystemTime(NOW)
})
afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

/** Puts the fixture in place, with the waiver policy answered as given when one is. */
function serve(o: FixtureOptions = {}, policy?: unknown) {
  asked = installFetch(o)
  if (policy === undefined) return
  const fixture = globalThis.fetch
  vi.stubGlobal('fetch', async (input: RequestInfo | URL) =>
    String(input).endsWith('/v1/org/compliance/decisions/policy') ? (asked.push(String(input)), new Response(JSON.stringify(policy), { status: 200, headers: { 'Content-Type': 'application/json' } })) : fixture(input),
  )
}

function renderHub(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const routes = [
    createRoute({ getParentRoute: () => root, path: '/posture', component: () => <PostureLayout tab="overview" /> }),
    ...(['readiness', 'vulnerabilities', 'decisions', 'clusters', 'policies'] as const).map((t) => createRoute({ getParentRoute: () => root, path: `/posture/${t}`, component: () => <PostureLayout tab={t} /> })),
  ]
  const router = createRouter({ routeTree: root.addChildren(routes), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

const value = (tile: string) => screen.getByTestId(`posture-tile-${tile}-value`).textContent
const waiverCell = (check: string) => screen.getAllByTestId('posture-checks-of-workload-row').find((r) => r.getAttribute('data-key') === check)?.querySelector('[data-col="waiver"]')?.textContent
/** The URLs asked for, without their query. */
const paths = () => asked.map((u) => u.split('?')[0])

describe('the posture hub of an Organization session (CMP-141)', () => {
  it('reads only the routes of the Organization, with no scope in the address, and shows neither the screens of the Sovereign nor its filter of Organizations', async () => {
    serve()
    renderHub('/posture')
    await waitFor(() => expect(value('posture')).toBe('71'))
    await waitFor(() => expect(value('workloads')).toBe('3'))
    expect(paths()).toContain('/api/v1/org/compliance/posture')
    expect(paths()).toContain('/api/v1/org/compliance/subjects')
    expect(asked.filter((u) => !u.startsWith('/api/v1/org/compliance/'))).toEqual([])
    expect(asked.filter((u) => /[?&](scope|scopeId)=/.test(u))).toEqual([])
    // The regions and the policies are the Sovereign's: no route of the Organization serves them.
    expect(paths().filter((p) => p === '/api/v1/org/compliance/clusters' || p === '/api/v1/org/compliance/policies')).toEqual([])
    expect(Array.from(document.querySelectorAll('nav[role="tablist"] [role="tab"]')).map((t) => t.getAttribute('data-testid'))).toEqual(TABS.map((t) => `posture-tab-${t}`))
    expect(screen.queryByTestId('posture-filter-org')).toBeNull()
    expect(screen.getByTestId('posture-filter-region')).toBeTruthy()
    expect(screen.getByTestId('posture-org-hidden').textContent).toBe("The posture of the Organization acme. The regions, the policies and their modes are the Sovereign's: its sovereign-admin reads them.")
  })

  it('sends no comparison with the Sovereign: an axis names its gap and no value of the Sovereign', async () => {
    serve()
    renderHub('/posture')
    await waitFor(() => expect(screen.getByTestId('posture-axis-exposure').textContent).toContain('Biggest gap: No node port, 8 weight lost.'))
    expect(screen.getByTestId('posture-axis-exposure').textContent).not.toContain('Sovereign')
    expect(screen.getByTestId('posture-axis-reliability').textContent).not.toContain('Sovereign')
  })

  it.each(['clusters', 'policies'])('the address of the screen %s says it is the Sovereign’s and reads nothing of it', async (tab) => {
    serve()
    renderHub(`/posture/${tab}`)
    expect((await screen.findByTestId('posture-tab-sovereign-only')).textContent).toBe("This screen is the Sovereign's and is not read for an Organization: choose another tab.")
    await waitFor(() => expect(paths()).toContain('/api/v1/org/compliance/subjects'))
    expect(asked.filter((u) => /\/(clusters|policies)(\/|\?|$)/.test(u))).toEqual([])
    expect(asked.filter((u) => u.includes('/sovereigns/'))).toEqual([])
  })

  it('a waiver request takes the reason codes, the longest waiver and the approvals from the policy the route of the Organization answers', async () => {
    serve()
    renderHub(WL)
    await waitFor(() => expect(waiverCell('replicas')).toBe('Request waiver'))
    fireEvent.click(screen.getByTestId('posture-request-waiver'))
    const d = within(await screen.findByTestId('posture-waiver-dialog'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-model').textContent).not.toBe('Reading the compliance model…'))
    expect(d.getByTestId('posture-waiver-model').textContent).toBe('The reason codes and the longest waiver are those of the compliance model of region c1, which judges the request; it needs 2 approvals by another person.')
    expect(d.getByTestId('posture-waiver-latest').textContent).toBe('Latest allowed date: 2027-01-19 (45 days from today).')
    expect(Array.from((d.getByTestId('posture-waiver-code') as HTMLSelectElement).options).map((o) => o.textContent)).toEqual(['Choose a reason code', 'vendor-fix-pending', 'compensating-control'])
    expect(paths()).toContain('/api/v1/org/compliance/decisions/policy')
    expect(asked.filter((u) => u.includes('/k8s/') || u.includes('/sovereigns/'))).toEqual([])
  })

  it('a check the policy does not let be waived reads Not waivable on its failing row', async () => {
    serve({}, { cluster: 'c1', items: [{ ...ORG_POLICY.items[0], waivable: { replicas: false } }] })
    renderHub(WL)
    await waitFor(() => expect(waiverCell('replicas')).toBe('Not waivable'))
    expect(screen.queryByTestId('posture-request-waiver')).toBeNull()
  })

  it('a policy route that fails is said in the dialog, and nothing can be sent', async () => {
    serve({ failing: ['/decisions/policy'] })
    renderHub(WL)
    await waitFor(() => expect(waiverCell('replicas')).toBe('Request waiver'))
    fireEvent.click(screen.getByTestId('posture-request-waiver'))
    const d = within(await screen.findByTestId('posture-waiver-dialog'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-model').textContent).toBe('The request cannot be sent: the compliance model is not read: The route answered HTTP 500 internal: no answer.'))
  })

  it('reads no region of the Sovereign on the Vulnerabilities screen', async () => {
    serve()
    renderHub('/posture/vulnerabilities')
    await waitFor(() => expect(paths().filter((p) => p.startsWith('/api/v1/org/compliance/')).length).toBeGreaterThan(0))
    await vi.advanceTimersByTimeAsync(100)
    expect(paths().filter((p) => p.endsWith('/clusters'))).toEqual([])
  })
})

type Write = { method: string; path: string; body: unknown }
let writes: Write[]
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })

/**
 * The fixture with the writes of the session recorded and answered 202, the
 * session's own address on /whoami, and, when given, the decisions listed and
 * an Organization with no check and no finding. While a hold is open, the
 * workloads and the checks are not answered yet.
 */
let held: Promise<void> | null = null
function hold(): () => void {
  let open: () => void = () => {}
  held = new Promise<void>((resolve) => { open = resolve })
  return () => open()
}
function serveWrites(o: FixtureOptions = {}, extra: { decisions?: unknown[]; empty?: boolean } = {}) {
  serve(o)
  writes = []
  held = null
  const fixture = globalThis.fetch
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const u = new URL(String(input), 'http://console.test')
    const method = init?.method ?? 'GET'
    if (held && /\/(subjects|checks)$/.test(u.pathname)) await held
    if (method !== 'GET') {
      writes.push({ method, path: u.pathname, body: init?.body ? JSON.parse(String(init.body)) : undefined })
      return json(202, { targets: [{ name: u.pathname.endsWith('/revocation') ? 'cd-1' : 'cd-9' }], changeId: 'CH-9', commit: 'c0ffee0000001234' })
    }
    if (u.pathname === '/api/v1/whoami') return json(200, { email: 'o@example.org', orgScoped: true })
    if (u.pathname === '/api/v1/org/compliance/decisions' && extra.decisions) return (asked.push(u.pathname + u.search), json(200, { items: extra.decisions }))
    if (extra.empty && (u.pathname === '/api/v1/org/compliance/checks' || u.pathname === '/api/v1/org/compliance/findings')) return (asked.push(u.pathname + u.search), json(200, { items: [], nextCursor: '' }))
    return fixture(input)
  })
}

/** A pending waiver of the session's own, on the workload web of acme. */
const MINE = {
  name: 'cd-1', decision: 'waive', state: 'pending', organization: 'acme', target: { check: 'replicas', namespace: 'acme', kind: 'Deployment', name: 'web' },
  reason: { code: 'vendor-fix-pending', text: 'The vendor ships a second replica next week.' }, requestedBy: { email: 'o@example.org', name: 'O' }, requestedAt: '2026-12-04T09:00:00Z',
  expiresAt: '2026-12-31T00:00:00Z', approvals: [], revoked: null, subjectsCovered: 1, changeId: 'CH-1', cluster: 'c1',
}

describe('the writes of an Organization session go to the routes of the Organization (CMP-141)', () => {
  it('sends the waiver: one POST to /api/v1/org/compliance/decisions with the request as the dialog filled it', async () => {
    serveWrites()
    renderHub(WL)
    await waitFor(() => expect(waiverCell('replicas')).toBe('Request waiver'))
    fireEvent.click(screen.getByTestId('posture-request-waiver'))
    const d = within(await screen.findByTestId('posture-waiver-dialog'))
    await waitFor(() => expect((d.getByTestId('posture-waiver-code') as HTMLSelectElement).disabled).toBe(false))
    fireEvent.change(d.getByTestId('posture-waiver-code'), { target: { value: 'vendor-fix-pending' } })
    fireEvent.change(d.getByTestId('posture-waiver-text'), { target: { value: 'The vendor ships a second replica next week.' } })
    fireEvent.change(d.getByTestId('posture-waiver-expiry'), { target: { value: '2026-12-20' } })
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-result').textContent).toContain('Sent: the waiver cd-9 is committed (commit c0ffee000000).'))
    expect(writes).toEqual([
      {
        method: 'POST',
        path: '/api/v1/org/compliance/decisions',
        body: {
          decision: 'waive',
          organization: 'acme',
          target: { check: 'replicas', namespace: 'acme', kind: 'Deployment', name: 'web' },
          reason: { code: 'vendor-fix-pending', text: 'The vendor ships a second replica next week.' },
          expiresAt: '2026-12-20T00:00:00Z',
        },
      },
    ])
  })

  it('withdraws its own pending request: one POST to /api/v1/org/compliance/decisions/{name}/revocation', async () => {
    serveWrites({}, { decisions: [MINE] })
    renderHub('/posture/decisions?open=cd-1')
    await waitFor(() => expect(screen.getByTestId('posture-decision-withdraw').textContent).toBe('Withdraw'))
    fireEvent.click(screen.getByTestId('posture-decision-withdraw'))
    const v = within(await screen.findByTestId('posture-verdict-dialog'))
    fireEvent.click(v.getByTestId('posture-verdict-send'))
    await waitFor(() => expect(writes).toEqual([{ method: 'POST', path: '/api/v1/org/compliance/decisions/cd-1/revocation', body: { note: '' } }]))
    await waitFor(() => expect(v.getByTestId('posture-verdict-result').textContent).toBe('Withdrawn: commit c0ffee000000. The state on this screen changes once the regions have applied the commit.'))
  })

  it('an Organization with no workload, no check and no decision shows each list empty, with its sentence', async () => {
    serveWrites({ subjects: [] }, { decisions: [], empty: true })
    // Each list says it is reading until its answer comes, and only then that
    // it is empty: an empty list is never shown before it was read.
    let open = hold()
    renderHub('/posture')
    await waitFor(() => expect(screen.getByTestId('posture-workloads-empty').textContent).toBe('Reading the workloads…'))
    open()
    await waitFor(() => expect(screen.getByTestId('posture-workloads-empty').textContent).toBe('No workload of this scope matches the filters.'))
    expect(screen.queryAllByTestId('posture-workloads-row')).toEqual([])
    cleanup()
    open = hold()
    renderHub('/posture/readiness')
    await waitFor(() => expect(screen.getByTestId('posture-readiness-checks-empty').textContent).toBe('Reading the checks…'))
    open()
    await waitFor(() => expect(screen.getByTestId('posture-readiness-checks-empty').textContent).toBe('No check of this view matches the filters.'))
    expect(screen.queryAllByTestId('posture-readiness-checks-row')).toEqual([])
    cleanup()
    renderHub('/posture/decisions')
    await waitFor(() => expect(screen.getByTestId('posture-decisions-table-empty').textContent).toBe('No decision has been asked for in this Sovereign.'))
    expect(screen.queryAllByTestId('posture-decisions-table-row')).toEqual([])
    expect(writes).toEqual([])
  })
})

describe('readOrgPolicy — the waiver policy of each region from the route of the Organization', () => {
  it('reads a configured region, gives a region without a model nothing to request with, skips an item with no region, and copies the waivable flags', async () => {
    serve({}, {
      cluster: 'c1',
      items: [
        ...ORG_POLICY.items,
        { configured: true, requiredApprovals: 3, maxDays: 10, reasonCodes: ['x'], waivable: {} },
        { cluster: 'c3', configured: true, requiredApprovals: 1, maxDays: 30, reasonCodes: null, waivable: null },
      ],
    })
    const r = await readOrgPolicy()
    expect(asked).toEqual(['/api/v1/org/compliance/decisions/policy'])
    expect(r).toEqual({
      requestCluster: 'c1',
      byCluster: {
        c1: { cluster: 'c1', configured: true, requiredApprovals: 2, maxDays: 45, reasonCodes: ['vendor-fix-pending', 'compensating-control'], waivable: { replicas: true, nodeport: false } },
        c2: { cluster: 'c2', configured: false, requiredApprovals: 0, maxDays: 0, reasonCodes: [], waivable: {} },
        c3: { cluster: 'c3', configured: true, requiredApprovals: 1, maxDays: 30, reasonCodes: [], waivable: {} },
      },
    })
  })
})

describe('the base of the compliance routes', () => {
  it('is the Organization of the session for the hub of an Organization, else the Sovereign named', () => {
    expect(complianceBase(ORGANIZATION_HUB)).toBe('/api/v1/org/compliance')
    expect(complianceBase('d 1')).toBe('/api/v1/sovereigns/d%201/compliance')
    expect(new URL(complianceStreamURL(ORGANIZATION_HUB), 'http://x').pathname).toBe('/api/v1/org/compliance/stream')
    expect(new URL(complianceStreamURL('d1'), 'http://x').pathname).toBe('/api/v1/sovereigns/d1/compliance/stream')
  })
})
