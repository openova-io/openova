/**
 * ResilienceTab.test.tsx — screen S8, Resilience (CMP-113), on route R14 as
 * the API answers it, with the server's rules in the fake: ?view= one of
 * locations, schedules and continuity (400 otherwise), the summary in every
 * view. Every row and cell is checked by its rendered text: a schedule judged
 * by rule B, a storage location, a Continuum with rule C on it, the regions
 * it spans and the separation the self route states. A kind the cache does
 * not hold, an API that does not answer the Continuums, a read in flight, a
 * read that fails and an empty list each read as what they are; each tile is
 * a filter of its view, a row opens its drawer, and the screen never writes.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { SELF_QUERY_KEY } from '@/shared/lib/sovereignSelf'
import { PostureLayout } from './PostureLayout'
import { POSTURE, SUBJECTS } from './fixture'
import type { PostureTab } from './state'

// The helpers below repeat those of the other screens' test files: a module under src/pages that only tests
// import is an orphan to src/pages/orphaned-page-components.test.ts.
type Answer = { status: number; body?: unknown } | 'pending'
type Routes = Record<string, Answer | ((u: URL, method: string) => Answer)>

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

const SCHEDULES = [
  {
    engine: 'velero', namespace: 'velero', name: 'nightly', expression: '0 2 * * *', paused: false, intervalSeconds: 86400,
    result: 'pass', message: 'Its last success is within one interval.',
    lastSuccess: { name: 'nightly-20261207', phase: 'Completed', finished: '2026-12-07T02:10:00Z' },
    newestRun: { name: 'nightly-20261207', phase: 'Completed', finished: '2026-12-07T02:10:00Z' },
    deadline: '2026-12-08T02:10:00Z', subjects: 3,
  },
  {
    engine: 'cnpg', namespace: 'acme', name: 'pg-daily', expression: '0 0 3 * * *', paused: true, intervalSeconds: 0,
    result: 'fail', message: 'The schedule is paused.', lastSuccess: null, newestRun: { name: 'pg-daily-1', phase: 'failed' }, subjects: 1,
  },
]
const LOCATIONS = [
  { namespace: 'velero', name: 'default', provider: 'aws', bucket: 'backups', default: true, phase: 'Available', lastValidated: '2026-12-07T01:00:00Z' },
  { namespace: 'velero', name: 'second', provider: 'aws', bucket: 'backups-b', default: false, phase: 'Unavailable' },
  { namespace: 'velero', name: 'fresh', provider: '', bucket: '', default: false, phase: '' },
]
// The rows as the route answers them: the outcome the continuum controller writes (its Blocked is the phase
// Degraded), lossMode as the boolean it writes, and the sentence of rule C the route builds.
const CONTINUUMS = [
  {
    namespace: 'acme', name: 'db-dr', application: 'acme/db', group: 'acme/tier-1', regions: ['c1', 'c2'], primaryRegion: 'c1', desiredPrimaryRegion: 'c2',
    phase: 'Degraded', converged: false, leaseHolder: 'c2',
    transition: { id: 't-7', from: 'c1', to: 'c2', startedAt: '2026-12-07T08:00:00Z', lossMode: true, outcome: 'Blocked', message: 'primary region c1 lost and no other region of the placement is reachable' },
    result: 'fail', message: 'the Continuum acme/db-dr is Degraded: primary region c1 lost and no other region of the placement is reachable',
  },
  {
    namespace: 'acme', name: 'web-dr', application: 'acme/web', group: 'acme/tier-1', regions: ['c1', 'c2'], primaryRegion: 'c1', desiredPrimaryRegion: 'c1',
    phase: 'Healthy', converged: true, leaseHolder: 'c1',
    transition: { id: 't-6', from: 'c2', to: 'c1', startedAt: '2026-12-01T08:00:00Z', lossMode: false, outcome: 'Converged', message: 'moved from c2 to c1' },
    result: 'pass', message: 'the Continuum acme/web-dr is Healthy and converged on the Primary c1',
  },
  {
    namespace: 'shop', name: 'cache-dr', application: '', group: 'shop/cache-dr', regions: [], primaryRegion: '', desiredPrimaryRegion: '',
    phase: '', converged: false, leaseHolder: '', transition: { lossMode: false },
    result: 'warn', message: 'the Continuum shop/cache-dr states no phase: the continuum controller has not reported on it',
  },
]
// Each count holds a value no other holds, so a tile or a hint that reads the wrong field shows a wrong number.
const SUMMARY = {
  subjects: 11, declared: 10, recent: 8, schedules: 7, schedulesFailing: 2, locations: 5, locationsAvailable: 4,
  continuums: 9, groups: 6, groupsHealthy: 3, groupsFailing: 1, unread: [] as string[], continuityUnread: [] as string[],
}

let items: { schedules: unknown[]; locations: unknown[]; continuity: unknown[] }
let summary: Record<string, unknown>
let r14Override: Answer | null
let self: Answer

/** Route R14 with the server's rules: view is one of three (schedules when absent), and the summary comes in every view. */
function r14(u: URL): Answer {
  if (r14Override) return r14Override
  const view = u.searchParams.get('view') ?? 'schedules'
  if (view !== 'schedules' && view !== 'locations' && view !== 'continuity') {
    return { status: 400, body: { error: 'invalid-parameter', parameter: 'view', detail: 'one of locations, schedules, continuity' } }
  }
  return { status: 200, body: { items: items[view], summary } }
}

