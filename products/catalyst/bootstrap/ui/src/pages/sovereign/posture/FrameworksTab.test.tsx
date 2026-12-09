/**
 * FrameworksTab.test.tsx — screen S9, Frameworks (CMP-123), on route R15 as
 * the API answers it, with the server's rules in the fake: a draft only to a
 * session that asks with drafts=true, and drafts=true from any session but a
 * sovereign-admin's refused; a benchmark framework at the scope of the
 * Sovereign only. Every tile, line and cell is checked by its rendered text
 * for a value, none, not known, a read in flight and a read that fails; the
 * title opens a framework, a control opens its checks and the workloads that
 * fail or warn on each (route R3), and a not-measured control shows n/a and
 * no green mark.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { POSTURE, SUBJECTS } from './fixture'
import type { PostureTab } from './state'

// The helpers below repeat those of the other screens' test files: a module under src/pages that only tests
// import is an orphan to src/pages/orphaned-page-components.test.ts.
type Answer = { status: number; body?: unknown; raw?: string } | 'pending'
type Routes = Record<string, Answer | ((u: URL) => Answer)>

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
/** The console scope of the session: the Sovereign's hub unless a test puts the hub of an Organization (CMP-141) in place. */
const consoleScope = vi.hoisted(() => ({ orgScoped: false }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: consoleScope.orgScoped, org: consoleScope.orgScoped ? 'acme' : null, loading: false }) }))

/** The two sessions of /whoami as the API answers them: an Organization user's (the API forces its tier) and a sovereign-admin's. */
const ORG_USER: Answer = { status: 200, body: { email: 'olga@acme.test', tier: 'org-admin', orgScoped: true } }
const ADMIN: Answer = { status: 200, body: { email: 'sam@sovereign.test', tier: 'admin' } }

const fw = (id: string, title: string, type: string, draft: boolean, score: number | null, coverage: number | null, pass: number, fail: number, notMeasured: number, notAssessed: number, reason?: string) => ({
  id, title, type, draft, score, coverage, controls: { pass, fail, notMeasured }, notAssessed, ...(reason ? { reason } : {}),
})
const NO_REPORT = 'The scanner has written no benchmark report k8s-pss-restricted-0.1 in this cluster'

/** The frameworks of the model in its order: a mapped one, a mapped draft, a mapped one that lists no control, a benchmark judged and one with no report. */
const MODEL = [
  fw('iso-27001-2022', 'ISO/IEC 27001:2022', 'mapped', false, 50, 66, 1, 1, 1, 90),
  fw('nist-csf-2', 'NIST CSF 2.0', 'mapped', true, 100, 100, 1, 0, 0, 105),
  fw('soc2', 'SOC 2', 'mapped', false, null, null, 0, 0, 0, 61),
  fw('cis-kubernetes', 'CIS Kubernetes', 'native', false, 75, 100, 3, 1, 0, 0),
  fw('pss', 'Pod Security Standards', 'native', false, null, null, 0, 0, 0, 0, NO_REPORT),
]
const chk = (id: string, fail: number, pass: number, notMeasured: number) => ({ id, fail, pass, notMeasured })
const CONTROLS: Record<string, unknown[]> = {
  'iso-27001-2022': [
    { id: 'A.5.1', title: 'Policies for information security', status: 'pass', checks: [chk('probes', 0, 3, 0)] },
    { id: 'A.8.8', title: 'Management of technical vulnerabilities', status: 'fail', checks: [chk('vuln-critical-within-deadline', 2, 1, 0), chk('probes', 0, 3, 0)] },
    { id: 'A.8.20', title: 'Networks security', status: 'not-measured', checks: [chk('networkpolicy-present', 0, 0, 4)] },
  ],
  'nist-csf-2': [{ id: 'PR.PS-01', title: 'Configuration management', status: 'pass', checks: [chk('probes', 0, 3, 0)] }],
  soc2: [],
  'cis-kubernetes': [
    { id: '1.1.1', title: 'API server pod file', status: 'pass', checks: [] },
    { id: '5.1.1', title: 'Cluster admin role', status: 'fail', checks: [] },
  ],
  pss: [],
}

const finding = (result: string, name: string, message: string) => ({
  check: 'vuln-critical-within-deadline', result, reportedResult: result, subject: { cluster: 'c1', namespace: 'acme', kind: 'Deployment', name }, organization: 'acme', application: '', message,
  evidence: null, remediation: '', ownerSide: 'organization', observedAt: '2026-12-05T09:00:00Z',
})
const FINDINGS: Record<string, unknown[]> = {
  fail: [finding('fail', 'web', 'CVE-2026-0001 is 12 days past its deadline')],
  warn: [finding('warn', 'api', 'CVE-2026-0002 is due in 2 days')],
}

