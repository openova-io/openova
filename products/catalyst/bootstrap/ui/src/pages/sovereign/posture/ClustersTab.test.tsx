/**
 * ClustersTab.test.tsx — screen S12, Clusters (CMP-150), on route R18 as the
 * API answers it, every state checked by its text: the producers of every
 * region, a region left out with its reason, the tiles and their n/a with
 * the reason, the group Platform conformance, the exemptions, the region
 * filter, a read that fails or is pending, the header of every screen, and
 * the push: frames and events of the producers read the regions again, time
 * alone never does. The break-glass uses (CMP-152): a number, None, and not
 * known with the reason, by their text; never scored; pushed. The access
 * signals (CMP-155): a number, Not installed in this region, and not known
 * with the reason, by their text; never scored; pushed by the access kinds.
 * The secrets signals (CMP-154): the same three states, a number with its
 * limit and "over the limit" in the warning tone; never scored.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { installFetch } from './fixture'
import type { AccessAnswer, AccessCount, BreakGlassAnswer, ClusterRow, ClustersAnswer, ProducerRow, SecretCount, SecretsAnswer } from './api'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

const NO_CACHE = 'The API holds no cache of this region: its data is not delivered'
const LOCK = 'The intent lock publishes no count in the cluster: the API cannot read lock violations'

const p = (producer: ProducerRow['producer'], state: ProducerRow['state'], lastReport: string | null, reason = '', version = 'v1.2.3', ready: boolean | null = true): ProducerRow => ({
  producer, state, ready, version, lastReport, reason,
})

const C1: ClusterRow = {
  cluster: 'c1', state: 'delivered', reason: '',
  producers: [
    p('engine', 'reporting', '2026-12-04T10:00:00Z'),
    p('scanner', 'stale', '2026-12-02T10:00:00Z', 'The scanner has not reported in 24 hours'),
    p('sensor', 'reporting', '2026-12-04T11:00:00Z'),
    p('backup', 'not-reporting', null, 'The backup tool is not installed in this region', '', null),
  ],
  lockViolations: null, lockReason: LOCK,
  conformance: { group: 'Platform conformance', state: 'reporting', reason: '', counts: { pass: 3, fail: 1, warn: 0, na: 0, waived: 0, exempt: 0, notMeasured: 0 },
    results: [{ check: 'FND-G01', result: 'fail', severity: 'high', message: 'a release is behind', report: 'conformance', observedAt: '2026-12-04T09:00:00Z' },
      { check: 'FND-G02', result: 'pass', severity: '', message: 'the nodes are ready', report: 'conformance', observedAt: null }] },
  exemptions: [{ namespace: 'kube-system', checks: ['*'], reason: 'Cluster system namespace.', owner: 'sovereign-admin' }],
  breakGlass: { uses: 2, reason: '' },
}

const C2: ClusterRow = {
  cluster: 'c2', state: 'not-delivered', reason: NO_CACHE,
  producers: (['engine', 'scanner', 'sensor', 'backup'] as const).map((n) => p(n, 'not-known', null, NO_CACHE, '', null)),
  lockViolations: null, lockReason: LOCK,
  conformance: { group: 'Platform conformance', state: 'not-known', reason: NO_CACHE, counts: null, results: null },
  exemptions: null,
  breakGlass: { uses: 0, reason: '' },
}

const SINCE = '2026-11-22T09:00:00Z'
const DOWN = 'The stream of the audit events is not connected since 2026-12-04T10:00:00Z'
const SCOPE = (since: string) =>
  `Counts the writes made with the console's break-glass${since}, each under the region it wrote to; ` +
  "it does not count a direct write to a cluster with the break-glass group, which only the API server's audit log records, nor a pod session opened with break-glass."

/** Route R18 with the break-glass uses of c1 and c2, and of no known region. */
function withUses(c1: BreakGlassAnswer, c2: BreakGlassAnswer, regionNotKnown: BreakGlassAnswer, since: string | null): ClustersAnswer {
  return { items: [{ ...C1, breakGlass: c1 }, { ...C2, breakGlass: c2 }], breakGlass: { since, regionNotKnown } }
}
const n = (uses: number): BreakGlassAnswer => ({ uses, reason: '' })
const notKnown = (reason: string): BreakGlassAnswer => ({ uses: null, reason })

