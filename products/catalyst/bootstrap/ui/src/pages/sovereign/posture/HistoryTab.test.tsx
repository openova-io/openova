/**
 * HistoryTab.test.tsx — screen S13, History (CMP-131), on route R16 as the
 * API answers it, with the server's rules in the fake: the value of ?axis=,
 * the comparison only with both from= and to=, and route R20 refused to a
 * session that is not a sovereign-admin's and for a day already held. Every
 * row, line and cell is checked by its rendered text for a value, n/a, a
 * scope the snapshot does not hold, an unknown commit, a gap, no snapshot
 * yet, a read in flight and a read that fails; a namespace scope, and a region
 * with an Organization, Environment or Application, read nothing and say why.
 * The comparison is the one route R16 answers for two days of a Sovereign of
 * two regions: history-answer.json, which the Go test TestSnapshotOfTwoRegions
 * asserts is that answer and writes again with UPDATE_HISTORY_ANSWER=1.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { POSTURE, SUBJECTS } from './fixture'
import ANSWER from './history-answer.json'
import type { PostureTab } from './state'

// The helpers below repeat those of the other screens' test files: a module under src/pages that only tests
// import is an orphan to src/pages/orphaned-page-components.test.ts.
type Answer = { status: number; body?: unknown } | 'pending'
type Routes = Record<string, Answer | ((u: URL, method: string) => Answer)>

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

/** The two sessions of /whoami as the API answers them: an Organization user's and a sovereign-admin's. */
const ORG_USER: Answer = { status: 200, body: { email: 'olga@acme.test', tier: 'org-admin', orgScoped: true } }
const ADMIN: Answer = { status: 200, body: { email: 'sam@sovereign.test', tier: 'admin' } }

const TODAY = '2026-12-07'
const point = (date: string, held: boolean, overall: number | null, axes: Record<string, number | null> | null, commit: string | null) => ({ date, held, overall, axes, commit })
/** A held day, a day whose snapshot holds no posture of the scope, a gap (12-06) and today with nothing measured and its commit not known. */
const POINTS = [
  point('2026-12-04', true, 71, { security: 60, readiness: 80 }, 'aaaaaaaaaaaa1111'),
  point('2026-12-05', false, null, null, 'bbbbbbbbbbbb2222'),
  point(TODAY, true, null, { security: null }, null),
]
let session: Answer
let points: unknown[]
let first: string | null
let compare: unknown[]
let snapshot: Answer

/**
 * Route R16 with the server's rules: no namespace or workload scope, a region at the scope of the Sovereign only,
 * value is the axis asked for, compare needs both days and each must be held.
 */
function r16(u: URL): Answer {
  const p = u.searchParams
  const axis = p.get('axis') ?? ''
  const from = p.get('from') ?? ''
  const to = p.get('to') ?? ''
  const scope = p.get('scope') ?? 'sovereign'
  if (scope === 'namespace' || scope === 'workload') return { status: 400, body: { error: 'invalid-parameter', parameter: 'scope', detail: 'scope: a snapshot holds the scopes sovereign, organization, environment and application' } }
  if (p.get('region') && scope !== 'sovereign') return { status: 400, body: { error: 'invalid-parameter', parameter: 'region', detail: 'region: a snapshot holds a region at the scope sovereign only' } }
  if (!from !== !to) return { status: 400, body: { error: 'invalid-parameter', parameter: 'from', detail: 'from: from and to name the two snapshots to compare, both or neither' } }
  const held = new Set((points as Array<{ date: string }>).map((x) => x.date))
  for (const d of [from, to]) if (d && !held.has(d)) return { status: 404, body: { error: 'snapshot-not-found', detail: `no posture snapshot is committed for ${d}` } }
  const pts = (points as Array<{ axes: Record<string, number | null> | null }>).map((x) => ({ ...x, value: axis ? (x.axes?.[axis] ?? null) : null }))
  return {
    status: 200,
    body: { window: { from: '2026-11-08', to: TODAY }, first, points: pts, gaps: first ? ['2026-12-06'] : [], compare: from ? compare : null },
  }
}

function routes(extra: Routes = {}): Routes {
  return {
    '/api/v1/whoami': () => session,
    '/compliance/posture': { status: 200, body: POSTURE },
    '/compliance/subjects': { status: 200, body: { items: SUBJECTS, nextCursor: '' } },
    '/compliance/clusters': { status: 200, body: { items: [] } },
    '/compliance/history': (u) => r16(u),
    '/compliance/snapshot': (_u, method) => (method !== 'POST' ? { status: 405 } : session !== ADMIN ? { status: 403, body: { error: 'forbidden', detail: 'Only a sovereign-admin takes a posture snapshot.' } } : snapshot),
    ...extra,
  }
}