let session: Answer
let asked: string[]

/** Route R15 with the server's rules: drafts=true only from a sovereign-admin, a draft only when asked for, a benchmark at the scope of the Sovereign only. */
function r15(u: URL, fid?: string): Answer {
  const drafts = u.searchParams.get('drafts') === 'true'
  if (drafts && session !== ADMIN) return { status: 403, body: { error: 'forbidden', detail: 'draft frameworks are shown to a sovereign-admin only' } }
  const sovereign = !u.searchParams.get('scope')
  const shown = MODEL.filter((f) => !f.draft || drafts)
  if (fid === undefined) return { status: 200, body: { items: shown.filter((f) => f.type !== 'native' || sovereign) } }
  const f = shown.find((x) => x.id === fid)
  if (!f) return { status: 404, body: { error: 'framework-not-found', detail: `no framework of the model that the request may see has the id ${fid}` } }
  if (f.type === 'native' && !sovereign) return { status: 400, body: { error: 'invalid-parameter', detail: `scope: the native framework ${fid} is judged at the scope sovereign only` } }
  return { status: 200, body: { framework: f, controls: CONTROLS[f.id] } }
}

function routes(extra: Routes = {}): Routes {
  return {
    '/api/v1/whoami': () => session,
    '/compliance/posture': { status: 200, body: { ...POSTURE, regions: [{ cluster: 'c1', state: 'delivered', reason: '' }, { cluster: 'c2', state: 'delivered', reason: '' }] } },
    '/compliance/subjects': { status: 200, body: { items: SUBJECTS, nextCursor: '' } },
    '/compliance/clusters': { status: 200, body: { items: [] } },
    '/compliance/frameworks': (u) => r15(u),
    '/compliance/frameworks/*': (u) => r15(u, decodeURIComponent(u.pathname.split('/').pop() ?? '')),
    '/compliance/findings': (u) => ({ status: 200, body: { items: FINDINGS[u.searchParams.get('result') ?? ''] ?? [], nextCursor: '' } }),
    ...extra,
  }
}

/** Puts a fetch in place that answers the paths of routes (after /api/v1/sovereigns/d1, or /api/v1/org on the hub of an Organization), records every URL asked for, and answers 404 with no body for any other. */
function serve(rs: Routes): string[] {
  const out: string[] = []
  vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    out.push(u.pathname + u.search)
    const key = u.pathname.replace(/^.*\/v1\/(?:sovereigns\/d1|org)(?=\/compliance\/)/, '')
    const r = rs[key] ?? (key.startsWith('/compliance/frameworks/') ? rs['/compliance/frameworks/*'] : undefined)
    const a = typeof r === 'function' ? r(u) : (r ?? { status: 404 })
    if (a === 'pending') return new Promise<Response>(() => {})
    const json = a.body !== undefined || a.raw !== undefined
    return new Response(a.raw ?? (a.body === undefined ? '404 page not found' : JSON.stringify(a.body)), {
      status: a.status,
      headers: { 'Content-Type': json ? 'application/json' : 'text/plain' },
    })
  })
  return out
}

const TABS: Array<[string, PostureTab]> = [
  ['/posture', 'overview'],
  ['/posture/frameworks', 'frameworks'],
  ['/posture/frameworks/$fid', 'frameworks'],
]