const NOT_LISTED = 'The cache of this region has not listed: accesssession'
const counted = (count: number): AccessCount => ({ state: 'counted', count, reason: '' })
const absent = (kind: string): AccessCount => ({ state: 'not-installed', count: null, reason: `${kind} is not installed in this region` })
const accessNotKnown = (reason: string): AccessCount => ({ state: 'not-known', count: null, reason })
const ACCESS_C1: AccessAnswer = { grantsActive: counted(2), targetsNoApproval: counted(0), findingsUndisposed: counted(5) }
const ACCESS_C2: AccessAnswer = { grantsActive: absent('accessgrant'), targetsNoApproval: accessNotKnown(NO_CACHE), findingsUndisposed: accessNotKnown(NOT_LISTED) }

/** Route R18 with the access signals of c1 and c2; undefined is an API that does not answer them. */
function withAccess(c1: AccessAnswer | undefined, c2: AccessAnswer | undefined): ClustersAnswer {
  return { ...withUses(n(2), n(0), n(1), SINCE), items: [{ ...C1, access: c1 }, { ...C2, access: c2 }] }
}

/** The secrets signals of a region with every count at its limit, and with every count above it. */
const limited = (count: number, limit: number): SecretCount => ({ state: 'counted', count, limit, over: count > limit })
const SECRETS_AT_LIMIT: SecretsAnswer = { unregistered: limited(387, 387), reviewsOverdue: limited(0, 0), staticOverAge: { ...limited(0, 0), withoutPeriod: 0 } }
const SECRETS_OVER: SecretsAnswer = { unregistered: limited(388, 387), reviewsOverdue: limited(2, 0), staticOverAge: { ...limited(1, 0), withoutPeriod: 4 } }

/** Route R18 with the secrets signals of c1 and c2; undefined is an API that does not answer them. */
function withSecrets(c1: SecretsAnswer | undefined, c2: SecretsAnswer | undefined): ClustersAnswer {
  return { ...withUses(n(2), n(0), n(1), SINCE), items: [{ ...C1, secrets: c1 }, { ...C2, secrets: c2 }] }
}

