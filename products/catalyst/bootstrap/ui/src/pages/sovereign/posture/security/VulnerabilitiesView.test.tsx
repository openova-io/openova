/**
 * VulnerabilitiesView.test.tsx — the screen Security › Vulnerabilities
 * (CMP-093), on route R12 as the API answers it, every column checked by its
 * rendered text: a value, none, n/a with the reason, the read in flight and
 * the read that failed; the tiles and the tile filters; the cluster the route
 * reads named and every other region not known; a region filter of another
 * cluster that reads nothing; a workload that opens its images and their
 * vulnerabilities; and the push.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from '../PostureLayout'
import { POSTURE, SUBJECTS } from '../fixture'
import type { PostureTab } from '../state'
import type { VulnImageRow, VulnRow, VulnWorkloadRow } from './reads'

// The helpers the tests of the Security screens share (Answer to cells) are repeated in each of those test files
// and, up to serve, in SBOMTab.test.tsx: a module under src/pages that only tests import is an orphan to
// src/pages/orphaned-page-components.test.ts.
type Answer = { status: number; body?: unknown } | 'pending'
type Routes = Record<string, Answer | ((u: URL) => Answer)>

/** R1 of the Sovereign: the request reads cluster c1; the Sovereign has the regions c1 and c2. */
const POSTURE_TWO_REGIONS = {
  ...POSTURE,
  regions: [
    { cluster: 'c1', state: 'delivered', reason: '' },
    { cluster: 'c2', state: 'delivered', reason: '' },
  ],
}

const producer = (producer: string, state: string, reason = '') => ({ producer, state, ready: true, version: 'v1', lastReport: '2026-12-05T10:00:00Z', reason })

/** R18 with the scanner of c1 in the state given. */
const clustersWith = (scanner: string, reason = '') => ({
  items: [
    { cluster: 'c1', state: 'delivered', reason: '', producers: [producer('engine', 'reporting'), producer('scanner', scanner, reason)], lockViolations: 0, lockReason: '', conformance: { group: 'Platform conformance', state: 'reporting', reason: '', counts: null, results: null }, exemptions: [] },
    { cluster: 'c2', state: 'delivered', reason: '', producers: [producer('engine', 'reporting'), producer('scanner', 'reporting')], lockViolations: 0, lockReason: '', conformance: { group: 'Platform conformance', state: 'reporting', reason: '', counts: null, results: null }, exemptions: [] },
  ],
})

/** The routes every screen of the hub reads. */
const HUB_ROUTES: Routes = {
  '/compliance/posture': { status: 200, body: POSTURE_TWO_REGIONS },
  '/compliance/subjects': { status: 200, body: { items: SUBJECTS, nextCursor: '' } },
  '/compliance/clusters': { status: 200, body: clustersWith('reporting') },
}

/** Puts a fetch in place that answers the paths of routes (after /api/v1/sovereigns/d1), records every URL asked for, and answers 404 with no body for any other. */
function serve(routes: Routes): string[] {
  const asked: string[] = []
  vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    asked.push(u.pathname + u.search)
    const r = routes[u.pathname.replace(/^.*\/v1\/sovereigns\/d1/, '')]
    const a = typeof r === 'function' ? r(u) : (r ?? { status: 404 })
    if (a === 'pending') return new Promise<Response>(() => {})
    return new Response(a.body === undefined ? '404 page not found' : JSON.stringify(a.body), {
      status: a.status,
      headers: { 'Content-Type': a.body === undefined ? 'text/plain' : 'application/json' },
    })
  })
  return asked
}

const TABS: Array<[string, PostureTab]> = [
  ['/posture', 'overview'],
  ['/posture/security/vulnerabilities', 'vulnerabilities'],
  ['/posture/security/runtime', 'runtime'],
  ['/posture/security/hardening', 'hardening'],
  ['/posture/security/network-secrets', 'network-secrets'],
]