/** keep: the client keeps a read for the session of the test, as the console's does, so a view read before is shown at once. */
function renderHub(entry: string, keep = false) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const rs = TABS.map(([path, tab]) => createRoute({ getParentRoute: () => root, path, component: () => <PostureLayout tab={tab} /> }))
  const router = createRouter({ routeTree: root.addChildren(rs), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: keep ? Infinity : 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return { search: () => new URLSearchParams(router.state.location.searchStr), path: () => router.state.location.pathname, nav: (to: string) => router.history.push(to) }
}

const text = (id: string) => screen.getByTestId(id).textContent
const ids = () => screen.queryAllByTestId('posture-fw').map((c) => c.getAttribute('data-id'))
const card = (id: string) => screen.getAllByTestId('posture-fw').find((c) => c.getAttribute('data-id') === id) as HTMLElement

/** The rendered text of every figure of framework id in root (a card, or the page): each tile's value and reason, the score and its reason, the controls not assessed. */
function figures(id: string, root: HTMLElement = document.body) {
  const w = within(root)
  const tile = (k: string) => [w.getByTestId(`posture-tile-fw-${id}-${k}-value`).textContent, w.queryByTestId(`posture-tile-fw-${id}-${k}-reason`)?.textContent ?? '']
  return {
    pass: tile('pass'),
    fail: tile('fail'),
    notMeasured: tile('not-measured'),
    coverage: tile('coverage'),
    score: [w.getByTestId('posture-fw-score').firstChild?.textContent ?? '', w.queryByTestId('posture-fw-score-reason')?.textContent ?? ''],
    notAssessed: w.getByTestId('posture-fw-not-assessed').textContent,
  }
}

/** The text of every cell of the controls table, by column. */
const controlCells = () =>
  screen.queryAllByTestId('posture-fw-controls-row').map((row) => ['control', 'title', 'status', 'checks', 'failing'].map((c) => row.querySelector(`[data-col="${c}"]`)?.textContent ?? '<absent>'))

const rowOf = (key: string) => screen.getAllByTestId('posture-fw-controls-row').find((r) => r.getAttribute('data-key') === key) as HTMLElement

beforeEach(() => {
  consoleScope.orgScoped = false
  session = ORG_USER
  asked = serve(routes())
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

const LISTED_NONE = 'The framework lists no control that the platform assesses: its 61 controls are not assessed.'
const NO_REPORT_SENTENCE = `${NO_REPORT}.`

describe('posture hub — Frameworks (S9)', () => {
  it('an Organization session asks for no draft: every framework the route returns is listed with its figures as value, none or not known', async () => {
    renderHub('/posture/frameworks')
    await waitFor(() => expect(ids()).toEqual(['iso-27001-2022', 'soc2', 'cis-kubernetes', 'pss']))
    expect(text('posture-question')).toBe('How do we stand against a named framework, and what is the evidence?')
    expect(asked.filter((a) => a.includes('/frameworks'))).toEqual(['/api/v1/sovereigns/d1/compliance/frameworks'])
    expect(screen.queryAllByTestId('posture-fw-draft')).toEqual([])
    // One row per framework, one column per element: the rendered text of the value and of its reason.
    expect(figures('iso-27001-2022', card('iso-27001-2022'))).toEqual({
      pass: ['1', ''], fail: ['1', ''], notMeasured: ['1', ''], coverage: ['66%', ''], score: ['50', ''], notAssessed: 'Controls not assessed by the platform: 90.',
    })
    expect(figures('soc2', card('soc2'))).toEqual({
      pass: ['none', LISTED_NONE], fail: ['none', LISTED_NONE], notMeasured: ['none', LISTED_NONE], coverage: ['n/a', LISTED_NONE], score: ['n/a', LISTED_NONE], notAssessed: 'Controls not assessed by the platform: 61.',
    })
    expect(figures('cis-kubernetes', card('cis-kubernetes'))).toEqual({
      pass: ['3', ''], fail: ['1', ''], notMeasured: ['0', ''], coverage: ['100%', ''], score: ['75', ''], notAssessed: 'Controls not assessed: none — the platform assesses every control of the framework.',
    })
    expect(figures('pss', card('pss'))).toEqual({
      pass: ['n/a', NO_REPORT_SENTENCE], fail: ['n/a', NO_REPORT_SENTENCE], notMeasured: ['n/a', NO_REPORT_SENTENCE], coverage: ['n/a', NO_REPORT_SENTENCE], score: ['n/a', NO_REPORT_SENTENCE], notAssessed: `Controls not assessed: not known — ${NO_REPORT_SENTENCE}`,
    })
    expect(within(card('cis-kubernetes')).getByText("Judged by the scanner's benchmark report of the cluster.")).toBeTruthy()
    expect(within(card('soc2')).getByText('Mapped to the checks of the compliance model.')).toBeTruthy()
    expect(text('posture-fw-cluster')).toBe('Frameworks judged on the cluster c1: the frameworks route reads that cluster only.')
    expect(screen.getAllByTestId('posture-fw-other-region').map((p) => p.textContent)).toEqual(['c2: not known — the frameworks route reads the cluster c1 only.'])
  })

  it("a sovereign-admin's session asks for the drafts, and the page marks the draft the server returns", async () => {
    session = ADMIN
    const h = renderHub('/posture/frameworks')
    await waitFor(() => expect(ids()).toEqual(['iso-27001-2022', 'nist-csf-2', 'soc2', 'cis-kubernetes', 'pss']))
    expect(asked.filter((a) => a.includes('/frameworks'))).toEqual(['/api/v1/sovereigns/d1/compliance/frameworks?drafts=true'])
    expect(within(card('nist-csf-2')).getByTestId('posture-fw-draft').textContent).toBe('Draft mapping, not reviewed')
    expect(screen.getAllByTestId('posture-fw-draft')).toHaveLength(1)
    fireEvent.click(within(card('nist-csf-2')).getByTestId('posture-fw-open'))
    await waitFor(() => expect(h.path()).toBe('/posture/frameworks/nist-csf-2'))
    await waitFor(() => expect(text('posture-fw-title')).toBe('NIST CSF 2.0Draft mapping, not reviewed'))
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/frameworks/nist-csf-2?drafts=true')
  })

  it('an Organization session that follows a link to a draft gets the answer of the server, not the draft', async () => {
    renderHub('/posture/frameworks/nist-csf-2')
    const sentence = 'The route answered HTTP 404 framework-not-found: no framework of the model that the request may see has the id nist-csf-2.'
    await waitFor(() => expect(text('posture-error')).toBe(sentence))
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/frameworks/nist-csf-2')
    expect(figures('nist-csf-2')).toEqual({ pass: ['n/a', sentence], fail: ['n/a', sentence], notMeasured: ['n/a', sentence], coverage: ['n/a', sentence], score: ['n/a', sentence], notAssessed: `Controls not assessed: n/a — ${sentence}` })
    expect(screen.queryByTestId('posture-fw-draft')).toBeNull()
    expect(screen.queryByTestId('posture-fw-controls')).toBeNull()
  })

  it('a session that is not read asks for no draft and says why', async () => {
    serve(routes({ '/api/v1/whoami': { status: 401, body: { error: 'unauthenticated' } } }))
    renderHub('/posture/frameworks')
    await waitFor(() => expect(ids()).toEqual(['iso-27001-2022', 'soc2', 'cis-kubernetes', 'pss']))
    expect(text('posture-fw-drafts-note')).toBe('Draft frameworks are not asked for: the session is not read — Your session has expired: sign in again.')
  })

  it('the title opens the framework: every cell of its controls, a not-measured control n/a with no green mark', async () => {
    const h = renderHub('/posture/frameworks')
    await waitFor(() => expect(ids()).toHaveLength(4))
    fireEvent.click(within(card('iso-27001-2022')).getByTestId('posture-fw-open'))
    await waitFor(() => expect(h.path()).toBe('/posture/frameworks/iso-27001-2022'))
    await waitFor(() => expect(controlCells()).toEqual([
      ['A.5.1', 'Policies for information security', '✓ pass', 'probes', 'probes: 0'],
      ['A.8.8', 'Management of technical vulnerabilities', '✗ fail', 'vuln-critical-within-deadline, probes', 'vuln-critical-within-deadline: 2, probes: 0'],
      ['A.8.20', 'Networks security', 'n/a', 'networkpolicy-present', 'networkpolicy-present: n/a'],
    ]))
    expect(rowOf('A.8.20').querySelector('[data-mark]')).toBeNull()
    expect(rowOf('A.5.1').querySelector('[data-mark="pass"]')).not.toBeNull()
    expect(text('posture-fw-title')).toBe('ISO/IEC 27001:2022')
    expect(figures('iso-27001-2022')).toEqual({ pass: ['1', ''], fail: ['1', ''], notMeasured: ['1', ''], coverage: ['66%', ''], score: ['50', ''], notAssessed: 'Controls not assessed by the platform: 90.' })
    expect(text('posture-fw-cluster')).toBe('Frameworks judged on the cluster c1: the frameworks route reads that cluster only.')
  })

  it('a control opens its checks and the workloads that fail or warn on each, read from R3 on the cluster the route reads', async () => {
    const h = renderHub('/posture/frameworks/iso-27001-2022')
    await waitFor(() => expect(controlCells()).toHaveLength(3))
    fireEvent.click(rowOf('A.8.8'))
    await waitFor(() => expect(h.search().get('open')).toBe('A.8.8'))
    const checks = () => screen.getAllByTestId('posture-fw-check')
    await waitFor(() => expect(checks().map((c) => c.getAttribute('data-id'))).toEqual(['vuln-critical-within-deadline', 'probes']))
    expect(text('posture-fw-drawer-status')).toBe('Status: ✗ fail')
    expect(checks().map((c) => within(c).getByTestId('posture-fw-check-counts').textContent)).toEqual(['2 fail or warn, 1 pass, 0 not measured.', '0 fail or warn, 3 pass, 0 not measured.'])
    const rows = (id: string) => screen.getAllByTestId(`${id}-row`).map((r) => Array.from(r.children).map((c) => c.textContent).join(' | '))
    await waitFor(() => expect(rows('posture-fw-fail')).toEqual(['Deployment acme/web | c1 | CVE-2026-0001 is 12 days past its deadline | 2026-12-05T09:00:00Z']))
    expect(rows('posture-fw-warn')).toEqual(['Deployment acme/api | c1 | CVE-2026-0002 is due in 2 days | 2026-12-05T09:00:00Z'])
    expect(within(checks()[1]).getByTestId('posture-fw-check-none').textContent).toBe('No workload of this scope fails or warns on probes.')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/findings?region=c1&check=vuln-critical-within-deadline&result=fail&limit=500')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/findings?region=c1&check=vuln-critical-within-deadline&result=warn&limit=500')
    expect(asked.filter((a) => a.includes('check=probes'))).toEqual([])
    fireEvent.click(screen.getByTestId('posture-drawer-close'))
    fireEvent.click(rowOf('A.8.20'))
    await waitFor(() => expect(text('posture-fw-check-counts')).toBe('Not known: no result of networkpolicy-present is measured in this scope: 4 not measured.'))
    expect(text('posture-fw-drawer-status')).toBe('Status: n/a')
    expect(screen.getByTestId('posture-drawer').querySelector('[data-mark]')).toBeNull()
    expect(asked.filter((a) => a.includes('check=networkpolicy-present'))).toEqual([])
  })

  it('a control of a benchmark names no check; a control the framework does not have says so', async () => {
    renderHub('/posture/frameworks/cis-kubernetes?open=5.1.1')
    await waitFor(() => expect(text('posture-fw-native')).toBe("The scanner's benchmark report of the cluster c1 judges this control: it names no check of the compliance model and no workload."))
    expect(text('posture-fw-drawer-status')).toBe('Status: ✗ fail')
    expect(controlCells()).toEqual([
      ['1.1.1', 'API server pod file', '✓ pass', 'none — the benchmark report judges it', 'n/a'],
      ['5.1.1', 'Cluster admin role', '✗ fail', 'none — the benchmark report judges it', 'n/a'],
    ])
    cleanup()
    renderHub('/posture/frameworks/iso-27001-2022?open=A.9.9')
    await waitFor(() => expect(text('posture-fw-drawer-none')).toBe('The framework iso-27001-2022 has no control A.9.9 in this scope.'))
  })

  it('a benchmark without a report: its controls are not known, never an empty table', async () => {
    renderHub('/posture/frameworks/pss')
    await waitFor(() => expect(text('posture-fw-controls-unknown')).toBe(`Not known: ${NO_REPORT_SENTENCE}`))
    expect(screen.queryByTestId('posture-fw-controls')).toBeNull()
    expect(figures('pss').pass).toEqual(['n/a', NO_REPORT_SENTENCE])
  })

  it('a framework that lists no control: the table says none', async () => {
    renderHub('/posture/frameworks/soc2')
    await waitFor(() => expect(text('posture-fw-controls-empty')).toBe('The framework lists no control that the platform assesses.'))
    expect(figures('soc2').fail).toEqual(['none', LISTED_NONE])
  })

  it('a check R3 names no workload for says so in the drawer, never a table without a row', async () => {
    serve(routes({ '/compliance/findings': { status: 200, body: { items: [], nextCursor: '' } } }))
    renderHub('/posture/frameworks/iso-27001-2022?open=A.8.8')
    const first = async () => (await screen.findAllByTestId('posture-fw-check'))[0]
    await waitFor(async () => expect(within(await first()).getByTestId('posture-fw-check-none').textContent).toBe('The findings route names no workload of this scope that fails or warns on vuln-critical-within-deadline.'))
    expect(screen.queryByTestId('posture-fw-fail')).toBeNull()
    expect(screen.queryByTestId('posture-fw-warn')).toBeNull()
  })

  it('a read of R3 that fails shows its sentence in the drawer', async () => {
    serve(routes({ '/compliance/findings': { status: 500, body: { error: 'internal', detail: 'boom' } } }))
    renderHub('/posture/frameworks/iso-27001-2022?open=A.8.8')
    await waitFor(() => expect(text('posture-fw-check-error')).toBe('The route answered HTTP 500 internal: boom.'))
  })

  it('while the route is read every figure shows … and the screen says it is reading', async () => {
    serve(routes({ '/compliance/frameworks': 'pending', '/compliance/frameworks/*': 'pending' }))
    renderHub('/posture/frameworks')
    await waitFor(() => expect(text('posture-fw-loading')).toBe('Reading the frameworks…'))
    cleanup()
    renderHub('/posture/frameworks/iso-27001-2022')
    await waitFor(() => expect(text('posture-fw-loading')).toBe('Reading the framework iso-27001-2022…'))
    expect(figures('iso-27001-2022')).toEqual({ pass: ['…', ''], fail: ['…', ''], notMeasured: ['…', ''], coverage: ['…', ''], score: ['…', ''], notAssessed: 'Controls not assessed: …' })
  })

  it('while the session is read the route is not asked: a list without the drafts is never shown first', async () => {
    asked = serve(routes({ '/api/v1/whoami': 'pending' }))
    renderHub('/posture/frameworks')
    await waitFor(() => expect(text('posture-fw-cluster')).toBe('Frameworks judged on the cluster c1: the frameworks route reads that cluster only.'))
    expect(text('posture-fw-loading')).toBe('Reading the frameworks…')
    expect(asked.filter((a) => a.includes('/frameworks'))).toEqual([])
    cleanup()
    renderHub('/posture/frameworks/iso-27001-2022')
    await waitFor(() => expect(text('posture-fw-cluster')).toBe('Frameworks judged on the cluster c1: the frameworks route reads that cluster only.'))
    expect(text('posture-fw-loading')).toBe('Reading the framework iso-27001-2022…')
    expect(asked.filter((a) => a.includes('/frameworks'))).toEqual([])
  })

  it('a read that fails shows its sentence in the list, in every figure of a framework and in the drawer, never none', async () => {
    const failed = { status: 503, body: { error: 'model-not-loaded', detail: 'model not loaded' } }
    serve(routes({ '/compliance/frameworks': failed, '/compliance/frameworks/*': failed }))
    const sentence = 'The route answered HTTP 503 model-not-loaded: model not loaded.'
    renderHub('/posture/frameworks')
    await waitFor(() => expect(text('posture-error')).toBe(sentence))
    expect(screen.queryByTestId('posture-fw-none')).toBeNull()
    cleanup()
    renderHub('/posture/frameworks/iso-27001-2022?open=A.8.8')
    await waitFor(() => expect(text('posture-error')).toBe(sentence))
    expect(figures('iso-27001-2022')).toEqual({ pass: ['n/a', sentence], fail: ['n/a', sentence], notMeasured: ['n/a', sentence], coverage: ['n/a', sentence], score: ['n/a', sentence], notAssessed: `Controls not assessed: n/a — ${sentence}` })
    expect(text('posture-fw-drawer-unknown')).toBe(sentence)
  })

  it('says none only when the route returned no framework', async () => {
    serve(routes({ '/compliance/frameworks': { status: 200, body: { items: [] } } }))
    renderHub('/posture/frameworks')
    await waitFor(() => expect(text('posture-fw-none')).toBe('The compliance model has no framework that this session may see in this scope.'))
  })

  it('a region filter of another cluster reads nothing and says not known; a narrowed scope says the benchmarks are left out', async () => {
    renderHub('/posture/frameworks?region=c2')
    const sentence = 'Not known for c2: the frameworks route reads the cluster c1 only.'
    await waitFor(() => expect(text('posture-fw-unknown')).toBe(sentence))
    expect(asked.filter((a) => a.includes('/frameworks'))).toEqual([])
    expect(screen.queryByTestId('posture-fw-cluster')).toBeNull()
    cleanup()
    renderHub('/posture/frameworks/iso-27001-2022?region=c2')
    await waitFor(() => expect(text('posture-fw-unknown')).toBe(sentence))
    expect(figures('iso-27001-2022').coverage).toEqual(['n/a', sentence])
    expect(asked.filter((a) => a.includes('/frameworks'))).toEqual([])
    expect(screen.queryByTestId('posture-fw-cluster')).toBeNull()
    cleanup()
    asked = serve(routes())
    renderHub('/posture/frameworks?org=acme')
    await waitFor(() => expect(ids()).toEqual(['iso-27001-2022', 'soc2']))
    expect(text('posture-fw-native-left-out')).toBe('Benchmark frameworks are judged for a whole cluster: clear the narrowing filters to list them.')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/frameworks?scope=organization&scopeId=acme')
  })

  it('the cluster of the request not read: nothing is read and the screen says why', async () => {
    serve(routes({ '/compliance/posture': { status: 500, body: { error: 'internal', detail: 'boom' } } }))
    renderHub('/posture/frameworks')
    await waitFor(() => expect(text('posture-fw-unknown')).toBe('Not known: the cluster the frameworks route reads is not read — The route answered HTTP 500 internal: boom.'))
    expect(screen.queryByTestId('posture-fw-cluster')).toBeNull()
  })

  describe('the OSCAL export of a framework (route R17)', () => {
    // The bytes the route writes, with a key order and spacing no re-serialisation keeps: the file must be them.
    const OSCAL = '{"assessment-results": {"uuid":"0b5b2f2e-6f4b-5d55-9b8a-1f7d1c3f2a10" ,"metadata":{"title":"x"}}}\n'
    let saved: Array<{ name: string; text: Promise<string>; type: string }>
    let revoked: string[]
    beforeEach(() => {
      saved = []
      revoked = []
      let blob: Blob | undefined
      vi.stubGlobal('URL', Object.assign(class extends URL {}, {
        createObjectURL: (b: Blob) => ((blob = b), 'blob:oscal'),
        revokeObjectURL: (u: string) => void revoked.push(u),
      }))
      vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
        if (blob) saved.push({ name: this.download, text: blob.text(), type: blob.type })
      })
    })
    afterEach(() => vi.restoreAllMocks())

    const oscal = (a: Answer | ((u: URL) => Answer)) => routes({ '/compliance/export/oscal': a })
    const exportAsked = () => asked.filter((a) => a.includes('/export/oscal'))
    const exportIt = async () => fireEvent.click(await screen.findByTestId('posture-fw-oscal'))

    it("saves the document the route writes, byte for byte, as the scope's assessment results of the framework", async () => {
      asked = serve(oscal({ status: 200, raw: OSCAL }))
      renderHub('/posture/frameworks/iso-27001-2022')
      expect((await screen.findByTestId('posture-fw-oscal')).textContent).toBe('Export as OSCAL assessment results')
      await exportIt()
      await waitFor(() => expect(saved).toHaveLength(1))
      expect(exportAsked()).toEqual(['/api/v1/sovereigns/d1/compliance/export/oscal?document=assessment-results&framework=iso-27001-2022'])
      expect(saved[0].name).toBe('assessment-results-iso-27001-2022.json')
      expect(saved[0].type).toBe('application/json')
      expect(await saved[0].text).toBe(OSCAL)
      expect(revoked).toEqual(['blob:oscal'])
      expect(screen.queryByTestId('posture-fw-oscal-error')).toBeNull()
    })

    // One row per view: the session, the path and the filter decide the query the export asks with, the same R15 was asked.
    it.each([
      ['an Organization session, the Sovereign', ORG_USER, '/posture/frameworks/iso-27001-2022', 'document=assessment-results&framework=iso-27001-2022'],
      ["a sovereign-admin's session asks with the drafts", ADMIN, '/posture/frameworks/nist-csf-2', 'document=assessment-results&framework=nist-csf-2&drafts=true'],
      ['an Organization filter', ORG_USER, '/posture/frameworks/iso-27001-2022?org=acme', 'scope=organization&scopeId=acme&document=assessment-results&framework=iso-27001-2022'],
      ["a sovereign-admin's session and a filter", ADMIN, '/posture/frameworks/soc2?org=acme', 'scope=organization&scopeId=acme&document=assessment-results&framework=soc2&drafts=true'],
      ['a benchmark at the scope of the Sovereign', ORG_USER, '/posture/frameworks/pss', 'document=assessment-results&framework=pss'],
    ])('%s', async (_, who, entry, query) => {
      session = who
      asked = serve(oscal({ status: 200, body: { 'assessment-results': {} } }))
      renderHub(entry)
      await exportIt()
      await waitFor(() => expect(saved).toHaveLength(1))
      expect(exportAsked()).toEqual([`/api/v1/sovereigns/d1/compliance/export/oscal?${query}`])
    })

    it.each([
      ['an error the route names', { status: 503, body: { error: 'not-wired', detail: 'the Sovereign FQDN is not set' } }, 'The OSCAL export of iso-27001-2022 failed. The route answered HTTP 503 not-wired: the Sovereign FQDN is not set.'],
      ['a snapshot the route does not have', { status: 404, body: { error: 'snapshot-not-found', detail: 'no snapshot of the date 2026-01-01' } }, 'The OSCAL export of iso-27001-2022 failed. The route answered HTTP 404 snapshot-not-found: no snapshot of the date 2026-01-01.'],
      ['an API that does not serve the route', { status: 404 }, 'The OSCAL export of iso-27001-2022 failed. The API of this Sovereign does not serve this view.'],
    ])('%s: says why and saves nothing', async (_, a, sentence) => {
      serve(oscal(a as Answer))
      renderHub('/posture/frameworks/iso-27001-2022')
      await exportIt()
      await waitFor(() => expect(text('posture-fw-oscal-error')).toBe(sentence))
      expect(saved).toEqual([])
      expect(text('posture-fw-oscal')).toBe('Export as OSCAL assessment results')
    })

    it('a browser that cannot save a file says so', async () => {
      // A subclass inherits the statics of the URL in place: the browser without object URLs has the name and no function.
      vi.stubGlobal('URL', Object.assign(class extends URL {}, { createObjectURL: undefined }))
      serve(oscal({ status: 200, body: { 'assessment-results': {} } }))
      renderHub('/posture/frameworks/iso-27001-2022')
      await exportIt()
      await waitFor(() => expect(text('posture-fw-oscal-error')).toBe('The OSCAL export of iso-27001-2022 was read, but this browser cannot save a file.'))
      expect(saved).toEqual([])
    })

    it('while the export is read the button is off and says so; a second click asks nothing', async () => {
      asked = serve(oscal('pending'))
      renderHub('/posture/frameworks/iso-27001-2022')
      await exportIt()
      await waitFor(() => expect(text('posture-fw-oscal')).toBe('Exporting the OSCAL assessment results…'))
      expect((screen.getByTestId('posture-fw-oscal') as HTMLButtonElement).disabled).toBe(true)
      fireEvent.click(screen.getByTestId('posture-fw-oscal'))
      expect(exportAsked()).toHaveLength(1)
    })

    it('a sentence of a failed export does not outlive its view: a scope shown at once from the cache shows none', async () => {
      asked = serve(oscal((u) => (u.searchParams.get('scope') ? { status: 200, body: { 'assessment-results': {} } } : { status: 503, body: { error: 'not-wired', detail: 'the Sovereign FQDN is not set' } })))
      const h = renderHub('/posture/frameworks/iso-27001-2022', true)
      await screen.findByTestId('posture-fw-oscal')
      h.nav('/posture/frameworks/iso-27001-2022?org=acme')
      await waitFor(() => expect(asked).toContain('/api/v1/sovereigns/d1/compliance/frameworks/iso-27001-2022?scope=organization&scopeId=acme'))
      await screen.findByTestId('posture-fw-oscal')
      // The filter bar and the framework render in one commit: its value says which view the button belongs to.
      const org = () => (screen.getByTestId('posture-filter-org') as HTMLSelectElement).value
      await waitFor(() => expect(org()).toBe('acme'))
      h.nav('/posture/frameworks/iso-27001-2022')
      await waitFor(() => expect(org()).toBe(''))
      await exportIt()
      await waitFor(() => expect(text('posture-fw-oscal-error')).toContain('HTTP 503 not-wired'))
      expect(exportAsked()).toEqual(['/api/v1/sovereigns/d1/compliance/export/oscal?document=assessment-results&framework=iso-27001-2022'])
      h.nav('/posture/frameworks/iso-27001-2022?org=acme')
      await waitFor(() => expect(org()).toBe('acme'))
      expect(screen.queryByTestId('posture-fw-oscal-error')).toBeNull()
      expect(screen.getByTestId('posture-fw-oscal')).toBeTruthy()
    })

    it('no export while the framework is not read, when its read fails or the region is another cluster', async () => {
      serve(routes({ '/compliance/frameworks/*': 'pending' }))
      renderHub('/posture/frameworks/iso-27001-2022')
      await waitFor(() => expect(text('posture-fw-loading')).toBe('Reading the framework iso-27001-2022…'))
      expect(screen.queryByTestId('posture-fw-oscal')).toBeNull()
      cleanup()
      serve(routes())
      renderHub('/posture/frameworks/nist-csf-2')
      await waitFor(() => expect(screen.getByTestId('posture-error')).toBeTruthy())
      expect(screen.queryByTestId('posture-fw-oscal')).toBeNull()
      cleanup()
      renderHub('/posture/frameworks/iso-27001-2022?region=c2')
      await waitFor(() => expect(screen.getByTestId('posture-fw-unknown')).toBeTruthy())
      expect(screen.queryByTestId('posture-fw-oscal')).toBeNull()
    })

    it('no export on the hub of an Organization: no route of the Organization serves R17 (CMP-141)', async () => {
      consoleScope.orgScoped = true
      asked = serve(oscal({ status: 200, body: { 'assessment-results': {} } }))
      renderHub('/posture/frameworks/iso-27001-2022')
      await waitFor(() => expect(text('posture-fw-title')).toBe('ISO/IEC 27001:2022'))
      expect(asked.filter((a) => a.startsWith('/api/v1/org/compliance/frameworks/iso-27001-2022'))).toHaveLength(1)
      expect(screen.queryByTestId('posture-fw-oscal')).toBeNull()
      expect(exportAsked()).toEqual([])
    })
  })

  it('is reached from the tab bar; the back button and the tab return from a framework to the list', async () => {
    const h = renderHub('/posture')
    fireEvent.click(await screen.findByTestId('posture-tab-frameworks'))
    await waitFor(() => expect(h.path()).toBe('/posture/frameworks'))
    fireEvent.click((await screen.findAllByTestId('posture-fw-open'))[0])
    await waitFor(() => expect(h.path()).toBe('/posture/frameworks/iso-27001-2022'))
    await waitFor(() => expect(controlCells()).toHaveLength(3))
    fireEvent.click(rowOf('A.5.1'))
    await waitFor(() => expect(h.search().get('open')).toBe('A.5.1'))
    fireEvent.click(await screen.findByTestId('posture-fw-back'))
    await waitFor(() => expect(h.path()).toBe('/posture/frameworks'))
    expect(h.search().get('open')).toBeNull()
    fireEvent.click((await screen.findAllByTestId('posture-fw-open'))[0])
    await waitFor(() => expect(h.path()).toBe('/posture/frameworks/iso-27001-2022'))
    await waitFor(() => expect(controlCells()).toHaveLength(3))
    expect(screen.queryByTestId('posture-drawer')).toBeNull()
    fireEvent.click(screen.getByTestId('posture-tab-frameworks'))
    await waitFor(() => expect(h.path()).toBe('/posture/frameworks'))
  })
})
