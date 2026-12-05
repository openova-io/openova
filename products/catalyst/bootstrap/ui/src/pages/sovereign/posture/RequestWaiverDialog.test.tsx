/**
 * RequestWaiverDialog.test.tsx — the waiver request (CMP-082) from a failing
 * row of the workload view (S2) and of the failing subjects of a check in
 * Readiness (S3), on decisionServer.ts, every state checked by its text:
 * the fields from the model of the region that judges the request, the
 * sentences of the fields, the request sent, each refusal of the API on its
 * field or as one sentence with what was typed kept (also across a closed
 * dialog), a model that is not read or has no waivers block, a check the
 * model does not let be waived, and a row a waiver already holds.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { ALICE, DecisionServer, MODEL_SPEC, REASON_CODES } from '@/test/decisionServer'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

const NOW = Date.parse('2026-12-05T10:00:00Z')
const WL = '/posture?wl=c1/acme/Deployment/web'
const REASON = 'The second replica ships with release 4.2.'

let server: DecisionServer
beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  vi.setSystemTime(NOW)
  server = new DecisionServer()
  server.now = () => NOW
  sessionStorage.clear()
})
afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

function renderHub(entry: string) {
  server.install(ALICE)
  const root = createRootRoute({ component: () => <Outlet /> })
  const routes = (['overview', 'readiness', 'decisions'] as const).map((t) => createRoute({ getParentRoute: () => root, path: t === 'overview' ? '/posture' : `/posture/${t}`, component: () => <PostureLayout tab={t} /> }))
  const router = createRouter({ routeTree: root.addChildren(routes), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return { search: () => new URLSearchParams(router.state.location.searchStr), path: () => router.state.location.pathname }
}

const waiverCell = (check: string) => screen.getAllByTestId('posture-checks-of-workload-row').find((r) => r.getAttribute('data-key') === check)?.querySelector('[data-col="waiver"]')?.textContent

/** Opens the dialog of the failing row replicas and waits for the model. */
async function openDialog() {
  await waitFor(() => expect(waiverCell('replicas')).toBe('Request waiver'))
  fireEvent.click(screen.getByTestId('posture-request-waiver'))
  const d = within(await screen.findByTestId('posture-waiver-dialog'))
  await waitFor(() => expect(d.getByTestId('posture-waiver-model').textContent).not.toBe('Reading the compliance model…'))
  return d
}

function fill(d: ReturnType<typeof within>, code: string, text: string, expiry: string) {
  fireEvent.change(d.getByTestId('posture-waiver-code'), { target: { value: code } })
  fireEvent.change(d.getByTestId('posture-waiver-text'), { target: { value: text } })
  fireEvent.change(d.getByTestId('posture-waiver-expiry'), { target: { value: expiry } })
}

const values = (d: ReturnType<typeof within>) => (['code', 'text', 'expiry'] as const).map((f) => (d.getByTestId(`posture-waiver-${f}`) as HTMLInputElement).value)