let reads: number
let answer: { status: number; body: unknown } | 'pending'
beforeEach(() => {
  installFetch()
  reads = 0
  answer = { status: 200, body: withUses(n(2), n(0), n(1), SINCE) }
  const fixture = globalThis.fetch
  vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    if (u.searchParams.get('region') === 'c2' && /\/(posture|checks|findings|subjects)$/.test(u.pathname)) {
      return new Response(JSON.stringify({ error: 'region-not-delivered', parameter: 'region', detail: `Region c2: ${NO_CACHE}` }), { status: 503, headers: { 'Content-Type': 'application/json' } })
    }
    if (!u.pathname.endsWith('/compliance/clusters')) return fixture(input)
    reads++
    if (answer === 'pending') return new Promise<Response>(() => {})
    return new Response(JSON.stringify(answer.body), { status: answer.status, headers: { 'Content-Type': 'application/json' } })
  })
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderHub(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const routes = [
    createRoute({ getParentRoute: () => root, path: '/posture', component: () => <PostureLayout tab="overview" /> }),
    createRoute({ getParentRoute: () => root, path: '/posture/clusters', component: () => <PostureLayout tab="clusters" /> }),
  ]
  const router = createRouter({ routeTree: root.addChildren(routes), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return { search: () => new URLSearchParams(router.state.location.searchStr), path: () => router.state.location.pathname }
}

const text = (id: string) => screen.getByTestId(id).textContent
const texts = (id: string) => screen.queryAllByTestId(id).map((e) => e.textContent)
const value = (tile: string) => text(`posture-tile-${tile}-value`)
const keys = () => screen.queryAllByTestId('posture-clusters-producers-row').map((r) => r.getAttribute('data-key'))
const cells = (key: string) => Array.from(screen.getAllByTestId('posture-clusters-producers-row').find((r) => r.getAttribute('data-key') === key)?.children ?? []).map((c) => c.textContent)
const signal = (k: keyof AccessAnswer) => texts(`posture-clusters-access-${k}`)
const secrets = (k: keyof SecretsAnswer) => texts(`posture-clusters-secrets-${k}`)
const secretsRegions = () => screen.queryAllByTestId('posture-clusters-secrets').map((s) => s.querySelector('h3')?.textContent)
const warned = (k: keyof SecretsAnswer) => screen.getAllByTestId(`posture-clusters-secrets-${k}`).map((e) => e.querySelector('[class*="--color-warn"]')?.textContent ?? null)
const accessRegions = () => screen.queryAllByTestId('posture-clusters-access').map((s) => s.querySelector('h3')?.textContent)

describe('posture hub — Clusters (S12)', () => {
  it('lists every producer of every region with its answer, names the region left out, and never counts what is not known', async () => {
    renderHub('/posture/clusters')
    await waitFor(() => expect(keys()).toHaveLength(8))
    expect(text('posture-question')).toBe('Is every region equipped and reporting?')
    expect(cells('c1|scanner')).toEqual(['c1', 'Scanner', 'stale', 'v1.2.3', 'yes', '2026-12-02T10:00:00Z', 'The scanner has not reported in 24 hours'])
    expect(cells('c1|backup')).toEqual(['c1', 'Backup tool', 'not-reporting', '—', '—', '—', 'The backup tool is not installed in this region'])
    expect(cells('c2|engine')).toEqual(['c2', 'Policy engine', 'not-known', '—', '—', '—', NO_CACHE])
    expect([value('clusters-reporting'), value('clusters-lock'), value('clusters-conformance')]).toEqual(['2', 'n/a', 'n/a'])
    expect(text('posture-tile-clusters-lock-reason')).toBe(`c1: ${LOCK}`)
    expect(text('posture-tile-clusters-conformance-reason')).toBe(`c2: ${NO_CACHE}`)
    expect(texts('posture-clusters-region-left-out')).toEqual([`c2: its findings are not delivered, so the figures of the hub leave it out: ${NO_CACHE}.`])
    expect(texts('posture-clusters-conformance-result')).toEqual(['FND-G01failhigha release is behind2026-12-04T09:00:00Z', 'FND-G02pass—the nodes are readyNot known'])
    expect(texts('posture-clusters-conformance-reason')).toEqual([`Not known: ${NO_CACHE}.`])
    expect(texts('posture-clusters-exemption')).toEqual(['kube-system: *; Cluster system namespace. (sovereign-admin)'])
    expect(texts('posture-clusters-exemptions-reason')).toEqual([`Not known: ${NO_CACHE}.`])
    // The header of every screen: the oldest input, the stale mark, the region left out.
    expect(text('posture-oldest-input')).toBe('Oldest input: Scanner in c1, last report 2026-12-02T10:00:00Z.')
    expect(texts('posture-stale')).toEqual(['Stale: Scanner in c1. The scanner has not reported in 24 hours.'])
    expect(texts('posture-region-left-out')).toEqual([`c2 is not in these figures: ${NO_CACHE}.`])
  })

  it('the region filter keeps one region, whose counts are known; a region of no cluster says so', async () => {
    renderHub('/posture/clusters?region=c1')
    await waitFor(() => expect(keys()).toEqual(['c1|engine', 'c1|scanner', 'c1|sensor', 'c1|backup']))
    expect(value('clusters-conformance')).toBe('1')
    expect(texts('posture-region-left-out')).toEqual([])
    cleanup()
    renderHub('/posture/clusters?region=c9')
    await waitFor(() => expect(text('posture-clusters-none')).toBe('The region c9 is not a region of this Sovereign.'))
    expect(text('posture-oldest-input')).toBe('Oldest input: n/a — no producer of the regions in view has reported.')
  })

  it('names the machine controller (CMP-156) among the producers of a region, and counts it when it reports', async () => {
    const withMachines = { ...C1, producers: [...C1.producers, p('machines', 'reporting', '2026-12-04T12:00:00Z', '', 'v0.4.0')] }
    answer = { status: 200, body: { items: [withMachines] } }
    renderHub('/posture/clusters')
    await waitFor(() => expect(keys()).toEqual(['c1|engine', 'c1|scanner', 'c1|sensor', 'c1|backup', 'c1|machines']))
    expect(cells('c1|machines').slice(0, 6)).toEqual(['c1', 'Machine controller', 'reporting', 'v0.4.0', 'yes', '2026-12-04T12:00:00Z'])
    expect(value('clusters-reporting')).toBe('3')
  })

  it('filtered to a region not delivered, the Overview shows its reason, not an empty view', async () => {
    renderHub('/posture?region=c2')
    await waitFor(() => expect(text('posture-error')).toBe(`Region c2: ${NO_CACHE}.`))
  })

  it('the tile Producers reporting lists the others; a second click clears it', async () => {
    const h = renderHub('/posture/clusters')
    await waitFor(() => expect(keys()).toHaveLength(8))
    fireEvent.click(screen.getByTestId('posture-tile-clusters-reporting'))
    await waitFor(() => expect(h.search().get('tile')).toBe('not-reporting'))
    expect(keys()).toEqual(['c1|scanner', 'c1|backup', 'c2|engine', 'c2|scanner', 'c2|sensor', 'c2|backup'])
    fireEvent.click(screen.getByTestId('posture-tile-clusters-reporting'))
    await waitFor(() => expect(h.search().get('tile')).toBeNull())
    expect(keys()).toHaveLength(8)
  })

  it('a group that does not report and a model that exempts nothing say so; every producer reporting leaves the table its sentence', async () => {
    const quiet = { ...C1, producers: C1.producers.map((x) => ({ ...x, state: 'reporting' as const, reason: '' })), exemptions: [],
      conformance: { group: 'Platform conformance', state: 'not-reporting' as const, reason: 'No conformance run has reported in this region', counts: null, results: null } }
    answer = { status: 200, body: { items: [quiet] } }
    renderHub('/posture/clusters?tile=not-reporting')
    await waitFor(() => expect(text('posture-clusters-producers-empty')).toBe('Every producer of the regions in view reports.'))
    expect(value('clusters-conformance')).toBe('n/a')
    expect(text('posture-tile-clusters-conformance-reason')).toBe('c1: No conformance run has reported in this region')
    expect(texts('posture-clusters-conformance-reason')).toEqual(['Not reporting: No conformance run has reported in this region.'])
    expect(texts('posture-clusters-exemptions-reason')).toEqual(['The model of this region exempts no namespace.'])
  })

  it('a read that fails says so, on the screen and in the header; a read still pending says so', async () => {
    answer = { status: 500, body: { error: 'internal', detail: 'no answer' } }
    renderHub('/posture/clusters')
    await waitFor(() => expect(text('posture-error')).toBe('The route answered HTTP 500 internal: no answer.'))
    expect(text('posture-oldest-input')).toBe('Oldest input: not read — The route answered HTTP 500 internal: no answer.')
    cleanup()
    answer = 'pending'
    renderHub('/posture/clusters')
    await waitFor(() => expect(text('posture-clusters-reading')).toBe('Reading the regions…'))
    expect(text('posture-oldest-input')).toBe('Oldest input: …')
  })

  it('break-glass uses: each region its own number or None, the uses of no known region, and one sentence of what is counted and what is not', async () => {
    renderHub('/posture/clusters')
    await waitFor(() => expect(texts('posture-clusters-break-glass-region')).toEqual(['c1: 2 uses', 'c2: None']))
    expect(text('posture-clusters-break-glass-unknown-region')).toBe('Uses whose region is not known: 1 use')
    expect(text('posture-clusters-break-glass-scope')).toBe(SCOPE(` since ${SINCE}`))
    cleanup()
    renderHub('/posture/clusters?region=c2')
    await waitFor(() => expect(texts('posture-clusters-break-glass-region')).toEqual(['c2: None']))
    expect(texts('posture-clusters-break-glass-unknown-region')).toEqual([])
  })

  it('break-glass uses not known say why, never 0; an API that does not answer them says so', async () => {
    answer = { status: 200, body: withUses(notKnown(DOWN), notKnown(DOWN), notKnown(DOWN), null) }
    renderHub('/posture/clusters')
    await waitFor(() => expect(texts('posture-clusters-break-glass-region')).toEqual([`c1: Not known: ${DOWN}.`, `c2: Not known: ${DOWN}.`]))
    expect(text('posture-clusters-break-glass-unknown-region')).toBe(`Uses whose region is not known: Not known: ${DOWN}.`)
    expect(text('posture-clusters-break-glass-scope')).toBe(SCOPE(''))
    cleanup()
    answer = { status: 200, body: { items: [{ ...C1, breakGlass: undefined }] } }
    renderHub('/posture/clusters')
    const older = 'Not known: This API does not answer the break-glass uses.'
    await waitFor(() => expect(texts('posture-clusters-break-glass-region')).toEqual([`c1: ${older}`]))
    expect(text('posture-clusters-break-glass-unknown-region')).toBe(`Uses whose region is not known: ${older}`)
  })

  it('break-glass uses are never scored: no tile, tone, order or other text of the view changes with them', async () => {
    const seen = async (body: ClustersAnswer) => {
      answer = { status: 200, body }
      renderHub('/posture/clusters')
      await waitFor(() => expect(keys()).toHaveLength(8))
      const glass = screen.getByTestId('posture-clusters-break-glass')
      const rest = screen.getByTestId('posture-clusters').cloneNode(true) as HTMLElement
      rest.querySelector('[data-testid="posture-clusters-break-glass"]')?.remove()
      const out = {
        tiles: ['clusters-reporting', 'clusters-lock', 'clusters-conformance'].map((id) => screen.getByTestId(`posture-tile-${id}`).outerHTML),
        keys: keys(),
        header: [text('posture-oldest-input'), ...texts('posture-stale'), ...texts('posture-region-left-out')],
        rest: rest.outerHTML,
        regions: texts('posture-clusters-break-glass-region').map((t) => t?.split(':')[0]),
        tone: Array.from(glass.querySelectorAll('*')).map((e) => `${e.tagName}.${e.className}`),
      }
      cleanup()
      return out
    }
    const many = await seen(withUses(n(0), n(9), n(4), SINCE))
    const none = await seen(withUses(n(0), n(0), n(0), SINCE))
    const unknown = await seen(withUses(notKnown(DOWN), notKnown(DOWN), notKnown(DOWN), null))
    expect(many.regions).toEqual(['c1', 'c2'])
    expect(none).toEqual(many)
    expect(unknown).toEqual(many)
  })

  it('access signals: each region its own numbers, Not installed in this region, and not known with the reason, never 0', async () => {
    answer = { status: 200, body: withAccess(ACCESS_C1, ACCESS_C2) }
    renderHub('/posture/clusters')
    await waitFor(() => expect(accessRegions()).toEqual(['c1', 'c2']))
    expect(signal('grantsActive')).toEqual(['Grants active now: 2', 'Grants active now: Not installed in this region'])
    expect(signal('targetsNoApproval')).toEqual(['Targets without approval: 0', `Targets without approval: Not known: ${NO_CACHE}.`])
    expect(signal('findingsUndisposed')).toEqual(['Session findings without a disposition: 5', `Session findings without a disposition: Not known: ${NOT_LISTED}.`])
    cleanup()
    renderHub('/posture/clusters?region=c2')
    await waitFor(() => expect(accessRegions()).toEqual(['c2']))
    expect(signal('grantsActive')).toEqual(['Grants active now: Not installed in this region'])
  })

  it('an API that does not answer the access signals, gives no reason, a number beside a signal not counted, or a signal counted without a number, says so', async () => {
    const notListed = 'The cache of this region has not listed: accesstarget'
    const numbered: AccessCount = { state: 'not-known', count: 4, reason: notListed }
    const noNumber: AccessCount = { state: 'counted', count: null, reason: '' }
    answer = { status: 200, body: withAccess(undefined, { grantsActive: noNumber, targetsNoApproval: numbered, findingsUndisposed: accessNotKnown('') }) }
    renderHub('/posture/clusters')
    const older = 'Not known: This API does not answer the access signals.'
    await waitFor(() => expect(signal('grantsActive')).toEqual([`Grants active now: ${older}`, 'Grants active now: Not known: the API gives no reason.']))
    expect(signal('targetsNoApproval')).toEqual([`Targets without approval: ${older}`, `Targets without approval: Not known: ${notListed}.`])
    expect(signal('findingsUndisposed')).toEqual([`Session findings without a disposition: ${older}`, 'Session findings without a disposition: Not known: the API gives no reason.'])
  })

  it('access signals are never scored: no tile, tone, order or other text of the view changes with them', async () => {
    const seen = async (body: ClustersAnswer) => {
      answer = { status: 200, body }
      renderHub('/posture/clusters')
      await waitFor(() => expect(keys()).toHaveLength(8))
      const access = screen.getAllByTestId('posture-clusters-access')
      const rest = screen.getByTestId('posture-clusters').cloneNode(true) as HTMLElement
      rest.querySelectorAll('[data-testid="posture-clusters-access"]').forEach((e) => e.remove())
      const out = {
        tiles: ['clusters-reporting', 'clusters-lock', 'clusters-conformance'].map((id) => screen.getByTestId(`posture-tile-${id}`).outerHTML),
        keys: keys(),
        header: [text('posture-oldest-input'), ...texts('posture-stale'), ...texts('posture-region-left-out')],
        rest: rest.outerHTML,
        regions: accessRegions(),
        tone: access.flatMap((s) => Array.from(s.querySelectorAll('*')).map((e) => `${e.tagName}.${e.className}`)),
      }
      cleanup()
      return out
    }
    const many = await seen(withAccess({ grantsActive: counted(7), targetsNoApproval: counted(3), findingsUndisposed: counted(12) }, ACCESS_C1))
    const none = await seen(withAccess({ grantsActive: counted(0), targetsNoApproval: counted(0), findingsUndisposed: counted(0) }, ACCESS_C1))
    const other = await seen(withAccess(ACCESS_C2, ACCESS_C2))
    expect(many.regions).toEqual(['c1', 'c2'])
    expect(none).toEqual(many)
    expect(other).toEqual(many)
  })

  it('secrets signals counted: each region its own counts with their limits, and the static secrets with no stated period', async () => {
    const c2: SecretsAnswer = { ...SECRETS_AT_LIMIT, unregistered: limited(12, 387), staticOverAge: { ...limited(0, 0), withoutPeriod: 3 } }
    answer = { status: 200, body: withSecrets(SECRETS_AT_LIMIT, c2) }
    renderHub('/posture/clusters')
    await waitFor(() => expect(secretsRegions()).toEqual(['c1', 'c2']))
    expect(secrets('unregistered')).toEqual(['Secrets not in the exception register: 387 (limit 387)', 'Secrets not in the exception register: 12 (limit 387)'])
    expect(secrets('reviewsOverdue')).toEqual(Array(2).fill('Register entries with an overdue review: 0 (limit 0)'))
    expect(secrets('staticOverAge')).toEqual([0, 3].map((k) => `Static secrets older than their rotation period: 0 (limit 0); ${k} with no stated rotation period`))
    expect(warned('unregistered')).toEqual([null, null])
    cleanup()
    renderHub('/posture/clusters?region=c2')
    await waitFor(() => expect(secretsRegions()).toEqual(['c2']))
    expect(secrets('unregistered')).toEqual(['Secrets not in the exception register: 12 (limit 387)'])
  })

  it('secrets signals over the limit: the words "over the limit" in the warning tone, in that region only', async () => {
    answer = { status: 200, body: withSecrets(SECRETS_OVER, SECRETS_AT_LIMIT) }
    renderHub('/posture/clusters')
    await waitFor(() => expect(secretsRegions()).toEqual(['c1', 'c2']))
    expect(secrets('unregistered')[0]).toBe('Secrets not in the exception register: 388 (limit 387), over the limit')
    expect(secrets('reviewsOverdue')[0]).toBe('Register entries with an overdue review: 2 (limit 0), over the limit')
    expect(secrets('staticOverAge')[0]).toBe('Static secrets older than their rotation period: 1 (limit 0), over the limit; 4 with no stated rotation period')
    for (const k of ['unregistered', 'reviewsOverdue', 'staticOverAge'] as const) expect(warned(k)).toEqual([', over the limit', null])
  })

  it('secrets signals not installed: the static secrets of a region without the push objects read so, with no number', async () => {
    answer = { status: 200, body: withSecrets({ ...SECRETS_AT_LIMIT, staticOverAge: { state: 'not-installed', reason: 'pushsecret is not installed in this region' } }, SECRETS_AT_LIMIT) }
    renderHub('/posture/clusters')
    await waitFor(() => expect(secretsRegions()).toEqual(['c1', 'c2']))
    expect(secrets('staticOverAge')[0]).toBe('Static secrets older than their rotation period: Not installed in this region')
    expect(secrets('unregistered')[0]).toBe('Secrets not in the exception register: 387 (limit 387)')
  })

  it('secrets signals not known: the reason, never 0, also for an older API and a count without its limit', async () => {
    const c2: SecretsAnswer = { unregistered: { state: 'not-known', reason: NO_CACHE }, reviewsOverdue: { state: 'not-known' }, staticOverAge: { state: 'counted', count: 0 } }
    answer = { status: 200, body: withSecrets(undefined, c2) }
    renderHub('/posture/clusters')
    const older = 'Not known: This API does not answer the secrets signals.'
    await waitFor(() => expect(secrets('unregistered')).toEqual([`Secrets not in the exception register: ${older}`, `Secrets not in the exception register: Not known: ${NO_CACHE}.`]))
    expect(secrets('reviewsOverdue')).toEqual([`Register entries with an overdue review: ${older}`, 'Register entries with an overdue review: Not known: the API gives no reason.'])
    expect(secrets('staticOverAge')).toEqual([`Static secrets older than their rotation period: ${older}`, 'Static secrets older than their rotation period: Not known: the API gives no reason.'])
  })

  it('secrets signals are never scored: no tile, order or other text of the view changes with them', async () => {
    const seen = async (body: ClustersAnswer) => {
      answer = { status: 200, body }
      renderHub('/posture/clusters')
      await waitFor(() => expect(keys()).toHaveLength(8))
      const rest = screen.getByTestId('posture-clusters').cloneNode(true) as HTMLElement
      rest.querySelectorAll('[data-testid="posture-clusters-secrets"]').forEach((e) => e.remove())
      const out = {
        tiles: ['clusters-reporting', 'clusters-lock', 'clusters-conformance'].map((id) => screen.getByTestId(`posture-tile-${id}`).outerHTML),
        keys: keys(),
        header: [text('posture-oldest-input'), ...texts('posture-stale'), ...texts('posture-region-left-out')],
        rest: rest.outerHTML,
        regions: secretsRegions(),
      }
      cleanup()
      return out
    }
    const over = await seen(withSecrets(SECRETS_OVER, SECRETS_AT_LIMIT))
    expect(over.regions).toEqual(['c1', 'c2'])
    expect(await seen(withSecrets(SECRETS_AT_LIMIT, SECRETS_OVER))).toEqual(over)
    expect(await seen(withSecrets(undefined, undefined))).toEqual(over)
  })
})

describe('posture hub — Clusters, pushed', () => {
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

  const stream = async (part: string) => {
    await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes(part))).toHaveLength(1))
    const es = FakeEventSource.live().find((e) => e.url.includes(part)) as FakeEventSource
    act(() => es.open())
    return es
  }
  const advance = async (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)))
  const workloadEvent = (kind: string, name: string) => ({ cluster: 'c1', kind, type: 'MODIFIED', at: '2026-12-04T12:00:00Z',
    object: { metadata: { namespace: 'x', name, labels: { 'app.kubernetes.io/name': name } } } })

  it('a change frame, an event of a producer\x27s workload and a run of the backup tool read the regions again; another workload and time alone do not', async () => {
    renderHub('/posture/clusters')
    await waitFor(() => expect(keys()).toHaveLength(8))
    const comp = await stream('/sovereigns/d1/compliance/stream')
    const k8s = await stream('/sovereigns/d1/k8s/stream')
    expect((new URL(k8s.url, 'http://x').searchParams.get('kinds') ?? '').split(',').sort()).toEqual(['accessgrant', 'accesssession', 'accesstarget', 'customresourcedefinition', 'daemonset', 'deployment', 'velerobackup'])
    await advance(1000)
    const settled = reads
    await advance(180_000) // three minutes with both streams open: no timed read
    act(() => k8s.emit('message', workloadEvent('deployment', 'web')))
    await advance(1000)
    expect(reads).toBe(settled)
    act(() => comp.emit('change', { seq: 7, cluster: 'c2', scopes: [{ scope: 'sovereign', id: '' }], kinds: ['producer'] }))
    await waitFor(() => expect(reads).toBe(settled + 1))
    act(() => k8s.emit('message', workloadEvent('daemonset', 'falco')))
    await waitFor(() => expect(reads).toBe(settled + 2))
    act(() => k8s.emit('message', { ...workloadEvent('velerobackup', 'nightly-1'), object: { metadata: { namespace: 'velero', name: 'nightly-1' } } }))
    await waitFor(() => expect(reads).toBe(settled + 3))
  })

  it('an event of the machine controller\x27s report writer (label bp-machine-operations) reads the regions again; a workload of another label does not', async () => {
    renderHub('/posture/clusters')
    await waitFor(() => expect(keys()).toHaveLength(8))
    const k8s = await stream('/sovereigns/d1/k8s/stream')
    await stream('/sovereigns/d1/compliance/stream')
    await advance(1000)
    const settled = reads
    act(() => k8s.emit('message', workloadEvent('deployment', 'machine-controller-web')))
    await advance(1000)
    expect(reads).toBe(settled)
    act(() => k8s.emit('message', { ...workloadEvent('deployment', 'machine-controller-operations'), object: { metadata: { namespace: 'machine-ops',
      name: 'machine-controller-operations', labels: { 'app.kubernetes.io/name': 'bp-machine-operations', 'app.kubernetes.io/component': 'operations' } } } }))
    await waitFor(() => expect(reads).toBe(settled + 1))
  })

  it('a frame of a break-glass use shows the new count; with the stream closed the count still arrives', async () => {
    renderHub('/posture/clusters')
    await waitFor(() => expect(texts('posture-clusters-break-glass-region')).toEqual(['c1: 2 uses', 'c2: None']))
    const comp = await stream('/sovereigns/d1/compliance/stream')
    await stream('/sovereigns/d1/k8s/stream')
    await advance(1000)
    const settled = reads
    answer = { status: 200, body: withUses(n(3), n(0), n(1), SINCE) }
    act(() => comp.emit('change', { seq: 8, cluster: 'c1', scopes: [{ scope: 'sovereign', id: '' }], kinds: ['break-glass'] }))
    await waitFor(() => expect(texts('posture-clusters-break-glass-region')).toEqual(['c1: 3 uses', 'c2: None']))
    expect(reads).toBe(settled + 1)
    act(() => comp.fail())
    answer = { status: 200, body: withUses(n(4), n(0), n(1), SINCE) }
    await advance(61_000)
    await waitFor(() => expect(texts('posture-clusters-break-glass-region')).toEqual(['c1: 4 uses', 'c2: None']))
  })

  it('an event of an access grant, target or session reads the regions again and shows the new count', async () => {
    answer = { status: 200, body: withAccess(ACCESS_C1, ACCESS_C2) }
    renderHub('/posture/clusters')
    await waitFor(() => expect(signal('grantsActive')).toEqual(['Grants active now: 2', 'Grants active now: Not installed in this region']))
    const k8s = await stream('/sovereigns/d1/k8s/stream')
    await stream('/sovereigns/d1/compliance/stream')
    await advance(1000)
    const settled = reads
    const accessEvent = (kind: string, name: string) => ({ cluster: 'c1', kind, type: 'ADDED', at: '2026-12-04T12:00:00Z', object: { metadata: { namespace: 'access', name } } })
    answer = { status: 200, body: withAccess({ ...ACCESS_C1, grantsActive: counted(3) }, ACCESS_C2) }
    act(() => k8s.emit('message', accessEvent('accessgrant', 'grant-3')))
    await waitFor(() => expect(signal('grantsActive')).toEqual(['Grants active now: 3', 'Grants active now: Not installed in this region']))
    expect(reads).toBe(settled + 1)
    act(() => k8s.emit('message', accessEvent('accesstarget', 'db-prod')))
    await waitFor(() => expect(reads).toBe(settled + 2))
    act(() => k8s.emit('message', accessEvent('accesssession', 'session-9')))
    await waitFor(() => expect(reads).toBe(settled + 3))
  })

  it('the delete of an access kind\x27s definition reads the regions again and shows Not installed; a definition of another group does not', async () => {
    answer = { status: 200, body: withAccess(ACCESS_C1, ACCESS_C2) }
    renderHub('/posture/clusters')
    await waitFor(() => expect(signal('grantsActive')).toEqual(['Grants active now: 2', 'Grants active now: Not installed in this region']))
    const k8s = await stream('/sovereigns/d1/k8s/stream')
    await stream('/sovereigns/d1/compliance/stream')
    await advance(1000)
    const settled = reads
    const definitionDeleted = (name: string) => ({ cluster: 'c1', kind: 'customresourcedefinition', type: 'DELETED', at: '2026-12-04T12:00:00Z', object: { metadata: { name } } })
    answer = { status: 200, body: withAccess({ ...ACCESS_C1, grantsActive: absent('accessgrant') }, ACCESS_C2) }
    act(() => k8s.emit('message', definitionDeleted('widgets.example.com')))
    await advance(1000)
    expect(reads).toBe(settled)
    act(() => k8s.emit('message', definitionDeleted('accessgrants.access.openova.io')))
    await waitFor(() => expect(signal('grantsActive')).toEqual(['Grants active now: Not installed in this region', 'Grants active now: Not installed in this region']))
    expect(reads).toBe(settled + 1)
  })
})
