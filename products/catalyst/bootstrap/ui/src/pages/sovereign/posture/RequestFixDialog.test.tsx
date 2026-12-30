/**
 * RequestFixDialog.test.tsx — the remediation request (CMP-085) from a
 * failing row of the workload view (S2) and in Decisions (S10), on
 * decisionServer.ts, every state checked by its rendered text: the dialog
 * names the workload, the finding and the day; the request sent with its
 * due instant; each refusal of the API (a day the server's clock reads as
 * past while the browser's does not, a session that may not request, a
 * request that holds the subjects already, a finding gone meanwhile) shown
 * as the server's sentence with what was typed kept; a row a request holds;
 * open, overdue and resolved (measured gone, opened again, by hand) with
 * what each session may do.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { ALICE, BOB, DecisionServer, VIEWER, type Session } from '@/test/decisionServer'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

const NOW = Date.parse('2026-12-05T10:00:00Z')
const HOUR = 3_600_000
const iso = (ms: number) => new Date(NOW + ms).toISOString()
const WL = '/posture?wl=c1/acme/Deployment/web'
const REASON = 'Scale web to two replicas in the next release.'
const KEPT = ' Nothing was changed. What you typed is kept.'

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

function renderHub(who: Session, entry: string) {
  server.install(who)
  const root = createRootRoute({ component: () => <Outlet /> })
  const routes = (['overview', 'decisions'] as const).map((t) => createRoute({ getParentRoute: () => root, path: t === 'overview' ? '/posture' : `/posture/${t}`, component: () => <PostureLayout tab={t} /> }))
  const router = createRouter({ routeTree: root.addChildren(routes), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return { search: () => new URLSearchParams(router.state.location.searchStr), path: () => router.state.location.pathname }
}

const cell = (check: string, col: string) => screen.getAllByTestId('posture-checks-of-workload-row').find((r) => r.getAttribute('data-key') === check)?.querySelector(`[data-col="${col}"]`)?.textContent
const text = (id: string) => screen.getByTestId(id).textContent
const actions = () => screen.queryAllByTestId(/^posture-decision-(approve|reject|withdraw|revoke|resolve)$/).map((b) => b.textContent)
const row = (key: string) => Array.from(screen.getAllByTestId('posture-decisions-table-row').find((r) => r.getAttribute('data-key') === key)?.children ?? []).map((c) => c.textContent)

/** Opens the dialog of the failing row replicas. */
async function openDialog() {
  await waitFor(() => expect(cell('replicas', 'request')).toBe('Request fix'))
  fireEvent.click(screen.getByTestId('posture-request-fix'))
  return within(await screen.findByTestId('posture-fix-dialog'))
}

/** A remediation request already applied: Alice's on replicas of web, due as given. */
const fix = (name: string, dueAt: string, by: Session = ALICE) =>
  server.add(name, by, { decision: 'remediate', expiresAt: undefined, dueAt, reason: { code: 'remediation', text: REASON } })