describe('the waiver request from the workload view (S2)', () => {
  it('offers the reason codes and the latest day of the model of the region that judges the request, refuses a field the API would refuse, and sends the request', async () => {
    renderHub(WL)
    await waitFor(() => expect(waiverCell('probes')).toBe('—'))
    const d = await openDialog()
    expect(d.getByTestId('posture-waiver-about').textContent).toBe('Two replicas on Deployment acme/web. The waiver covers this workload in every region of the Sovereign, and a second person approves it.')
    expect(d.getByTestId('posture-waiver-model').textContent).toBe('The reason codes and the longest waiver are those of the compliance model of region c1, which judges the request; it needs 1 approval by another person.')
    expect(Array.from((d.getByTestId('posture-waiver-code') as HTMLSelectElement).options).map((o) => o.textContent)).toEqual(['Choose a reason code', ...REASON_CODES])
    expect(d.getByTestId('posture-waiver-latest').textContent).toBe('Latest allowed date: 2027-03-05 (90 days from today).')

    fireEvent.click(d.getByTestId('posture-waiver-send'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-code-error').textContent).toBe('Choose a reason code.'))
    expect(d.getByTestId('posture-waiver-text-error').textContent).toBe('The reason has 20 characters or more; it has 0.')
    expect(d.getByTestId('posture-waiver-expiry-error').textContent).toBe('Choose the day the waiver ends, from 2026-12-06 to 2027-03-05.')
    fill(d, 'fix-scheduled', REASON, '2027-03-06')
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-expiry-error').textContent).toBe('The waiver ends from 2026-12-06 to 2027-03-05; 2027-03-06 is outside.'))
    expect(d.queryByTestId('posture-waiver-code-error')).toBeNull()
    expect(server.count(ALICE.email, '/decisions', 'POST')).toBe(0)

    fireEvent.change(d.getByTestId('posture-waiver-expiry'), { target: { value: '2026-12-15' } })
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-result').textContent).toBe('Sent: the waiver cd-0000000001 is committed (commit c0ffee000000). It is listed as pending once the regions have applied the commit; a second person then gives the verdict.'))
    const post = server.requests.find((r) => r.method === 'POST')
    expect(post?.url).toBe('/api/v1/sovereigns/d1/compliance/decisions')
    server.apply()
    expect(server.held.map((h) => [h.spec.organization, h.spec.target, h.spec.reason, h.spec.expiresAt, h.spec.requestedBy.email])).toEqual([
      ['acme', { check: 'replicas', namespace: 'acme', kind: 'Deployment', name: 'web' }, { code: 'fix-scheduled', text: REASON }, '2026-12-15T00:00:00Z', ALICE.email],
    ])
  })

  it('a refusal of the API goes to its field or is one sentence, and what was typed is kept, also after the dialog is closed and opened again', async () => {
    renderHub(WL)
    let d = await openDialog()
    fill(d, 'accepted-risk', REASON, '2026-12-20')
    const cases: Array<[number, unknown, string, string]> = [
      [422, { error: 'reason-code-unknown', message: 'the reason code is one of false-positive' }, 'posture-waiver-code-error', 'catalyst-api refused it: the reason code is one of false-positive.'],
      [422, { error: 'expiry-too-far', message: 'a waiver ends at most maxDays after its request', maxDays: 7 }, 'posture-waiver-expiry-error', 'A waiver ends at most 7 days after its request.'],
      [400, { error: 'invalid-parameter', parameter: 'reason.text', message: 'the reason has 20 to 2000 characters' }, 'posture-waiver-text-error', 'catalyst-api refused it: the reason has 20 to 2000 characters.'],
      [401, { error: 'unauthorized', message: 'a session with an e-mail address is required' }, 'posture-waiver-result', 'Your session has expired: sign in again, then send once more. Nothing was changed. What you typed is kept.'],
      [503, { error: 'git-unavailable', message: 'the commit library is not configured' }, 'posture-waiver-result', 'catalyst-api refused the write: HTTP 503 git-unavailable, the commit library is not configured. Nothing was changed. What you typed is kept.'],
      [409, { error: 'duplicate', message: 'a pending waiver holds the same subjects', existing: 'cd-7' }, 'posture-waiver-result', 'A pending waiver holds the same subjects: cd-7. Nothing was sent. What you typed is kept.'],
      [403, { error: 'forbidden-scope', message: 'an Organization user requests a waiver inside its own Organization only' }, 'posture-waiver-result', 'catalyst-api refused the write: HTTP 403 forbidden-scope, an Organization user requests a waiver inside its own Organization only. Nothing was changed. What you typed is kept.'],
      [0, undefined, 'posture-waiver-result', 'The write did not reach catalyst-api (Failed to fetch). Nothing was changed. What you typed is kept.'],
    ]
    for (const [status, body, id, sentence] of cases) {
      server.failing.splice(0, 1, { end: '/decisions', method: 'POST', status, body })
      fireEvent.click(d.getByTestId('posture-waiver-send'))
      await waitFor(() => expect(d.getByTestId(id).textContent).toBe(sentence))
      expect(values(d)).toEqual(['accepted-risk', REASON, '2026-12-20'])
    }
    expect(server.count(ALICE.email, '/decisions', 'POST')).toBe(cases.length)
    // Closed and opened again: the draft is there.
    fireEvent.click(d.getByTestId('posture-waiver-cancel'))
    await waitFor(() => expect(screen.queryByTestId('posture-waiver-dialog')).toBeNull())
    d = await openDialog()
    expect(values(d)).toEqual(['accepted-risk', REASON, '2026-12-20'])
    server.failing.splice(0)
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-result').textContent?.startsWith('Sent: the waiver cd-0000000001')).toBe(true))
    fireEvent.click(d.getByTestId('posture-waiver-close'))
    // Sent: the draft is gone.
    d = await openDialog()
    expect(values(d)).toEqual(['', '', ''])
  })

  it('a model that is not read, or has no waivers block, says why and sends nothing; a check the model does not let be waived offers no request', async () => {
    server.failing.push({ end: '/k8s/compliancemodel', status: 500, body: { error: 'internal', detail: 'no answer' } })
    renderHub(WL)
    let d = await openDialog()
    expect(d.getByTestId('posture-waiver-model').textContent).toBe('The request cannot be sent: the compliance model is not read: The route answered HTTP 500 internal: no answer.')
    expect(d.getByTestId('posture-waiver-latest').textContent).toBe('Latest allowed date: not known.')
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    expect(server.count(ALICE.email, '/decisions', 'POST')).toBe(0)
    cleanup()
    server.failing.splice(0)
    server.model = { checks: MODEL_SPEC.checks }
    renderHub(WL)
    d = await openDialog()
    expect(d.getByTestId('posture-waiver-model').textContent).toBe('The request cannot be sent: the compliance model of region c1 has no waivers block, so no waiver is requested or given.')
    cleanup()
    server.model = { ...MODEL_SPEC, checks: [{ id: 'replicas', waivable: false }] }
    renderHub(WL)
    await waitFor(() => expect(waiverCell('replicas')).toBe('Not waivable'))
    expect(screen.queryByTestId('posture-request-waiver')).toBeNull()
  })

  it('a row a pending or active waiver holds names it and opens it in Decisions; a row whose last waiver ended offers a new request', async () => {
    server.add('cd-p', ALICE)
    const h = renderHub(WL)
    await waitFor(() => expect(waiverCell('replicas')).toBe('Waiver pending'))
    fireEvent.click(screen.getByTestId('posture-waiver-held'))
    await waitFor(() => expect(h.path()).toBe('/posture/decisions'))
    expect([h.search().get('open'), h.search().get('wl')]).toEqual(['cd-p', 'c1/acme/Deployment/web'])
    await waitFor(() => expect(screen.getByTestId('posture-decision-state').textContent).toBe('pending, read from region c1'))
    cleanup()
    server.held[0].spec.approvals.push({ by: { email: 'x@example.org', name: 'X' }, at: '2026-12-05T09:30:00Z', verdict: 'reject' })
    renderHub(WL)
    await waitFor(() => expect(waiverCell('replicas')).toBe('Request waiverLast waiver: rejected'))
  })
})

describe('the waiver request, pushed', () => {
  let undo: () => void
  beforeEach(() => {
    undo = FakeEventSource.install()
  })
  afterEach(() => {
    resetLiveStreams()
    undo()
  })

  it('a model that changes while the dialog is open is read again by push: a check it makes not waivable can no longer be sent, and what was typed stays', async () => {
    renderHub(WL)
    const d = await openDialog()
    fill(d, 'fix-scheduled', REASON, '2026-12-15')
    await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes('/k8s/stream') && e.url.includes('compliancemodel'))).toHaveLength(1))
    const k8s = FakeEventSource.live().find((e) => e.url.includes('/k8s/stream')) as FakeEventSource
    act(() => k8s.open())
    server.model = { ...MODEL_SPEC, checks: [{ id: 'replicas', waivable: false }] }
    act(() => k8s.emit('message', { cluster: 'c1', kind: 'compliancemodel', type: 'MODIFIED', at: '2026-12-05T10:01:00Z', object: { metadata: { name: 'default' } } }))
    await waitFor(() => expect(d.getByTestId('posture-waiver-model').textContent).toBe('The request cannot be sent: the compliance model of region c1 makes the check replicas not waivable.'))
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    expect(server.count(ALICE.email, '/decisions', 'POST')).toBe(0)
    expect(values(d)).toEqual(['fix-scheduled', REASON, '2026-12-15'])
  })
})