/** Puts a fetch in place that answers the paths of routes (after /api/v1/sovereigns/d1), records every method and URL asked for, and answers 404 with no body for any other. */
function serve(rs: Routes): string[] {
  const out: string[] = []
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    const method = (init?.method ?? (input instanceof Request ? input.method : 'GET')).toUpperCase()
    out.push(`${method} ${u.pathname}${u.search}`)
    const r = rs[u.pathname.replace(/^.*\/v1\/sovereigns\/d1/, '')]
    const a = typeof r === 'function' ? r(u, method) : (r ?? { status: 404 })
    if (a === 'pending') return new Promise<Response>(() => {})
    return new Response(a.body === undefined ? '404 page not found' : JSON.stringify(a.body), {
      status: a.status,
      headers: { 'Content-Type': a.body === undefined ? 'text/plain' : 'application/json' },
    })
  })
  return out
}

const TABS: Array<[string, PostureTab]> = [
  ['/posture', 'overview'],
  ['/posture/history', 'history'],
]

function renderHub(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const rs = TABS.map(([path, tab]) => createRoute({ getParentRoute: () => root, path, component: () => <PostureLayout tab={tab} /> }))
  const router = createRouter({ routeTree: root.addChildren(rs), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return { search: () => new URLSearchParams(router.state.location.searchStr), path: () => router.state.location.pathname }
}

const text = (id: string) => screen.getByTestId(id).textContent
/** The text of every cell of the rows of a table, by column; a column the row lacks is <absent>. */
const cells = (row: string, cols: string[]) => screen.queryAllByTestId(row).map((r) => cols.map((c) => r.querySelector(`[data-col="${c}"]`)?.textContent ?? '<absent>'))
const historyAsked = (asked: string[]) => asked.filter((a) => a.includes('/compliance/history')).map((a) => new URLSearchParams(a.split('?')[1] ?? ''))

let asked: string[]

beforeEach(() => {
  session = ORG_USER
  points = POINTS
  first = '2026-12-04'
  compare = ANSWER.compare
  snapshot = { status: 202, body: { changeId: 'c-1', commit: 'cccccccccccc3333dddd', noop: false, state: 'committed', date: TODAY } }
  asked = serve(routes())
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('posture hub — History (S13)', () => {
  it('lists each day of the window held by a snapshot with its overall, its commit, the gaps and the first snapshot', async () => {
    renderHub('/posture/history')
    await waitFor(() => expect(screen.getByTestId('posture-history-points')).toBeTruthy())
    expect(text('posture-question')).toBe('How has the posture of this scope moved day by day, and what changed between two days?')
    expect(cells('posture-history-row', ['date', 'overall', 'value', 'commit'])).toEqual([
      ['2026-12-04', '71', '<absent>', 'aaaaaaaaaaaa'],
      ['2026-12-05', 'not in this snapshot', '<absent>', 'bbbbbbbbbbbb'],
      [TODAY, 'n/a', '<absent>', 'not known'],
    ])
    expect(text('posture-history-window')).toBe(`The snapshots of 2026-11-08 to ${TODAY}. The first snapshot is of 2026-12-04.`)
    expect(text('posture-history-gaps')).toBe('No snapshot was taken on one day, and none ever will be: 2026-12-06.')
    expect(text('posture-history-compare-hint')).toBe('Choose two days to list the scopes whose overall changed between them.')
    const [q] = historyAsked(asked)
    expect([q.get('days'), q.get('axis'), q.get('from'), q.get('to'), q.get('scope')]).toEqual(['30', null, null, null, null])
    expect(screen.queryByTestId('posture-history-take')).toBeNull()
  })

  it('reads the scope and region of the filter bar, the axis of the address and the window chosen', async () => {
    const hub = renderHub('/posture/history?org=acme&axis=security')
    await waitFor(() => expect(screen.getByTestId('posture-history-points')).toBeTruthy())
    expect(cells('posture-history-row', ['date', 'overall', 'value'])).toEqual([
      ['2026-12-04', '71', '60'],
      ['2026-12-05', 'not in this snapshot', 'not in this snapshot'],
      [TODAY, 'n/a', 'n/a'],
    ])
    fireEvent.click(screen.getByTestId('posture-history-days-90'))
    await waitFor(() => expect(hub.search().get('view')).toBe('90d'))
    await waitFor(() => expect(historyAsked(asked).some((q) => q.get('days') === '90')).toBe(true))
    const q = historyAsked(asked).at(-1) as URLSearchParams
    expect([q.get('scope'), q.get('scopeId'), q.get('axis'), q.get('days')]).toEqual(['organization', 'acme', 'security', '90'])
    fireEvent.click(screen.getByTestId('posture-history-days-30'))
    await waitFor(() => expect(hub.search().get('view')).toBeNull())
    expect(historyAsked(asked).every((a) => a.get('region') === null)).toBe(true)
    // The region of the filter bar is the region's line of the snapshots, at the scope of the Sovereign.
    cleanup()
    asked = serve(routes())
    renderHub('/posture/history?region=c2')
    await waitFor(() => expect(screen.getByTestId('posture-history-points')).toBeTruthy())
    const r = historyAsked(asked).at(-1) as URLSearchParams
    expect([r.get('region'), r.get('scope'), r.get('scopeId'), r.get('days')]).toEqual(['c2', null, null, '30'])
  })

  it('compares two snapshots once both days are chosen, names a region on its own row only, and says when no overall differs', async () => {
    // Route R16's own answer: without the two days it holds no comparison, as the route answers then.
    asked = serve(routes({ '/compliance/history': (u) => ({ status: 200, body: u.searchParams.get('from') ? ANSWER : { ...ANSWER, compare: null } }) }))
    const hub = renderHub('/posture/history')
    await waitFor(() => expect(screen.getByTestId('posture-history-from')).toBeTruthy())
    fireEvent.change(screen.getByTestId('posture-history-from'), { target: { value: ANSWER.window.from } })
    await waitFor(() => expect(hub.search().get('from')).toBe(ANSWER.window.from))
    expect(historyAsked(asked).every((q) => !q.get('from'))).toBe(true)
    expect(text('posture-history-compare-hint')).toBe('Choose two days to list the scopes whose overall changed between them.')
    fireEvent.change(screen.getByTestId('posture-history-to'), { target: { value: ANSWER.window.to } })
    await waitFor(() => expect(screen.getAllByTestId('posture-history-compare-row')).toHaveLength(8))
    const table = screen.getByTestId('posture-history-compare-rows')
    expect([...table.querySelectorAll('th')].map((th) => th.textContent)).toEqual(['Scope', '2026-12-06', '2026-12-07'])
    expect(screen.getAllByTestId('posture-history-compare-row').map((r) => r.children.length)).toEqual(Array(8).fill(3))
    const rows = cells('posture-history-compare-row', ['scope', 'from', 'to'])
    expect(rows).toEqual([
      ['Sovereign', '75', '68'],
      ['region c2', '67', '75'],
      ['organization acme', '74', '70'],
      ['organization shop', 'not in this snapshot', '75'],
      ['environment acme-prod', '74', '70'],
      ['environment shop-dev', 'not in this snapshot', '75'],
      ['application acme/api', '67', 'not in this snapshot'],
      ['application shop/cart', 'not in this snapshot', '75'],
    ])
    // A region shows on a region's row only: the rows of the Sovereign, Organizations, Environments and Applications name none.
    expect(rows.filter((r) => r.join(' ').match(/\bc2\b/))).toEqual([['region c2', '67', '75']])
    const q = historyAsked(asked).at(-1) as URLSearchParams
    expect([q.get('from'), q.get('to')]).toEqual([ANSWER.window.from, ANSWER.window.to])
    cleanup()
    compare = []
    asked = serve(routes())
    renderHub(`/posture/history?from=2026-12-04&to=${TODAY}`)
    await waitFor(() => expect(text('posture-history-compare-none')).toBe(`No scope's overall differs between 2026-12-04 and ${TODAY}.`))
  })

  it('leaves the two days behind when the tab changes', async () => {
    const hub = renderHub(`/posture/history?from=2026-12-04&to=${TODAY}&view=7d`)
    await waitFor(() => expect(screen.getByTestId('posture-history-points')).toBeTruthy())
    expect(historyAsked(asked)[0].get('days')).toBe('7')
    fireEvent.click(screen.getByTestId('posture-tab-overview'))
    await waitFor(() => expect(hub.path()).toBe('/posture'))
    expect([hub.search().get('from'), hub.search().get('to'), hub.search().get('view')]).toEqual([null, null, null])
  })

  it('says that no snapshot is committed yet', async () => {
    points = []
    first = null
    renderHub('/posture/history')
    await waitFor(() => expect(text('posture-history-none')).toBe('No snapshot of these days is committed.'))
    expect(text('posture-history-window')).toBe(`The snapshots of 2026-11-08 to ${TODAY}. No posture snapshot is committed yet: the first is taken after midnight UTC.`)
    expect(screen.queryByTestId('posture-history-gaps')).toBeNull()
  })

  it('says a read in flight and a read that fails, and a comparison of a day not held', async () => {
    asked = serve(routes({ '/compliance/history': 'pending' }))
    renderHub('/posture/history')
    await waitFor(() => expect(text('posture-history-loading')).toBe('Reading the snapshots…'))
    cleanup()
    asked = serve(routes({ '/compliance/history': { status: 503, body: { error: 'git-unavailable', detail: 'the commit library is not configured' } } }))
    renderHub('/posture/history')
    await waitFor(() => expect(text('posture-error')).toBe('The history is not read: The route answered HTTP 503 git-unavailable: the commit library is not configured.'))
    cleanup()
    asked = serve(routes())
    const hub = renderHub('/posture/history?from=2026-12-01&to=2026-12-04')
    await waitFor(() => expect(text('posture-error')).toBe('The history is not read: The route answered HTTP 404 snapshot-not-found: no posture snapshot is committed for 2026-12-01.'))
    // The two days stay on the screen with no claim of a comparison, and clearing one reads the history again.
    expect([(screen.getByTestId('posture-history-from') as HTMLSelectElement).value, (screen.getByTestId('posture-history-to') as HTMLSelectElement).value]).toEqual(['2026-12-01', '2026-12-04'])
    expect([screen.queryByTestId('posture-history-compare-none'), screen.queryByTestId('posture-history-compare-rows')]).toEqual([null, null])
    fireEvent.change(screen.getByTestId('posture-history-from'), { target: { value: '' } })
    await waitFor(() => expect(hub.search().get('from')).toBeNull())
    await waitFor(() => expect(screen.getByTestId('posture-history-points')).toBeTruthy())
    expect([screen.queryByTestId('posture-error'), text('posture-history-compare-hint')]).toEqual([null, 'Choose two days to list the scopes whose overall changed between them.'])
  })

  it('reads nothing for a namespace, nor for a region with an Organization: a snapshot holds neither', async () => {
    renderHub('/posture/history?region=c1&ns=acme')
    await waitFor(() => expect(text('posture-history-narrow')).toBe('A snapshot holds the Sovereign, its regions, Organizations, Environments and Applications: clear the Namespace filter and the workload to read the history.'))
    expect(historyAsked(asked)).toEqual([])
    cleanup()
    renderHub('/posture/history?region=c1&org=acme')
    await waitFor(() =>
      expect(text('posture-history-regional')).toBe(
        'A snapshot holds a region as a whole only: clear the Region filter to read the history of this scope across every region, or the Organization, Environment and Application filters to read the history of the region.',
      ),
    )
    expect(screen.queryByTestId('posture-error')).toBeNull()
    expect(historyAsked(asked)).toEqual([])
  })

  it('offers a sovereign-admin the snapshot of a day not held, and shows what route R20 answers', async () => {
    session = ADMIN
    points = POINTS.slice(0, 2)
    renderHub('/posture/history')
    await waitFor(() => expect(text('posture-history-take')).toBe(`Take the snapshot of ${TODAY} now`))
    points = POINTS
    fireEvent.click(screen.getByTestId('posture-history-take'))
    await waitFor(() => expect(text('posture-history-taken')).toBe(`The snapshot of ${TODAY} is committed: cccccccccccc.`))
    expect(asked).toContain('POST /api/v1/sovereigns/d1/compliance/snapshot')
    await waitFor(() => expect(screen.queryByTestId('posture-history-take')).toBeNull())
    expect(cells('posture-history-row', ['date'])).toEqual([['2026-12-04'], ['2026-12-05'], [TODAY]])
    expect(text('posture-history-taken')).toBe(`The snapshot of ${TODAY} is committed: cccccccccccc.`)

    cleanup()
    points = POINTS.slice(0, 2)
    snapshot = { status: 409, body: { error: 'exists', path: 'x', detail: `The posture snapshot of ${TODAY} is committed; a snapshot is never rewritten.` } }
    renderHub('/posture/history')
    await waitFor(() => expect(screen.getByTestId('posture-history-take')).toBeTruthy())
    fireEvent.click(screen.getByTestId('posture-history-take'))
    await waitFor(() => expect(text('posture-history-taken')).toBe(`No snapshot was taken: The posture snapshot of ${TODAY} is committed; a snapshot is never rewritten.`))
  })

  it('offers no snapshot to an Organization session, nor for a day already held', async () => {
    points = POINTS.slice(0, 2)
    renderHub('/posture/history')
    await waitFor(() => expect(screen.getByTestId('posture-history-points')).toBeTruthy())
    await waitFor(() => expect(asked.some((a) => a.includes('/whoami'))).toBe(true))
    expect(screen.queryByTestId('posture-history-take')).toBeNull()
    cleanup()
    session = ADMIN
    points = POINTS
    renderHub('/posture/history')
    await waitFor(() => expect(screen.getByTestId('posture-history-points')).toBeTruthy())
    await waitFor(() => expect(asked.filter((a) => a.includes('/whoami')).length).toBeGreaterThan(1))
    expect(screen.queryByTestId('posture-history-take')).toBeNull()
  })
})
