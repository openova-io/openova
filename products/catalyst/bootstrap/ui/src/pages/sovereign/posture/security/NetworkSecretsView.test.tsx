/**
 * NetworkSecretsView.test.tsx — the screen Security › Network and secrets
 * (CMP-093), on routes R2 and R3 as the API answers them, checked by the
 * rendered text: the checks of the axes zero-trust and secrets, the tile that
 * filters them, the secrets found in images by workload with what the route
 * does not serve, 0 from a measured check and n/a from one not measured, and
 * a read that fails.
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
const check = (id: string, title: string, axis: string, severity: string, c: ReturnType<typeof counts>) => ({
  id, title, axis, source: 'kyverno', severity, weight: 4, mandatory: false, mode: 'audit', ownerSide: 'organization', remediation: `fix ${id}`, counts: c, passRate: null, speaksFor: null,
})

const CHECKS = [
  check('networkpolicy-present', 'Network policy present', 'zero-trust', 'medium', counts(1, 2)),
  check('cilium-l7-mtls', 'Mutual TLS', 'zero-trust', 'high', counts(3, 0)),
  check('secret-not-in-env', 'No secret in the environment', 'secrets', 'high', counts(4, 0)),
  check('exposed-secret-none', 'No secret in an image', 'secrets', 'critical', counts(2, 1)),
  check('config-audit-high', 'No high misconfiguration', 'hardening', 'high', counts(5, 3)),
]

const FOUND = [{
  check: 'exposed-secret-none', result: 'fail', reportedResult: 'fail', subject: { cluster: 'c1', namespace: 'acme', kind: 'Deployment', name: 'web' }, organization: 'acme', application: 'web',
  message: '2 secrets found in the images of Deployment web, by the rules aws-access-key-id,github-pat', evidence: null, remediation: '', ownerSide: 'organization', observedAt: '2026-12-05T08:00:00Z',
}]

let checksAnswer: Answer
let foundAnswer: Answer
let asked: string[]
const routes = (): Routes => ({ ...HUB_ROUTES, '/compliance/checks': () => checksAnswer, '/compliance/findings': () => foundAnswer })

beforeEach(() => {
  checksAnswer = { status: 200, body: { items: CHECKS } }
  foundAnswer = { status: 200, body: { items: FOUND, nextCursor: '' } }
  asked = serve(routes())
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

const COLS = ['check', 'severity', 'fail', 'pass', 'notMeasured', 'mode', 'regions']
const ROWS = {
  np: ['Network policy present', 'medium', '2', '1', '0', 'audit', 'every region in view'],
  mtls: ['Mutual TLS', 'high', '0', '3', '0', 'audit', 'every region in view'],
  env: ['No secret in the environment', 'high', '0', '4', '0', 'audit', 'every region in view'],
  img: ['No secret in an image', 'critical', '1', '2', '0', 'audit', 'every region in view'],
}

describe('posture hub — Security › Network and secrets', () => {
  it('lists the checks of the axes zero-trust and secrets with every column, and counts the tiles', async () => {
    renderHub('/posture/security/network-secrets')
    await waitFor(() => expect(cells('posture-ns-checks', COLS)).toEqual([ROWS.np, ROWS.mtls, ROWS.env, ROWS.img]))
    expect([tile('ns-checks-failing'), tile('ns-secrets')]).toEqual(['2', '1'])
    expect(screen.getByTestId('posture-question').textContent).toBe('Is traffic limited, and are secrets kept out of images and manifests?')
  })

  it('the tile Checks failing keeps the failing checks; a second click clears it', async () => {
    const h = renderHub('/posture/security/network-secrets')
    await waitFor(() => expect(cells('posture-ns-checks', COLS)).toHaveLength(4))
    fireEvent.click(screen.getByTestId('posture-tile-ns-checks-failing'))
    await waitFor(() => expect(h.search().get('tile')).toBe('checks-failing'))
    expect(cells('posture-ns-checks', COLS)).toEqual([ROWS.np, ROWS.img])
    fireEvent.click(screen.getByTestId('posture-tile-ns-checks-failing'))
    await waitFor(() => expect(h.search().get('tile')).toBeNull())
    expect(cells('posture-ns-checks', COLS)).toHaveLength(4)
  })

  it('a check opens its failing workloads', async () => {
    const h = renderHub('/posture/security/network-secrets')
    await waitFor(() => expect(cells('posture-ns-checks', COLS)).toHaveLength(4))
    fireEvent.click(screen.getAllByTestId('posture-ns-checks-row')[3])
    await waitFor(() => expect(h.search().get('open')).toBe('exposed-secret-none'))
    await waitFor(() => expect(screen.getAllByTestId('posture-check-failing-row').map((r) => Array.from(r.children).map((c) => c.textContent).join(' | '))).toEqual(['Deployment acme/web | c1 | 2 secrets found in the images of Deployment web, by the rules aws-access-key-id,github-pat | 2026-12-05T08:00:00Z']))
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/findings?check=exposed-secret-none&result=fail&limit=500')
  })

  it('Found in images lists each workload with the rules that found a secret, and says the image and the path are not served', async () => {
    renderHub('/posture/security/network-secrets?view=found')
    const rows = () => screen.getAllByTestId('posture-ns-secret-row').map((r) => Array.from(r.children).map((c) => c.textContent).join(' | '))
    await waitFor(() => expect(rows()).toEqual(['Deployment acme/web | c1 | 2 secrets found in the images of Deployment web, by the rules aws-access-key-id,github-pat | 2026-12-05T08:00:00Z']))
    expect(screen.getByTestId('posture-ns-found').textContent).toContain('The route names the rules that found a secret in the images of a workload; it serves no image and no file path of a secret.')
  })

  it('a secret check measured with nothing found reads 0 and the view says none', async () => {
    checksAnswer = { status: 200, body: { items: CHECKS.map((c) => (c.id === 'exposed-secret-none' ? { ...c, counts: counts(3, 0) } : c)) } }
    foundAnswer = { status: 200, body: { items: [], nextCursor: '' } }
    renderHub('/posture/security/network-secrets?view=found')
    await waitFor(() => expect(screen.getByTestId('posture-ns-found-none').textContent).toBe('No secret was found in the images of the workloads of this scope.'))
    expect(tile('ns-secrets')).toBe('0')
  })

  it('a secret check not measured reads n/a and not known, and reads no finding', async () => {
    checksAnswer = { status: 200, body: { items: CHECKS.map((c) => (c.id === 'exposed-secret-none' ? { ...c, counts: counts(0, 0, 5) } : c)) } }
    renderHub('/posture/security/network-secrets?view=found')
    const reason = 'No result of No secret in an image is measured in this scope: 5 not measured.'
    await waitFor(() => expect(screen.getByTestId('posture-ns-found-unknown').textContent).toBe(`Not known: ${reason}`))
    expect([tile('ns-secrets'), tileReason('ns-secrets')]).toEqual(['n/a', reason])
    expect(asked.filter((a) => a.includes('/findings'))).toEqual([])
  })

  it('no check of the axes measured reads n/a in Checks failing, never 0', async () => {
    checksAnswer = { status: 200, body: { items: CHECKS.map((c) => ({ ...c, counts: counts(0, 0, 2) })) } }
    renderHub('/posture/security/network-secrets')
    await waitFor(() => expect(tileReason('ns-checks-failing')).toBe('No result of a check of these axes is measured in this scope.'))
    expect(tile('ns-checks-failing')).toBe('n/a')
  })

  it('a read of R2 that fails shows its sentence in place of the table, in both tiles and in the drawer of the address; while it reads, the drawer says so', async () => {
    checksAnswer = { status: 500, body: { error: 'internal', detail: 'boom' } }
    renderHub('/posture/security/network-secrets?open=exposed-secret-none')
    const sentence = 'The route answered HTTP 500 internal: boom.'
    await waitFor(() => expect(screen.getByTestId('posture-error').textContent).toBe(sentence))
    expect([tileReason('ns-checks-failing'), tileReason('ns-secrets')]).toEqual([sentence, sentence])
    expect(screen.getByTestId('posture-check-gone').textContent).toBe(sentence)
    cleanup()
    checksAnswer = 'pending'
    renderHub('/posture/security/network-secrets?open=exposed-secret-none')
    await waitFor(() => expect(screen.getByTestId('posture-check-gone').textContent).toBe('Reading the checks…'))
  })

  it('a read of R3 that fails shows its sentence in the view', async () => {
    foundAnswer = { status: 500, body: { error: 'internal', detail: 'no findings' } }
    renderHub('/posture/security/network-secrets?view=found')
    await waitFor(() => expect(screen.getByTestId('posture-error').textContent).toBe('The route answered HTTP 500 internal: no findings.'))
  })

  it('is reached from the tab bar', async () => {
    const h = renderHub('/posture')
    fireEvent.click(await screen.findByTestId('posture-tab-network-secrets'))
    await waitFor(() => expect(h.path()).toBe('/posture/security/network-secrets'))
  })
})
