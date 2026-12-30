/**
 * HardeningView.test.tsx — the screen Security › Hardening (CMP-093), on
 * routes R2, R3 and R15 as the API answers them, every column and tile
 * checked by its rendered text: a count, 0 from a check that was measured,
 * n/a with the reason for one that was not, for the pod-security level no
 * route reads and for a benchmark without a report; a check that opens its
 * failing workloads; the roles; the benchmark of the cluster the route reads
 * with every other region not known; and a read that fails.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from '../PostureLayout'
import { POSTURE, SUBJECTS } from '../fixture'
import type { PostureTab } from '../state'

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

const counts = (pass: number, fail: number, notMeasured = 0) => ({ pass, fail, warn: 0, na: 0, waived: 0, exempt: 0, notMeasured })
const check = (id: string, title: string, axis: string, source: string, severity: string, c: ReturnType<typeof counts>, extra: object = {}) => ({
  id, title, axis, source, severity, weight: 4, mandatory: false, mode: 'audit', ownerSide: 'organization', remediation: `fix ${id}`, counts: c, passRate: null, speaksFor: null, ...extra,
})

const CHECKS = [
  check('config-audit-critical', 'No critical misconfiguration', 'hardening', 'trivy-configaudit', 'critical', counts(3, 2)),
  check('config-audit-high', 'No high misconfiguration', 'hardening', 'trivy-configaudit', 'high', counts(5, 0), {
    speaksFor: { regions: 1, of: 2, notHeld: [{ cluster: 'c2', state: 'not-known', reason: 'its model has no check config-audit-high' }] },
  }),
  check('runasnonroot-readonlyrootfs', 'Run as non-root', 'hardening', 'kyverno', 'medium', counts(0, 0, 4), { mode: null, modeReason: 'only the engine of c1 is read' }),
  check('rbac-no-critical', 'No risky role', 'hardening', 'trivy-rbac', 'high', counts(2, 1)),
  check('networkpolicy-present', 'Network policy', 'zero-trust', 'kyverno', 'medium', counts(1, 1)),
]

const ref = (kind: string, name: string) => ({ cluster: 'c1', namespace: 'acme', kind, name })
const failing = (c: string, kind: string, name: string, message: string) => ({
  check: c, result: 'fail', reportedResult: 'fail', subject: ref(kind, name), organization: 'acme', application: '', message,
  evidence: null, remediation: `fix ${c}`, ownerSide: 'organization', observedAt: '2026-12-05T09:00:00Z',
})
const FINDINGS: Record<string, unknown[]> = {
  'config-audit-critical': [failing('config-audit-critical', 'Deployment', 'web', '1 checks failed: KSV017'), failing('config-audit-critical', 'Deployment', 'api', '2 checks failed: KSV017,KSV009')],
  'rbac-no-critical': [failing('rbac-no-critical', 'Role', 'admin-all', '1 checks failed: KSV041')],
}

const FRAMEWORKS = {
  items: [
    { id: 'cis-kubernetes', title: 'CIS Kubernetes', type: 'native', draft: false, score: 75, coverage: 100, controls: { pass: 3, fail: 1, notMeasured: 0 }, notAssessed: 2 },
    { id: 'pod-security-standards', title: 'Pod Security Standards', type: 'native', draft: false, score: null, coverage: null, controls: { pass: 0, fail: 0, notMeasured: 0 }, notAssessed: 0, reason: 'The scanner has written no benchmark report k8s-pss-restricted-0.1 in this cluster' },
    { id: 'iso-27001-2022', title: 'ISO 27001', type: 'mapped', draft: false, score: 50, coverage: 50, controls: { pass: 1, fail: 1, notMeasured: 2 }, notAssessed: 0 },
  ],
}
const control = (id: string, title: string, status: string) => ({ id, title, status, checks: [] })
const ONE: Record<string, unknown> = {
  'cis-kubernetes': { framework: FRAMEWORKS.items[0], controls: [control('1.1.1', 'API server pod file', 'pass'), control('5.1.1', 'Cluster admin role', 'fail')] },
  'pod-security-standards': { framework: FRAMEWORKS.items[1], controls: [] },
}

let checksAnswer: Answer
let asked: string[]
function routes(extra: Routes = {}): Routes {
  return {
    ...HUB_ROUTES,
    '/compliance/checks': () => checksAnswer,
    '/compliance/findings': (u) => ({ status: 200, body: { items: FINDINGS[u.searchParams.get('check') ?? ''] ?? [], nextCursor: '' } }),
    '/compliance/frameworks': { status: 200, body: FRAMEWORKS },
    '/compliance/frameworks/cis-kubernetes': { status: 200, body: ONE['cis-kubernetes'] },
    '/compliance/frameworks/pod-security-standards': { status: 200, body: ONE['pod-security-standards'] },
    ...extra,
  }
}

beforeEach(() => {
  checksAnswer = { status: 200, body: { items: CHECKS, regions: [{ cluster: 'c1', state: 'delivered', reason: '' }] } }
  asked = serve(routes())
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

const COLS = ['check', 'severity', 'fail', 'pass', 'notMeasured', 'mode', 'regions']

describe('posture hub — Security › Hardening', () => {
  it('renders the tiles and every column of the Misconfigurations view: 0 from a measured check, n/a from one not measured', async () => {
    renderHub('/posture/security/hardening')
    await waitFor(() => expect(cells('posture-hard-checks', COLS)).toEqual([
      ['No critical misconfiguration', 'critical', '2', '3', '0', 'audit', 'every region in view'],
      ['No high misconfiguration', 'high', '0', '5', '0', 'audit', '1 of 2 regions; not known: c2 (its model has no check config-audit-high)'],
      ['Run as non-root', 'medium', 'n/a', 'n/a', '4', 'n/a', 'every region in view'],
    ]))
    await waitFor(() => expect(tile('hard-benchmark')).toBe('1'))
    expect([tile('hard-critical'), tile('hard-namespaces'), tile('hard-roles')]).toEqual(['2', 'n/a', '1'])
    expect(tileReason('hard-namespaces')).toBe('No route of the API reads the pod-security level of a namespace, so the namespaces without an enforced level are not counted.')
    expect(screen.getByTestId('posture-tile-hard-benchmark').textContent).toContain('not known: Pod Security Standards: The scanner has written no benchmark report k8s-pss-restricted-0.1 in this cluster')
    expect(screen.getByTestId('posture-question').textContent).toBe('Can a compromised container escape, and are guardrails on?')
  })

  it('a check opens its failing workloads from route R3; a check not measured opens the sentence and reads nothing', async () => {
    const h = renderHub('/posture/security/hardening')
    await waitFor(() => expect(cells('posture-hard-checks', COLS)).toHaveLength(3))
    fireEvent.click(screen.getAllByTestId('posture-hard-checks-row')[0])
    await waitFor(() => expect(h.search().get('open')).toBe('config-audit-critical'))
    const rows = () => screen.getAllByTestId('posture-check-failing-row').map((r) => Array.from(r.children).map((c) => c.textContent).join(' | '))
    await waitFor(() => expect(rows()).toEqual(['Deployment acme/web | c1 | 1 checks failed: KSV017 | 2026-12-05T09:00:00Z', 'Deployment acme/api | c1 | 2 checks failed: KSV017,KSV009 | 2026-12-05T09:00:00Z']))
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/findings?check=config-audit-critical&result=fail&limit=500')
    fireEvent.click(screen.getByTestId('posture-drawer-close'))
    fireEvent.click(screen.getAllByTestId('posture-hard-checks-row')[1])
    await waitFor(() => expect(screen.getByTestId('posture-check-none').textContent).toBe('No workload of this scope fails this check.'))
    fireEvent.click(screen.getByTestId('posture-drawer-close'))
    fireEvent.click(screen.getAllByTestId('posture-hard-checks-row')[2])
    await waitFor(() => expect(screen.getByTestId('posture-check-not-measured').textContent).toBe('Not known: no result of this check is measured in this scope: 4 not measured.'))
    expect(asked.filter((a) => a.includes('check=runasnonroot'))).toEqual([])
  })

  it('the Roles view lists the failing roles; the Namespaces view says no route reads the level', async () => {
    const h = renderHub('/posture/security/hardening')
    fireEvent.click(await screen.findByTestId('posture-hard-view-roles'))
    await waitFor(() => expect(h.search().get('view')).toBe('roles'))
    const rows = () => screen.getAllByTestId('posture-hard-role-row').map((r) => Array.from(r.children).map((c) => c.textContent).join(' | '))
    await waitFor(() => expect(rows()).toEqual(['Role acme/admin-all | c1 | 1 checks failed: KSV041 | 2026-12-05T09:00:00Z']))
    fireEvent.click(screen.getByTestId('posture-hard-view-namespaces'))
    await waitFor(() => expect(screen.getByTestId('posture-hard-namespaces').textContent).toBe('Not known: No route of the API reads the pod-security level of a namespace, so the namespaces without an enforced level are not counted.'))
  })

  it('a role check that is measured with no failing role reads 0 and the Roles view says none', async () => {
    checksAnswer = { status: 200, body: { items: CHECKS.map((c) => (c.id === 'rbac-no-critical' ? { ...c, counts: counts(3, 0) } : c)) } }
    serve(routes({ '/compliance/findings': { status: 200, body: { items: [], nextCursor: '' } } }))
    renderHub('/posture/security/hardening?view=roles')
    await waitFor(() => expect(screen.getByTestId('posture-hard-roles-none').textContent).toBe('No role of this scope fails its assessment.'))
    expect(tile('hard-roles')).toBe('0')
  })

  it('a role check not measured reads n/a in the tile and not known in the Roles view', async () => {
    checksAnswer = { status: 200, body: { items: CHECKS.map((c) => (c.id === 'rbac-no-critical' ? { ...c, counts: counts(0, 0, 6) } : c)) } }
    renderHub('/posture/security/hardening?view=roles')
    const reason = 'No result of No risky role is measured in this scope: 6 not measured.'
    await waitFor(() => expect(screen.getByTestId('posture-hard-roles-unknown').textContent).toBe(`Not known: ${reason}`))
    expect([tile('hard-roles'), tileReason('hard-roles')]).toEqual(['n/a', reason])
  })

  it('a model without the check reads n/a with that reason', async () => {
    checksAnswer = { status: 200, body: { items: CHECKS.filter((c) => c.id !== 'config-audit-critical') } }
    renderHub('/posture/security/hardening')
    await waitFor(() => expect(tileReason('hard-critical')).toBe('The compliance model has no check config-audit-critical.'))
    expect(tile('hard-critical')).toBe('n/a')
  })

  it('the Benchmark view lists the controls of the cluster the route reads, a benchmark without a report not known, and every other region not known', async () => {
    renderHub('/posture/security/hardening?view=benchmark')
    await waitFor(() => expect(screen.getAllByTestId('posture-hard-control').map((r) => Array.from(r.children).map((c) => c.textContent).join(' | '))).toEqual(['1.1.1 | API server pod file | pass', '5.1.1 | Cluster admin role | fail']))
    expect(screen.getByTestId('posture-hard-benchmark-cluster').textContent).toBe('Controls of the cluster c1: the benchmark route reads that cluster only.')
    expect(screen.getByTestId('posture-hard-other-region').textContent).toBe('c2: not known — the benchmark route reads the cluster c1 only.')
    expect(screen.getByTestId('posture-hard-framework-unknown').textContent).toBe('Not known: The scanner has written no benchmark report k8s-pss-restricted-0.1 in this cluster.')
    expect(asked.filter((a) => a.includes('/frameworks/iso'))).toEqual([])
  })

  it('a region filter of another cluster reads no benchmark: the tile and the view say not known', async () => {
    renderHub('/posture/security/hardening?view=benchmark&region=c2')
    const sentence = 'Not known for c2: the benchmark route reads the cluster c1 only.'
    await waitFor(() => expect(screen.getByTestId('posture-hard-benchmark-unknown').textContent).toBe(`Not known: ${sentence}`))
    expect([tile('hard-benchmark'), tileReason('hard-benchmark')]).toEqual(['n/a', sentence])
    expect(asked.filter((a) => a.includes('/frameworks'))).toEqual([])
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/checks?region=c2')
  })

  it('a narrowed scope reads no benchmark: benchmarks are judged for a whole cluster', async () => {
    renderHub('/posture/security/hardening?org=acme')
    await waitFor(() => expect(tileReason('hard-benchmark')).toBe('Benchmark controls are judged for a whole cluster: clear the narrowing filters to read them.'))
    expect(asked.filter((a) => a.includes('/frameworks'))).toEqual([])
  })

  it('a read of R2 that fails shows its sentence in place of the table, in the tiles of the checks and in the drawer of the address', async () => {
    checksAnswer = { status: 503, body: { error: 'model-not-loaded', detail: 'model not loaded' } }
    renderHub('/posture/security/hardening?open=config-audit-critical')
    const sentence = 'The route answered HTTP 503 model-not-loaded: model not loaded.'
    await waitFor(() => expect(screen.getByTestId('posture-error').textContent).toBe(sentence))
    expect([tile('hard-critical'), tile('hard-roles')]).toEqual(['n/a', 'n/a'])
    expect(tileReason('hard-critical')).toBe(sentence)
    expect(screen.getByTestId('posture-check-gone').textContent).toBe(sentence)
  })

  it('a benchmark route that fails shows its sentence in the tile', async () => {
    serve(routes({ '/compliance/frameworks': { status: 500, body: { error: 'internal', detail: 'boom' } } }))
    renderHub('/posture/security/hardening')
    await waitFor(() => expect(tileReason('hard-benchmark')).toBe('The route answered HTTP 500 internal: boom.'))
  })

  it('is reached from the tab bar', async () => {
    const h = renderHub('/posture')
    fireEvent.click(await screen.findByTestId('posture-tab-hardening'))
    await waitFor(() => expect(h.path()).toBe('/posture/security/hardening'))
  })
})