describe('the remediation request from the workload view (S2)', () => {
  it('names the workload, the finding and the day, refuses a reason too short before sending, and sends the request due at the end of the day in UTC', async () => {
    renderHub(ALICE, WL)
    await waitFor(() => expect(cell('probes', 'request')).toBe('—'))
    expect(cell('hpa', 'request')).toBe('—')
    const d = await openDialog()
    expect(screen.getByRole('heading', { name: 'Request a fix' }).textContent).toBe('Request a fix')
    expect(d.getByTestId('posture-fix-about').textContent).toBe('Two replicas on Deployment acme/web: one replica.')
    expect((d.getByTestId('posture-fix-due') as HTMLInputElement).value).toBe('2026-12-19')
    expect((d.getByTestId('posture-fix-due') as HTMLInputElement).min).toBe('2026-12-05')
    expect(d.getByTestId('posture-fix-due-line').textContent).toBe(
      'The request on Deployment acme/web is overdue from 2026-12-19 23:59:59 UTC by the clock of catalyst-api. It is resolved when the finding is measured gone in region c1, or by a person with a reason.',
    )
    // The reason is the fix the check gives, 12 characters: too short to send.
    expect((d.getByTestId('posture-fix-text') as HTMLTextAreaElement).value).toBe('fix replicas')
    fireEvent.click(d.getByTestId('posture-fix-send'))
    await waitFor(() => expect(d.getByTestId('posture-fix-text-error').textContent).toBe('The reason has 20 characters or more; it has 12.'))
    fireEvent.change(d.getByTestId('posture-fix-text'), { target: { value: REASON } })
    fireEvent.change(d.getByTestId('posture-fix-due'), { target: { value: '2026-12-04' } })
    fireEvent.click(d.getByTestId('posture-fix-send'))
    await waitFor(() => expect(d.getByTestId('posture-fix-due-error').textContent).toBe('The fix is due today (2026-12-05) or later; 2026-12-04 is past.'))
    expect(d.queryByTestId('posture-fix-text-error')).toBeNull()
    expect(server.count(ALICE.email, '/decisions', 'POST')).toBe(0)

    // Today is the earliest day: due at its last second, later than the server's now.
    fireEvent.change(d.getByTestId('posture-fix-due'), { target: { value: '2026-12-05' } })
    fireEvent.click(d.getByTestId('posture-fix-send'))
    await waitFor(() =>
      expect(d.getByTestId('posture-fix-result').textContent).toBe(
        'Sent: the remediation request cd-0000000001 is committed (commit c0ffee000000), due on 2026-12-05. It is listed as open once the regions have applied the commit.',
      ),
    )
    expect(server.requests.find((r) => r.method === 'POST')?.url).toBe('/api/v1/sovereigns/d1/compliance/decisions')
    server.apply()
    expect(server.held.map((h) => [h.spec.decision, h.spec.organization, h.spec.target, h.spec.reason, h.spec.dueAt, h.spec.expiresAt, h.spec.approvals, h.spec.requestedBy.email])).toEqual([
      ['remediate', 'acme', { check: 'replicas', namespace: 'acme', kind: 'Deployment', name: 'web' }, { code: 'remediation', text: REASON }, '2026-12-05T23:59:59Z', undefined, [], ALICE.email],
    ])
  })

  it("the server's clock decides the day: a day the browser reads as future and the server as past is refused with the server's sentence, as is every other refusal, and what was typed is kept", async () => {
    renderHub(ALICE, WL)
    const d = await openDialog()
    fireEvent.change(d.getByTestId('posture-fix-text'), { target: { value: REASON } })
    const send = async (sentence: string) => {
      fireEvent.click(d.getByTestId('posture-fix-send'))
      await waitFor(() => expect(d.getByTestId('posture-fix-result').textContent).toBe(sentence))
      expect([(d.getByTestId('posture-fix-text') as HTMLTextAreaElement).value, (d.getByTestId('posture-fix-due') as HTMLInputElement).value]).toEqual([REASON, '2026-12-19'])
    }
    // The server's clock is a day past the day chosen; the browser's is 2026-12-05.
    server.now = () => Date.parse('2026-12-20T00:00:00.400Z')
    await send(`catalyst-api refused it: dueAt is later than now (2026-12-20T00:00:00Z on the server's clock, UTC).${KEPT}`)
    server.now = () => NOW
    // Bob asks for the same fix while Alice's dialog is open.
    expect((await server.handle(BOB, '/api/v1/sovereigns/d1/compliance/decisions', { method: 'POST', body: JSON.stringify({ decision: 'remediate', organization: 'acme',
      target: { check: 'replicas', namespace: 'acme', kind: 'Deployment', name: 'web' }, reason: { code: 'remediation', text: REASON }, dueAt: '2026-12-10T23:59:59Z' }) })).status).toBe(202)
    server.apply()
    await send(`catalyst-api refused it: an open remediation request holds the same subjects.${KEPT}`)
    // The finding is measured gone meanwhile.
    server.fixed.add('replicas')
    await send(`catalyst-api refused it: no workload inside the target fails or warns on the check replicas in c1.${KEPT}`)
    server.failing.push({ end: '/decisions', method: 'POST', status: 0 })
    await send('The write did not reach catalyst-api (Failed to fetch). Nothing was changed. What you typed is kept.')
    expect(server.count(ALICE.email, '/decisions', 'POST')).toBe(4)
    expect(server.held.map((h) => h.spec.requestedBy.email)).toEqual([BOB.email])
  })

  it('a session that may not request a fix is offered the request and the server refuses it with its sentence', async () => {
    renderHub(VIEWER, WL)
    const d = await openDialog()
    fireEvent.change(d.getByTestId('posture-fix-text'), { target: { value: REASON } })
    fireEvent.click(d.getByTestId('posture-fix-send'))
    await waitFor(() =>
      expect(d.getByTestId('posture-fix-result').textContent).toBe(
        `catalyst-api refused it: a fix is requested by a sovereign-admin of tier admin or owner, or by an Organization admin inside its own Organization.${KEPT}`,
      ),
    )
    expect(server.held).toEqual([])
  })

  it('a row an open or overdue request holds names it with its due day and opens it in Decisions; the waiver of the row is not held by it', async () => {
    fix('cd-f', iso(5 * 24 * HOUR))
    const h = renderHub(ALICE, WL)
    await waitFor(() => expect(cell('replicas', 'request')).toBe('Fix open, due 2026-12-10'))
    expect(cell('replicas', 'waiver')).toBe('Request waiver')
    expect(screen.queryByTestId('posture-request-fix')).toBeNull()
    fireEvent.click(screen.getByTestId('posture-fix-held'))
    await waitFor(() => expect(h.path()).toBe('/posture/decisions'))
    expect(h.search().get('open')).toBe('cd-f')
    await waitFor(() => expect(text('posture-decision-state')).toBe('open, read from region c1'))
    expect(text('posture-decision-end')).toBe(`${iso(5 * 24 * HOUR)} (UTC, by the clock of catalyst-api)`)
    expect(text('posture-decision-approvals')).toBe('None apply: a remediation request takes no verdict.')
    cleanup()
    server.now = () => NOW + 6 * 24 * HOUR
    renderHub(ALICE, WL)
    await waitFor(() => expect(cell('replicas', 'request')).toBe('Fix overdue, due 2026-12-10'))
    cleanup()
    server.fixed.add('replicas')
    renderHub(ALICE, WL)
    await waitFor(() => expect(cell('replicas', 'result')).toBe('pass'))
    expect(cell('replicas', 'request')).toBe('—')
  })
})