/** The hub at the address entry; search() and path() read the address after a click. */
function renderHub(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const routes = TABS.map(([path, tab]) => createRoute({ getParentRoute: () => root, path, component: () => <PostureLayout tab={tab} /> }))
  const router = createRouter({ routeTree: root.addChildren(routes), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return { router, search: () => new URLSearchParams(router.state.location.searchStr), path: () => router.state.location.pathname }
}

/** The text of a tile's value and of its reason ('' when it shows none). */
const tile = (id: string) => screen.getByTestId(`posture-tile-${id}-value`).textContent
const tileReason = (id: string) => screen.queryByTestId(`posture-tile-${id}-reason`)?.textContent ?? ''

/** The text of every cell of every row of a table of the hub, by column id. */
function cells(testId: string, cols: string[]): string[][] {
  return screen.queryAllByTestId(`${testId}-row`).map((row) => cols.map((c) => row.querySelector(`[data-col="${c}"]`)?.textContent ?? '<absent>'))
}

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

const sev = (critical: number, high: number, medium = 0, low = 0) => ({ critical, high, medium, low, unknown: 0 })
const wl = (kind: string, name: string, scanned: boolean, counts: ReturnType<typeof sev>, o: Partial<VulnWorkloadRow>, results: [string, string]): VulnWorkloadRow => ({
  subject: { cluster: 'c1', namespace: 'acme', kind, name }, organization: 'acme', application: name, exposure: 'production', scanned, counts,
  criticalOverdue: 0, highOverdue: 0, overdue: 0, fixable: 0,
  results: { 'vuln-critical-within-deadline': results[0], 'vuln-high-within-deadline': results[1] } as VulnWorkloadRow['results'], ...o,
})

const WEB = wl('Deployment', 'web', true, sev(2, 1, 0, 3), { criticalOverdue: 1, overdue: 1, fixable: 2 }, ['fail', 'pass'])
const DB = wl('StatefulSet', 'db', true, sev(0, 0), {}, ['pass', 'pass'])
// The API answers pass for a workload no report names: the screen still shows n/a and no mark.
const REPORT = wl('CronJob', 'report', false, sev(0, 0), {}, ['pass', 'pass'])
const SUMMARY = { criticalOverdue: 1, highOverdue: 0, fixable: 2, notScanned: 1 }

const IMAGES: VulnImageRow[] = [{ image: 'harbor.local/acme/web:1.2', digest: 'sha256:0123456789abcdef0123', workloads: 1, counts: sev(2, 1), overdue: 1, fixable: 2 }]
const VULNS: VulnRow[] = [
  { id: 'CVE-2026-0001', severity: 'critical', title: 'openssl overflow', primaryLink: 'https://example.test/CVE-2026-0001', score: 9.8, publishedDate: '2026-10-01T00:00:00Z', fixedVersion: '3.0.9', workloads: 1, images: 1, overdue: 1 },
  { id: 'CVE-2026-0002', severity: 'critical', title: '', primaryLink: '', score: 0, publishedDate: '', fixedVersion: '', workloads: 1, images: 1, overdue: 0 },
]

let rows: VulnWorkloadRow[]
let summary: typeof SUMMARY
let vulnAnswer: Answer | null
let asked: string[]
let reads: number

const vulnerabilities = (u: URL): Answer => {
  reads++
  if (vulnAnswer) return vulnAnswer
  const view = u.searchParams.get('view')
  const one = u.searchParams.get('scope') === 'workload'
  const items = view === 'images' ? IMAGES : view === 'vulnerabilities' ? VULNS : one ? rows.filter((r) => `c1/acme/${r.subject.kind}/${r.subject.name}` === u.searchParams.get('scopeId')) : rows
  return { status: 200, body: { items, nextCursor: '', summary } }
}

function routes(extra: Routes = {}): Routes {
  return { ...HUB_ROUTES, '/compliance/vulnerabilities': vulnerabilities, ...extra }
}

beforeEach(() => {
  rows = [WEB, DB, REPORT]
  summary = SUMMARY
  vulnAnswer = null
  reads = 0
  asked = serve(routes())
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

const COLS = ['workload', 'region', 'critical', 'high', 'fixable', 'criticalOverdue', 'highOverdue', 'deadline', 'exposure', 'organization', 'application']
const ROWS = {
  web: ['Deployment acme/web', 'c1', '2', '1', '2', '1', '0', 'past deadline', 'production', 'acme', 'web'],
  db: ['StatefulSet acme/db', 'c1', '0', '0', '0', '0', '0', '✓ within deadline', 'production', 'acme', 'db'],
  report: ['CronJob acme/report', 'c1', 'n/a', 'n/a', 'n/a', 'n/a', 'n/a', 'n/a', 'production', 'acme', 'report'],
}

describe('posture hub — Security › Vulnerabilities', () => {
  it('renders every column of the Workloads view: a value, 0 from a scanned workload, n/a and no mark for one not scanned; the tiles count from the summary of route R12', async () => {
    renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(cells('posture-vuln-workloads', COLS)).toEqual([ROWS.web, ROWS.db, ROWS.report]))
    expect([tile('vuln-critical-overdue'), tile('vuln-high-overdue'), tile('vuln-fixable'), tile('vuln-not-scanned')]).toEqual(['1', '0', '2', '1'])
    expect(screen.getByTestId('posture-question').textContent).toBe('Which fix removes the most risk, and what is late?')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/vulnerabilities?view=workloads&limit=500')
  })

  it('names the cluster the route reads and says not known for every other region, never its figures', async () => {
    renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(screen.getByTestId('posture-vuln-cluster').textContent).toBe('Figures of the cluster c1: the vulnerability route reads that cluster only.'))
    expect(screen.getAllByTestId('posture-vuln-other-region').map((e) => e.textContent)).toEqual(['c2: not known — the vulnerability route reads the cluster c1 only.'])
  })

  it('a region filter of another cluster reads nothing: every tile reads n/a with the sentence and no table is drawn', async () => {
    renderHub('/posture/security/vulnerabilities?region=c2')
    const sentence = 'Not known for c2: the vulnerability route reads the cluster c1 only.'
    await waitFor(() => expect(screen.getByTestId('posture-error').textContent).toBe(sentence))
    expect([tile('vuln-critical-overdue'), tile('vuln-not-scanned')]).toEqual(['n/a', 'n/a'])
    expect([tileReason('vuln-critical-overdue'), tileReason('vuln-not-scanned')]).toEqual([sentence, sentence])
    expect(asked.filter((a) => a.includes('/vulnerabilities'))).toEqual([])
    expect(screen.queryByTestId('posture-vuln-workloads')).toBeNull()
  })

  it('the tile Not scanned keeps the rows that show n/a, none of which shows a mark; a second click clears it', async () => {
    const h = renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(cells('posture-vuln-workloads', COLS)).toHaveLength(3))
    fireEvent.click(screen.getByTestId('posture-tile-vuln-not-scanned'))
    await waitFor(() => expect(h.search().get('tile')).toBe('not-scanned'))
    expect(cells('posture-vuln-workloads', COLS)).toEqual([ROWS.report])
    expect(screen.getByTestId('posture-vuln-workloads').textContent).not.toContain('✓')
    expect(screen.getByTestId('posture-vuln-workloads').querySelector('[data-tone="good"]')).toBeNull()
    fireEvent.click(screen.getByTestId('posture-tile-vuln-not-scanned'))
    await waitFor(() => expect(h.search().get('tile')).toBeNull())
    expect(cells('posture-vuln-workloads', COLS)).toHaveLength(3)
  })

  it('the tiles Critical past deadline and High past deadline keep the workloads with one; none left shows the empty sentence', async () => {
    const h = renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(cells('posture-vuln-workloads', COLS)).toHaveLength(3))
    fireEvent.click(screen.getByTestId('posture-tile-vuln-critical-overdue'))
    await waitFor(() => expect(h.search().get('tile')).toBe('critical-overdue'))
    expect(cells('posture-vuln-workloads', COLS)).toEqual([ROWS.web])
    fireEvent.click(screen.getByTestId('posture-tile-vuln-high-overdue'))
    await waitFor(() => expect(h.search().get('tile')).toBe('high-overdue'))
    expect(screen.getByTestId('posture-vuln-workloads-empty').textContent).toBe('No workload of this view matches the filters.')
  })

  it('with no workload scanned the deadline and fix tiles read n/a with the scanner\x27s reason, never 0, and the Images view says not known', async () => {
    rows = [REPORT]
    summary = { criticalOverdue: 0, highOverdue: 0, fixable: 0, notScanned: 1 }
    serve(routes({ '/compliance/clusters': { status: 200, body: clustersWith('not-reporting', 'The scanner is not installed in this region') } }))
    const h = renderHub('/posture/security/vulnerabilities')
    const reason = 'No workload of this scope is scanned: The scanner is not installed in this region.'
    await waitFor(() => expect(tileReason('vuln-critical-overdue')).toBe(reason))
    expect([tile('vuln-critical-overdue'), tile('vuln-high-overdue'), tile('vuln-fixable'), tile('vuln-not-scanned')]).toEqual(['n/a', 'n/a', 'n/a', '1'])
    expect(screen.getByTestId('posture-vuln-not-scanned').textContent).toBe(reason)
    fireEvent.click(screen.getByTestId('posture-vuln-view-images'))
    await waitFor(() => expect(h.search().get('view')).toBe('images'))
    await waitFor(() => expect(screen.getByTestId('posture-vuln-images-empty').textContent).toBe(`Not known: ${reason}`))
  })

  it('with no workload scanned and a scanner that reports, the reason says no report yet', async () => {
    rows = [REPORT]
    summary = { criticalOverdue: 0, highOverdue: 0, fixable: 0, notScanned: 1 }
    renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(tileReason('vuln-fixable')).toBe('No workload of this scope has a report of the scanner yet.'))
  })

  it('the Images and Vulnerabilities views render every column; a missing fixed version reads none and a missing date not known', async () => {
    const h = renderHub('/posture/security/vulnerabilities?view=images')
    await waitFor(() => expect(cells('posture-vuln-images', ['image', 'digest', 'workloads', 'critical', 'high', 'fixable', 'overdue'])).toEqual([['harbor.local/acme/web:1.2', 'sha256:0123456789ab', '1', '2', '1', '2', '1']]))
    expect(screen.getByTestId('posture-vuln-images-note').textContent).toBe('The vulnerability route lists no vulnerabilities by image: open a workload to read the vulnerabilities of its images.')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/vulnerabilities?view=images&limit=500')
    fireEvent.click(screen.getByTestId('posture-vuln-view-vulnerabilities'))
    await waitFor(() => expect(h.search().get('view')).toBe('vulnerabilities'))
    const vc = ['id', 'severity', 'title', 'workloads', 'images', 'overdue', 'fixedVersion', 'published']
    await waitFor(() => expect(cells('posture-vuln-list', vc)).toEqual([
      ['CVE-2026-0001', 'critical', 'openssl overflow', '1', '1', '1', '3.0.9', '2026-10-01T00:00:00Z'],
      ['CVE-2026-0002', 'critical', '—', '1', '1', '0', 'none', 'not known'],
    ]))
  })

  it('a scanned workload opens its images and their vulnerabilities, read at the scope of the workload; the address restores the drawer', async () => {
    const h = renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(cells('posture-vuln-workloads', COLS)).toHaveLength(3))
    fireEvent.click(screen.getAllByTestId('posture-vuln-workloads-row')[0])
    await waitFor(() => expect(h.search().get('open')).toBe('c1/acme/Deployment/web'))
    const text = (id: string) => screen.getAllByTestId(id).map((r) => Array.from(r.children).map((c) => c.textContent).join(' | '))
    await waitFor(() => expect(text('posture-vuln-drawer-image')).toEqual(['harbor.local/acme/web:1.2 | 2 | 1 | 2 | 1']))
    await waitFor(() => expect(text('posture-vuln-drawer-vuln')).toEqual(['CVE-2026-0001 | critical | 3.0.9 | 2026-10-01T00:00:00Z | yes', 'CVE-2026-0002 | critical | none | not known | no']))
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/vulnerabilities?scope=workload&scopeId=c1%2Facme%2FDeployment%2Fweb&view=images&limit=500')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/vulnerabilities?scope=workload&scopeId=c1%2Facme%2FDeployment%2Fweb&view=vulnerabilities&limit=500')
    const address = h.router.state.location.href
    cleanup()
    renderHub(address)
    await waitFor(() => expect(text('posture-vuln-drawer-image')).toEqual(['harbor.local/acme/web:1.2 | 2 | 1 | 2 | 1']))
  })

  it('a workload not scanned opens the sentence and reads no view of its own', async () => {
    renderHub('/posture/security/vulnerabilities?open=c1%2Facme%2FCronJob%2Freport')
    await waitFor(() => expect(screen.getByTestId('posture-vuln-drawer-not-scanned').textContent).toBe('Not scanned: no report of the scanner names this workload, so it has no vulnerability count.'))
    expect(asked.filter((a) => a.includes('scope=workload'))).toEqual([])
  })

  it('a read that fails shows its sentence in place of the table, in every tile and in the drawer of the address', async () => {
    vulnAnswer = { status: 503, body: { error: 'model-not-loaded', detail: 'model not loaded' } }
    renderHub('/posture/security/vulnerabilities?open=c1%2Facme%2FDeployment%2Fweb')
    const sentence = 'The route answered HTTP 503 model-not-loaded: model not loaded.'
    await waitFor(() => expect(screen.getByTestId('posture-error').textContent).toBe(sentence))
    expect([tile('vuln-critical-overdue'), tile('vuln-fixable'), tile('vuln-not-scanned')]).toEqual(['n/a', 'n/a', 'n/a'])
    expect(tileReason('vuln-not-scanned')).toBe(sentence)
    expect(screen.getByTestId('posture-vuln-gone').textContent).toBe(sentence)
  })

  it('while the route has not answered the tiles read … and the table says it is reading', async () => {
    vulnAnswer = 'pending'
    renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(screen.getByTestId('posture-vuln-workloads-empty').textContent).toBe('Reading the workloads…'))
    expect([tile('vuln-critical-overdue'), tile('vuln-not-scanned')]).toEqual(['…', '…'])
  })

  it('the cluster the route reads that is not known shows the sentence of route R1', async () => {
    serve(routes({ '/compliance/posture': { status: 503, body: { error: 'not-wired', detail: 'the compliance aggregator is not wired' } } }))
    renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(screen.getAllByTestId('posture-error').map((e) => e.textContent)).toContain('The cluster the vulnerability route reads is not known: The route answered HTTP 503 not-wired: the compliance aggregator is not wired.'))
  })

  it('is reached from the tab bar', async () => {
    const h = renderHub('/posture')
    fireEvent.click(await screen.findByTestId('posture-tab-vulnerabilities'))
    await waitFor(() => expect(h.path()).toBe('/posture/security/vulnerabilities'))
    expect(screen.getByTestId('posture-tab-vulnerabilities').textContent).toBe('Security › Vulnerabilities')
  })
})

describe('posture hub — Security › Vulnerabilities, pushed', () => {
  let undo: () => void
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    undo = FakeEventSource.install()
  })
  afterEach(() => {
    resetLiveStreams()
    undo()
    vi.useRealTimers()
  })
  const advance = async (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)))

  it('a change frame of the Sovereign reads route R12 again; time alone with the stream open does not', async () => {
    renderHub('/posture/security/vulnerabilities')
    await waitFor(() => expect(cells('posture-vuln-workloads', COLS)).toHaveLength(3))
    await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes('/sovereigns/d1/compliance/stream'))).toHaveLength(1))
    const es = FakeEventSource.live().find((e) => e.url.includes('/sovereigns/d1/compliance/stream')) as FakeEventSource
    act(() => es.open())
    await advance(1000)
    const settled = reads
    await advance(180_000)
    expect(reads).toBe(settled)
    rows = [WEB, DB]
    act(() => es.emit('change', { seq: 9, cluster: 'c1', scopes: [{ scope: 'sovereign', id: '' }], kinds: ['vulnerability'] }))
    await waitFor(() => expect(cells('posture-vuln-workloads', COLS)).toEqual([ROWS.web, ROWS.db]))
    expect(reads).toBeGreaterThan(settled)
  })
})