function routes(): Routes {
  return {
    '/api/v1/whoami': { status: 200, body: { email: 'sam@sovereign.test', tier: 'admin' } },
    '/api/v1/sovereign/self': () => self,
    '/compliance/posture': { status: 200, body: POSTURE },
    '/compliance/subjects': { status: 200, body: { items: SUBJECTS, nextCursor: '' } },
    '/compliance/clusters': { status: 200, body: { items: [] } },
    '/compliance/resilience': (u) => r14(u),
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
    return new Response(a.body === undefined ? '404 page not found' : typeof a.body === 'string' ? a.body : JSON.stringify(a.body), {
      status: a.status,
      headers: { 'Content-Type': a.body === undefined ? 'text/plain' : 'application/json' },
    })
  })
  return out
}

const TABS: Array<[string, PostureTab]> = [
  ['/posture', 'overview'],
  ['/posture/resilience', 'resilience'],
]

/** Renders the hub at entry; seed puts answers in the query client first, as another page of the console would have. */
function renderHub(entry: string, seed?: (qc: QueryClient) => void) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const rs = TABS.map(([path, tab]) => createRoute({ getParentRoute: () => root, path, component: () => <PostureLayout tab={tab} /> }))
  const router = createRouter({ routeTree: root.addChildren(rs), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  seed?.(qc)
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return { search: () => new URLSearchParams(router.state.location.searchStr) }
}

const text = (id: string) => screen.getByTestId(id).textContent
/** The text of every cell of the rows of a table, by column; a column the row lacks is <absent>. */
const cells = (row: string, cols: string[]) => screen.queryAllByTestId(row).map((r) => cols.map((c) => r.querySelector(`[data-col="${c}"]`)?.textContent ?? '<absent>'))
/** The queries of route R14 asked for, in order. */
const r14Asked = (asked: string[]) => asked.filter((a) => a.includes('/compliance/resilience')).map((a) => new URLSearchParams(a.split('?')[1] ?? ''))
/** The three tiles: each value, and its reason where the value is not measured. */
const tiles = () =>
  ['resilience-schedules-failing', 'resilience-locations-available', 'resilience-groups-healthy'].map((id) => [
    text(`posture-tile-${id}-value`),
    screen.queryByTestId(`posture-tile-${id}-reason`)?.textContent ?? '',
  ])

let asked: string[]

beforeEach(() => {
  items = { schedules: SCHEDULES, locations: LOCATIONS, continuity: CONTINUUMS }
  summary = { ...SUMMARY }
  r14Override = null
  self = { status: 200, body: { deploymentId: 'd1', regionSeparation: 'site', regionSeparationMessage: 'The regions run in two sites' } }
  asked = serve(routes())
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('posture hub — Resilience (S8)', () => {
  it('lists each backup schedule with rule B on it, the tiles of the summary, and asks the view schedules', async () => {
    renderHub('/posture/resilience')
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-schedules-row')).toHaveLength(2))
    expect(text('posture-question')).toBe('Can this scope be restored, and does each Application run where it should?')
    expect(cells('posture-resilience-schedules-row', ['name', 'engine', 'expression', 'paused', 'result', 'lastSuccess', 'deadline', 'subjects', 'message'])).toEqual([
      ['velero/nightly', 'velero', '0 2 * * *', 'no', 'pass', '2026-12-07T02:10:00Z', '2026-12-08T02:10:00Z', '3', 'Its last success is within one interval.'],
      ['acme/pg-daily', 'cnpg', '0 0 3 * * *', 'yes', 'fail', 'none', 'not known', '1', 'The schedule is paused.'],
    ])
    // Each tile shows its own count and each hint its own totals: a tile, or a hint, that reads another field of
    // the summary (the Continuity tile groupsFailing, the hint of the schedules their failing count, the healthy and
    // failing groups swapped, the schedules and the locations tiles swapped) shows a number of another field.
    expect(tiles()).toEqual([['2', ''], ['4', ''], ['3', '']])
    expect(['resilience-schedules-failing', 'resilience-locations-available', 'resilience-groups-healthy'].map((id) => text(`posture-tile-${id}`))).toEqual([
      'Schedules failing2of 7; a click lists them',
      'Locations available4of 5; a click lists the others',
      'Continuity groups healthy3of 6; 1 failing; a click lists the failing',
    ])
    expect(screen.getByTestId('posture-resilience-view-schedules').getAttribute('aria-pressed')).toBe('true')
    expect(r14Asked(asked).map((q) => [q.get('view'), q.get('region'), q.get('scope')])).toEqual([['schedules', null, null]])
    expect(screen.queryByTestId('posture-resilience-schedules-unread')).toBeNull()
  })

  it('reads the scope and the region of the filter bar', async () => {
    renderHub('/posture/resilience?org=acme&region=c2&view=continuity')
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-continuity-row')).toHaveLength(3))
    const q = r14Asked(asked).at(-1) as URLSearchParams
    expect([q.get('view'), q.get('region'), q.get('scope'), q.get('scopeId')]).toEqual(['continuity', 'c2', 'organization', 'acme'])
  })

  it('filters the failing schedules by its tile, and a second click clears the filter', async () => {
    // A schedule rule B does not judge (its runs are not read) is not failing: the filter leaves it out.
    items.schedules = [
      ...SCHEDULES,
      { engine: 'velero', namespace: 'velero', name: 'weekly', expression: '0 3 * * 0', paused: false, intervalSeconds: 604800, result: 'not-measured', message: 'The runs of the backup tool are not read.', lastSuccess: null, newestRun: null, subjects: 2 },
    ]
    const hub = renderHub('/posture/resilience')
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-schedules-row')).toHaveLength(3))
    fireEvent.click(screen.getByTestId('posture-tile-resilience-schedules-failing'))
    await waitFor(() => expect(hub.search().get('tile')).toBe('failing'))
    expect(screen.getByTestId('posture-tile-resilience-schedules-failing').getAttribute('aria-pressed')).toBe('true')
    expect(screen.getAllByTestId('posture-resilience-schedules-row').map((r) => r.getAttribute('data-key'))).toEqual(['cnpg|acme/pg-daily'])
    fireEvent.click(screen.getByTestId('posture-tile-resilience-schedules-failing'))
    await waitFor(() => expect(hub.search().get('tile')).toBeNull())
    expect(screen.getAllByTestId('posture-resilience-schedules-row')).toHaveLength(3)
    // No failing schedule: the filter says so, never an empty table with no reason.
    cleanup()
    items.schedules = [SCHEDULES[0]]
    asked = serve(routes())
    renderHub('/posture/resilience?tile=failing')
    await waitFor(() => expect(text('posture-resilience-schedules-empty')).toBe('No schedule in view fails rule B.'))
  })

  it('opens a schedule in the drawer with its runs, and closes it', async () => {
    const hub = renderHub('/posture/resilience')
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-schedules-row')).toHaveLength(2))
    fireEvent.click(screen.getAllByTestId('posture-resilience-schedules-row')[1])
    await waitFor(() => expect(hub.search().get('open')).toBe('cnpg|acme/pg-daily'))
    expect(within(screen.getByTestId('posture-drawer')).getByTestId('posture-resilience-schedule')).toBeTruthy()
    expect([dd2('result'), dd2('interval'), dd2('lastSuccess'), dd2('newestRun')]).toEqual(['fail: The schedule is paused.', 'not known', 'none', 'pg-daily-1, failed'])
    fireEvent.click(screen.getAllByTestId('posture-resilience-schedules-row')[0])
    await waitFor(() => expect(hub.search().get('open')).toBe('velero|velero/nightly'))
    expect([dd2('interval'), dd2('lastSuccess'), dd2('newestRun')]).toEqual(['86400 s', 'nightly-20261207, 2026-12-07T02:10:00Z', 'nightly-20261207, Completed'])
    fireEvent.click(screen.getByTestId('posture-drawer-close'))
    await waitFor(() => expect(hub.search().get('open')).toBeNull())
    expect(screen.queryByTestId('posture-drawer')).toBeNull()
  })

  it('lists the storage locations, and filters those not available by their tile', async () => {
    const hub = renderHub('/posture/resilience')
    await waitFor(() => expect(screen.getByTestId('posture-resilience-view-locations')).toBeTruthy())
    fireEvent.click(screen.getByTestId('posture-resilience-view-locations'))
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-locations-row')).toHaveLength(3))
    expect(hub.search().get('view')).toBe('locations')
    expect(cells('posture-resilience-locations-row', ['name', 'provider', 'bucket', 'default', 'phase', 'lastValidated'])).toEqual([
      ['velero/default', 'aws', 'backups', 'yes', 'Available', '2026-12-07T01:00:00Z'],
      ['velero/second', 'aws', 'backups-b', 'no', 'Unavailable', 'never'],
      ['velero/fresh', '—', '—', 'no', 'not reported', 'never'],
    ])
    expect(r14Asked(asked).at(-1)?.get('view')).toBe('locations')
    fireEvent.click(screen.getByTestId('posture-tile-resilience-locations-available'))
    await waitFor(() => expect(hub.search().get('tile')).toBe('unavailable'))
    expect(screen.getAllByTestId('posture-resilience-locations-row').map((r) => r.getAttribute('data-key'))).toEqual(['velero/second', 'velero/fresh'])
    fireEvent.click(screen.getByTestId('posture-tile-resilience-locations-available'))
    await waitFor(() => expect(hub.search().get('tile')).toBeNull())
    expect(screen.getAllByTestId('posture-resilience-locations-row')).toHaveLength(3)
    // The tile of the schedules filters in its own view.
    fireEvent.click(screen.getByTestId('posture-tile-resilience-schedules-failing'))
    await waitFor(() => expect([hub.search().get('view'), hub.search().get('tile')]).toEqual([null, 'failing']))
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-schedules-row')).toHaveLength(1))
  })

  it('lists each Continuum with rule C on it, filters the failing groups whole, and opens its transition', async () => {
    const hub = renderHub('/posture/resilience?view=continuity')
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-continuity-row')).toHaveLength(3))
    expect(cells('posture-resilience-continuity-row', ['name', 'application', 'group', 'phase', 'converged', 'result', 'message'])).toEqual([
      ['acme/db-dr', 'acme/db', 'acme/tier-1', 'Degraded', 'no', 'fail', 'the Continuum acme/db-dr is Degraded: primary region c1 lost and no other region of the placement is reachable'],
      ['acme/web-dr', 'acme/web', 'acme/tier-1', 'Healthy', 'yes', 'pass', 'the Continuum acme/web-dr is Healthy and converged on the Primary c1'],
      ['shop/cache-dr', 'names none', 'shop/cache-dr', 'not reported', 'no', 'warn', 'the Continuum shop/cache-dr states no phase: the continuum controller has not reported on it'],
    ])
    // A group fails as a whole: its member that passes is listed with the one that fails.
    fireEvent.click(screen.getByTestId('posture-tile-resilience-groups-healthy'))
    await waitFor(() => expect(hub.search().get('tile')).toBe('failing-groups'))
    expect(screen.getAllByTestId('posture-resilience-continuity-row').map((r) => r.getAttribute('data-key'))).toEqual(['acme/db-dr', 'acme/web-dr'])
    fireEvent.click(screen.getAllByTestId('posture-resilience-continuity-row')[0])
    await waitFor(() => expect(hub.search().get('open')).toBe('acme/db-dr'))
    expect([dd2('result'), dd2('primary'), dd2('leaseHolder'), dd2('transition')]).toEqual([
      'fail: the Continuum acme/db-dr is Degraded: primary region c1 lost and no other region of the placement is reachable',
      'c1; desired c2',
      'c2',
      't-7: c1 to c2, started 2026-12-07T08:00:00Z, in loss mode (the region of the old Primary was lost); outcome Blocked; primary region c1 lost and no other region of the placement is reachable',
    ])
    // A move made with lossMode false states no loss mode.
    fireEvent.click(screen.getAllByTestId('posture-resilience-continuity-row')[1])
    await waitFor(() => expect(hub.search().get('open')).toBe('acme/web-dr'))
    expect(dd2('transition')).toBe('t-6: c2 to c1, started 2026-12-01T08:00:00Z; outcome Converged; moved from c2 to c1')
    fireEvent.click(screen.getByTestId('posture-drawer-close'))
    await waitFor(() => expect(hub.search().get('open')).toBeNull())
    // A second click of the tile clears the filter.
    fireEvent.click(screen.getByTestId('posture-tile-resilience-groups-healthy'))
    await waitFor(() => expect(hub.search().get('tile')).toBeNull())
    expect(screen.getAllByTestId('posture-resilience-continuity-row')).toHaveLength(3)
    // No group fails: the filter says so.
    cleanup()
    items.continuity = [CONTINUUMS[1], CONTINUUMS[2]]
    asked = serve(routes())
    renderHub('/posture/resilience?view=continuity&tile=failing-groups')
    await waitFor(() => expect(text('posture-resilience-continuity-empty')).toBe('No continuity group of this scope fails rule C.'))
  })

  it('opens a Continuum that reports no transition', async () => {
    renderHub('/posture/resilience?view=continuity&open=shop%2Fcache-dr')
    await waitFor(() => expect(screen.getByTestId('posture-resilience-continuum')).toBeTruthy())
    expect([dd2('primary'), dd2('leaseHolder'), dd2('transition')]).toEqual(['none committed; desired none stated', 'none', 'The controller reports no transition.'])
  })

  it('shows the regions of each Continuum and the separation the self route states, known or not', async () => {
    renderHub('/posture/resilience?view=regions')
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-regions-row')).toHaveLength(3))
    expect(cells('posture-resilience-regions-row', ['name', 'application', 'regions', 'primary', 'desired', 'leaseHolder'])).toEqual([
      ['acme/db-dr', 'acme/db', 'c1, c2', 'c1', 'c2', 'c2'],
      ['acme/web-dr', 'acme/web', 'c1, c2', 'c1', 'c1', 'c1'],
      ['shop/cache-dr', 'names none', 'none declared', 'none committed', 'none stated', 'none'],
    ])
    await waitFor(() => expect(text('posture-resilience-separation-value')).toBe('site'))
    expect(text('posture-resilience-separation')).toBe('Region separation: site. The regions run in two sites')
    expect(r14Asked(asked).at(-1)?.get('view')).toBe('continuity')
    const states: Array<[Answer, string]> = [
      [{ status: 200, body: { deploymentId: 'd1' } }, 'Region separation: not known: the Sovereign object of this cluster states none'],
      [{ status: 404 }, 'Region separation: not known: the self route of this console does not answer'],
      [{ status: 500, body: { error: 'internal' } }, 'Region separation: not known: the self route of this console does not answer'],
      [{ status: 200, body: 'not json' }, 'The region separation is not read: The route answered '],
      ['pending', 'Reading the region separation…'],
    ]
    for (const [answer, want] of states) {
      cleanup()
      self = answer
      asked = serve(routes())
      renderHub('/posture/resilience?view=regions')
      await waitFor(() => expect(screen.getAllByTestId('posture-resilience-regions-row')).toHaveLength(3))
      await waitFor(() => expect(text('posture-resilience-separation')?.startsWith(want)).toBe(true))
    }
  })

  it('reads the one answer of the self route the console holds, and asks the route nothing more', async () => {
    // Another page (the dashboard, useResolvedDeploymentId) has read the self route: the tab shows that answer under
    // the one shared key. A tab with a key of its own asks again, and the route here never answers.
    self = 'pending'
    renderHub('/posture/resilience?view=regions', (qc) => {
      qc.setQueryDefaults(SELF_QUERY_KEY, { gcTime: Infinity })
      qc.setQueryData(SELF_QUERY_KEY, { deploymentId: 'd1', sovereignFQDN: 'alpha.example.org', regionSeparation: 'zone', regionSeparationMessage: 'The regions run in two zones' })
    })
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-regions-row')).toHaveLength(3))
    await waitFor(() => expect(text('posture-resilience-separation')).toBe('Region separation: zone. The regions run in two zones'))
    expect(asked.filter((a) => a.includes('/sovereign/self'))).toEqual([])
  })

  it('reads a kind the cache does not hold as not read, with its reason, in the tiles and in the views', async () => {
    summary = { ...SUMMARY, unread: ['velerobackup', 'velerobackupstoragelocation'], continuityUnread: ['continuum'] }
    renderHub('/posture/resilience')
    await waitFor(() => expect(screen.getByTestId('posture-resilience-schedules-unread')).toBeTruthy())
    expect(tiles()).toEqual([
      ['n/a', 'The kinds of the backup tool are not read yet: velerobackup.'],
      ['n/a', 'The kind velerobackupstoragelocation is not read yet.'],
      ['n/a', 'The Continuum kind is not read yet: its definition has not arrived in the cache of this region.'],
    ])
    expect(text('posture-resilience-schedules-unread')).toBe(
      'Not read yet: velerobackup. A schedule of an engine whose runs are not read is not judged (not-measured), and one whose kind is not read is not listed.',
    )
    fireEvent.click(screen.getByTestId('posture-resilience-view-locations'))
    await waitFor(() => expect(screen.getByTestId('posture-resilience-locations-unread')).toBeTruthy())
    expect(text('posture-resilience-locations-unread')).toBe('The storage locations are not read: the kind velerobackupstoragelocation is not in the cache of this region yet.')
    expect(screen.queryByTestId('posture-resilience-locations')).toBeNull()
    fireEvent.click(screen.getByTestId('posture-resilience-view-continuity'))
    await waitFor(() => expect(screen.getByTestId('posture-resilience-continuity-unread')).toBeTruthy())
    expect(text('posture-resilience-continuity-unread')).toBe('The Continuums are not read: The Continuum kind is not read yet: its definition has not arrived in the cache of this region.')
    expect(screen.queryByTestId('posture-resilience-continuity')).toBeNull()
    // An API that predates the Continuums answers no continuityUnread at all: that never reads as every kind read.
    cleanup()
    summary = { ...SUMMARY }
    delete summary.continuityUnread
    asked = serve(routes())
    renderHub('/posture/resilience?view=continuity')
    await waitFor(() => expect(screen.getByTestId('posture-resilience-continuity-unread')).toBeTruthy())
    expect(tiles()[2]).toEqual(['n/a', 'This API does not answer the Continuums.'])
    expect(text('posture-resilience-continuity-unread')).toBe('The Continuums are not read: This API does not answer the Continuums.')
  })

  it('says why each view is empty', async () => {
    items = { schedules: [], locations: [], continuity: [] }
    const want: Array<[string, string, string]> = [
      ['', 'posture-resilience-schedules-empty', 'No backup schedule covers a subject of this scope.'],
      ['locations', 'posture-resilience-locations-empty', 'The backup tool declares no storage location.'],
      ['continuity', 'posture-resilience-continuity-empty', 'No Continuum governs an Application of this scope.'],
      ['regions', 'posture-resilience-regions-empty', 'No Continuum governs an Application of this scope.'],
    ]
    for (const [view, id, sentence] of want) {
      cleanup()
      asked = serve(routes())
      renderHub(`/posture/resilience${view ? `?view=${view}` : ''}`)
      await waitFor(() => expect(text(id)).toBe(sentence))
    }
  })

  it('reads a failing route and a read in flight as such', async () => {
    r14Override = { status: 503, body: { error: 'not-wired', detail: 'the read model has no cache to read the backup and continuity objects from' } }
    asked = serve(routes())
    renderHub('/posture/resilience')
    await waitFor(() => expect(screen.getByTestId('posture-error')).toBeTruthy())
    expect(text('posture-error')).toBe('The resilience of this scope is not read: The route answered HTTP 503 not-wired: the read model has no cache to read the backup and continuity objects from.')
    expect(screen.queryByTestId('posture-tiles')).toBeNull()
    cleanup()
    r14Override = { status: 404 }
    asked = serve(routes())
    renderHub('/posture/resilience')
    await waitFor(() => expect(text('posture-error')).toBe('The resilience of this scope is not read: The API of this Sovereign does not serve this view.'))
    cleanup()
    r14Override = 'pending'
    asked = serve(routes())
    renderHub('/posture/resilience')
    await waitFor(() => expect(text('posture-resilience-reading')).toBe('Reading the resilience of the scope…'))
    expect(screen.queryByTestId('posture-error')).toBeNull()
  })

  it('never writes: every request of the screen through every view, tile and drawer is a GET', async () => {
    const hub = renderHub('/posture/resilience')
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-schedules-row')).toHaveLength(2))
    for (const v of ['locations', 'continuity', 'regions', 'schedules']) {
      fireEvent.click(screen.getByTestId(`posture-resilience-view-${v}`))
      await waitFor(() => expect(hub.search().get('view')).toBe(v === 'schedules' ? null : v))
    }
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-schedules-row')).toHaveLength(2))
    fireEvent.click(screen.getByTestId('posture-tile-resilience-groups-healthy'))
    await waitFor(() => expect(screen.getAllByTestId('posture-resilience-continuity-row')).toHaveLength(2))
    fireEvent.click(screen.getAllByTestId('posture-resilience-continuity-row')[0])
    await waitFor(() => expect(screen.getByTestId('posture-drawer')).toBeTruthy())
    expect(screen.queryAllByRole('button').some((b) => /primary|switch|fail ?over|promote/i.test(b.textContent ?? ''))).toBe(false)
    expect(r14Asked(asked).map((q) => q.get('view'))).toEqual(expect.arrayContaining(['schedules', 'locations', 'continuity']))
    expect(asked.length).toBeGreaterThan(0)
    expect(asked.filter((a) => !a.startsWith('GET '))).toEqual([])
  })
})

/** The text of the cell of the drawer of a schedule or a Continuum with the column c. */
function dd2(c: string): string | null {
  const drawer = screen.getByTestId('posture-drawer')
  return drawer.querySelector(`[data-col="${c}"]`)?.textContent ?? '<absent>'
}