describe('the remediation request in Decisions (S10)', () => {
  it('an overdue request is listed with its due instant and counted by Overdue fixes; measured gone it is resolved, and it opens again when the finding returns', async () => {
    fix('cd-f', iso(-HOUR))
    server.add('cd-w', BOB)
    renderHub(ALICE, '/posture/decisions')
    await waitFor(() => expect(row('cd-f')).toEqual(['Remediation request', 'replicas', 'Deployment acme/web (Organization acme)', `remediation: ${REASON}`, 'Alice Roe', 'overdue', iso(-HOUR), 'c1']))
    expect(row('cd-w')[0]).toBe('Waiver')
    await waitFor(() => expect(text('posture-tile-decisions-overdue-value')).toBe('1'))
    expect(text('posture-tile-decisions-overdue').includes('Overdue fixes')).toBe(true)
    expect(text('posture-tile-decisions-active-value')).toBe('0')
    cleanup()
    server.fixed.add('replicas')
    renderHub(ALICE, '/posture/decisions?open=cd-f')
    await waitFor(() => expect(text('posture-decision-state')).toBe('resolved: the finding is measured gone in region c1; the request opens again if it returns'))
    expect(text('posture-decision-me')).toBe('The fix is measured: the request opens again if the finding returns.')
    expect(actions()).toEqual([])
    await waitFor(() => expect(text('posture-tile-decisions-overdue-value')).toBe('0'))
    cleanup()
    server.fixed.delete('replicas')
    renderHub(ALICE, '/posture/decisions?open=cd-f')
    await waitFor(() => expect(text('posture-decision-state')).toBe(`overdue since ${iso(-HOUR)} by the clock of catalyst-api, read from region c1`))
    expect(actions()).toEqual(['Mark resolved'])
  })

  it('the requester or an approver marks it resolved with a reason; a reason too short is not sent, a request resolved meanwhile is refused with the sentence of the server, and a viewer is offered nothing', async () => {
    fix('cd-f', iso(2 * HOUR), BOB)
    renderHub(VIEWER, '/posture/decisions?open=cd-f')
    await waitFor(() => expect(text('posture-decision-me')).toBe('A remediation request is resolved by hand by its requester or by a sovereign-admin of tier admin or owner.'))
    expect(actions()).toEqual([])
    cleanup()
    renderHub(ALICE, '/posture/decisions?open=cd-f')
    await waitFor(() => expect(actions()).toEqual(['Mark resolved']))
    fireEvent.click(screen.getByTestId('posture-decision-resolve'))
    const d = within(await screen.findByTestId('posture-verdict-dialog'))
    expect(screen.getByRole('heading', { name: 'Mark the fix resolved' }).textContent).toBe('Mark the fix resolved')
    const note = d.getByTestId('posture-verdict-note') as HTMLTextAreaElement
    fireEvent.change(note, { target: { value: 'fixed' } })
    fireEvent.click(d.getByTestId('posture-verdict-send'))
    await waitFor(() => expect(d.getByTestId('posture-verdict-result').textContent).toBe('The reason has 20 characters or more; it has 5. Nothing was sent.'))
    expect(server.count(ALICE.email, '/revocation', 'POST')).toBe(0)
    const why = 'Replaced by the new web Deployment in release 4.2.'
    fireEvent.change(note, { target: { value: why } })
    // Bob resolves it by hand while Alice's dialog is open.
    expect((await server.handle(BOB, '/api/v1/sovereigns/d1/compliance/decisions/cd-f/revocation', { method: 'POST', body: JSON.stringify({ note: 'The workload is decommissioned.' }) })).status).toBe(202)
    server.apply()
    fireEvent.click(d.getByTestId('posture-verdict-send'))
    await waitFor(() => expect(d.getByTestId('posture-verdict-result').textContent).toBe(`catalyst-api refused it: the remediation request is resolved by hand already.${KEPT}`))
    expect(note.value).toBe(why)
    cleanup()
    server.held[0].spec.revoked = null
    renderHub(ALICE, '/posture/decisions?open=cd-f')
    await waitFor(() => expect(actions()).toEqual(['Mark resolved']))
    fireEvent.click(screen.getByTestId('posture-decision-resolve'))
    const r = within(await screen.findByTestId('posture-verdict-dialog'))
    fireEvent.change(r.getByTestId('posture-verdict-note'), { target: { value: why } })
    fireEvent.click(r.getByTestId('posture-verdict-send'))
    await waitFor(() => expect(r.getByTestId('posture-verdict-result').textContent).toBe('Resolved: commit c0ffee000000. The state on this screen changes once the regions have applied the commit.'))
    server.apply()
    cleanup()
    renderHub(BOB, '/posture/decisions?open=cd-f')
    await waitFor(() => expect(text('posture-decision-state')).toBe('resolved by hand, read from region c1'))
    expect(screen.getAllByTestId('posture-decision-step').map((s) => s.textContent?.split(' at ')[0])).toEqual(['Requested by Bob Said (bob@example.org)', 'Resolved by hand by Alice Roe (alice@example.org)'])
    expect(text('posture-decision-me')).toBe('The decision is resolved: nothing more is done with it.')
    expect(actions()).toEqual([])
  })
})