describe('the waiver request from Readiness (S3)', () => {
  it('a failing subject of a check offers the request for that check and subject', async () => {
    renderHub('/posture/readiness?open=replicas')
    await waitFor(() => expect(screen.getByTestId('posture-failing-subject').textContent).toBe('Deployment acme/webone replica'))
    expect(screen.getByTestId('posture-failing-waiver').textContent).toBe('Request waiver')
    fireEvent.click(screen.getByTestId('posture-request-waiver'))
    const d = within(await screen.findByTestId('posture-waiver-dialog'))
    expect(d.getByTestId('posture-waiver-about').textContent).toBe('Two replicas on Deployment acme/web. The waiver covers this workload in every region of the Sovereign, and a second person approves it.')
    await waitFor(() => expect((d.getByTestId('posture-waiver-code') as HTMLSelectElement).disabled).toBe(false))
    fill(d, 'compensating-control', REASON, '2026-12-31')
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-result').textContent?.startsWith('Sent: the waiver cd-0000000001 is committed')).toBe(true))
    server.apply()
    expect(server.held[0].spec.target).toEqual({ check: 'replicas', namespace: 'acme', kind: 'Deployment', name: 'web' })
    cleanup()
    renderHub('/posture/readiness?open=replicas')
    await waitFor(() => expect(screen.getByTestId('posture-failing-waiver').textContent).toBe('Waiver pending'))
  })
})
