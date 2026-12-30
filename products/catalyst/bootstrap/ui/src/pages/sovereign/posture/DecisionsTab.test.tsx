/**
 * DecisionsTab.test.tsx — screen S10, Decisions (CMP-082), on the decision
 * routes as decisionServer.ts answers them, every state checked by its
 * text: the tiles and the table of each list, a list not known with its
 * reason and none only when the read returned none, the filters, the drawer
 * of each kind of session, the failure states of the verdict dialog, the one
 * table of the states of a request against what each of the two users sees
 * and may do, and the poll while the stream is not connected.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { ALICE, BOB, DecisionServer, VIEWER, type Session } from '@/test/decisionServer'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

const NOW = Date.parse('2026-12-05T10:00:00Z')
const iso = (ms: number) => new Date(NOW + ms).toISOString()
const DAY = 86_400_000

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

function renderAs(who: Session, entry: string) {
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

const text = (id: string) => screen.getByTestId(id).textContent
const value = (tile: string) => text(`posture-tile-decisions-${tile}-value`)
const keys = () => screen.queryAllByTestId('posture-decisions-table-row').map((r) => r.getAttribute('data-key'))
const cells = (key: string) => Array.from(screen.getAllByTestId('posture-decisions-table-row').find((r) => r.getAttribute('data-key') === key)?.children ?? []).map((c) => c.textContent)
const actions = () => screen.queryAllByTestId(/^posture-decision-(approve|reject|withdraw|revoke)$/).map((b) => b.textContent)
const REASON = 'fix-scheduled: A second replica ships with the next release.'

/** cd-a: Alice's pending request on web; cd-b: Bob's, approved by Alice, ending in 3 days; cd-c: Bob's, withdrawn by him; cd-d: Bob's in Organization beta, read from region c2, ending in 60 days. */
function seed() {
  server.add('cd-a', ALICE)
  server.add('cd-b', BOB, { expiresAt: iso(3 * DAY), approvals: [{ by: { email: ALICE.email, name: ALICE.name }, at: iso(-DAY), verdict: 'approve', note: 'until the release' }] })
  server.add('cd-c', BOB, { revoked: { by: { email: BOB.email, name: BOB.name }, at: iso(-DAY), note: 'fixed' } })
  server.add('cd-d', BOB, { organization: 'beta', target: { check: 'probes', namespace: 'beta' }, expiresAt: iso(60 * DAY), approvals: [{ by: { email: ALICE.email, name: ALICE.name }, at: iso(-DAY), verdict: 'approve' }] }, 'c2')
}

describe('posture hub — Decisions (S10)', () => {
  it('lists every decision with its scope, reason, requester, state, end and the region its state was read from; each tile counts its list and filters the table', async () => {
    seed()
    const h = renderAs(ALICE, '/posture/decisions')
    await waitFor(() => expect(keys()).toEqual(['cd-a', 'cd-b', 'cd-c', 'cd-d']))
    expect(text('posture-question')).toBe('What have I asked for, and what waits for me?')
    await waitFor(() => expect([value('mine'), value('waiting'), value('active'), value('expiring')]).toEqual(['1', '0', '2', '1']))
    expect(cells('cd-a')).toEqual(['Waiver', 'replicas', 'Deployment acme/web (Organization acme)', REASON, 'Alice Roe', 'pending', iso(30 * DAY), 'c1'])
    expect(cells('cd-c')[5]).toBe('withdrawn')
    expect(cells('cd-d').slice(2, 3).concat(cells('cd-d').slice(5))).toEqual(['namespace beta (Organization beta)', 'active', iso(60 * DAY), 'c2'])
    expect(text('posture-decisions-live')).toBe('Not live: the compliance stream is not connected, so the decisions are read again every minute.')

    fireEvent.click(screen.getByTestId('posture-tile-decisions-waiting'))
    await waitFor(() => expect(h.search().get('tile')).toBe('waiting'))
    expect(text('posture-decisions-table-empty')).toBe('No decision waits for your verdict.')
    fireEvent.click(screen.getByTestId('posture-tile-decisions-mine'))
    await waitFor(() => expect(keys()).toEqual(['cd-a']))
    fireEvent.click(screen.getByTestId('posture-tile-decisions-expiring'))
    await waitFor(() => expect(keys()).toEqual(['cd-b']))
    fireEvent.click(screen.getByTestId('posture-tile-decisions-expiring'))
    await waitFor(() => expect(h.search().get('tile')).toBeNull())
    expect(keys()).toEqual(['cd-a', 'cd-b', 'cd-c', 'cd-d'])
  })

  it('a filter keeps the decisions made for its scope; under a region a decision read from another is left out and counted; a filter a decision cannot answer says so', async () => {
    seed()
    renderAs(BOB, '/posture/decisions?region=c2')
    await waitFor(() => expect(keys()).toEqual(['cd-d']))
    expect(text('posture-decisions-other-region')).toBe('3 decisions are left out: catalyst-api read their state from another region than c2.')
    await waitFor(() => expect([value('mine'), value('waiting'), value('active'), value('expiring')]).toEqual(['1', '0', '1', '0']))
    cleanup()
    renderAs(BOB, '/posture/decisions?org=acme&env=acme-prod&result=fail')
    await waitFor(() => expect(keys()).toEqual(['cd-a', 'cd-b', 'cd-c']))
    expect(text('posture-decisions-filters')).toBe('The filters Environment, Result do not apply here: a decision names an Organization, a namespace and a workload.')
    expect(screen.queryByTestId('posture-decisions-other-region')).toBeNull()
    await waitFor(() => expect(value('waiting')).toBe('1'))
  })

  it('a list whose read fails is not known with the reason, one still read shows no count, and none is written only when the read returned none', async () => {
    seed()
    server.failing.push({ end: '/decisions', query: 'toDecide', status: 503, body: { error: 'not-wired', message: 'the compliance aggregator is not wired' } })
    server.pending.push('/decisions')
    renderAs(BOB, '/posture/decisions?tile=waiting')
    await waitFor(() => expect(value('waiting')).toBe('n/a'))
    expect(text('posture-tile-decisions-waiting-reason')).toBe('Not known: The route answered HTTP 503 not-wired: the compliance aggregator is not wired.')
    expect(text('posture-decisions-error')).toBe('The decisions are not known: The route answered HTTP 503 not-wired: the compliance aggregator is not wired.')
    await waitFor(() => expect(value('mine')).toBe('3'))
    expect([value('active'), value('expiring')]).toEqual(['…', '…'])
    fireEvent.click(screen.getByTestId('posture-tile-decisions-waiting'))
    await waitFor(() => expect(text('posture-decisions-table-empty')).toBe('Reading the decisions…'))
    cleanup()
    server = new DecisionServer()
    server.now = () => NOW
    renderAs(BOB, '/posture/decisions')
    await waitFor(() => expect(text('posture-decisions-table-empty')).toBe('No decision has been asked for in this Sovereign.'))
    expect([value('mine'), value('waiting'), value('active'), value('expiring')]).toEqual(['0', '0', '0', '0'])
    cleanup()
    seed()
    renderAs(BOB, '/posture/decisions?org=nobody')
    await waitFor(() => expect(text('posture-decisions-table-empty')).toBe('No decision of this list matches the filters.'))
  })

  it('the drawer shows each step with the person and the time, the state with its region, and offers each session what the API allows it', async () => {
    seed()
    renderAs(ALICE, '/posture/decisions?open=cd-a')
    await waitFor(() => expect(text('posture-decision-me')).toBe('You asked for this waiver: a second person gives its verdict.'))
    expect(actions()).toEqual(['Withdraw'])
    expect(text('posture-decision-state')).toBe('pending, read from region c1')
    await waitFor(() => expect(text('posture-decision-approvals')).toBe('0 of 1 needed by the compliance model of region c1.'))
    expect(screen.getAllByTestId('posture-decision-step').map((s) => s.textContent)).toEqual([
      `Requested by Alice Roe (alice@example.org) at ${iso(-3_600_000)}: ${REASON}. Commit not known: catalyst-api names only the latest change of a decision.`,
    ])
    cleanup()
    renderAs(BOB, '/posture/decisions?open=cd-a')
    await waitFor(() => expect(actions()).toEqual(['Approve', 'Reject', 'Revoke']))
    expect(screen.queryByTestId('posture-decision-me')).toBeNull()
    cleanup()
    renderAs(BOB, '/posture/decisions?open=cd-c')
    await waitFor(() => expect(text('posture-decision-me')).toBe('The decision is withdrawn: nothing more is done with it.'))
    expect(actions()).toEqual([])
    expect(screen.getAllByTestId('posture-decision-step').map((s) => s.textContent?.split(':')[0])).toEqual(['Requested by Bob Said (bob@example.org) at 2026-12-05T09', 'Withdrawn by Bob Said (bob@example.org) at 2026-12-04T10'])
    cleanup()
    renderAs(VIEWER, '/posture/decisions?open=cd-b')
    await waitFor(() => expect(text('posture-decision-me')).toBe('You give no verdict on this waiver: a sovereign-admin of tier admin or owner who did not ask for it does.'))
    expect(actions()).toEqual([])
    cleanup()
    // The state and the approvals of cd-d were read from region c2, whose model the cache does not hold.
    renderAs(ALICE, '/posture/decisions?open=cd-d')
    await waitFor(() => expect(text('posture-decision-approvals')).toBe('1; the number needed is not known: the compliance model of region c2 is not in the cache of catalyst-api.'))
    expect(text('posture-decision-state')).toBe('active, read from region c2')
    expect(actions()).toEqual(['Revoke'])
    cleanup()
    server.failing.push({ end: '/v1/whoami', status: 401, body: { error: 'unauthenticated' } })
    renderAs(BOB, '/posture/decisions?open=cd-a')
    await waitFor(() => expect(text('posture-decision-me')).toBe('What you may do here is not known: Your session has expired: sign in again.'))
    expect(actions()).toEqual([])
    cleanup()
    renderAs(BOB, '/posture/decisions?open=cd-zz')
    await waitFor(() => expect(text('posture-decision-missing')).toBe('The decision cd-zz is not listed: catalyst-api has not read it from any region yet, or it does not exist.'))
  })

  it('the verdict dialog: a session that expired, a write that fails, a decision someone else decided in the meantime and a note too long each say so and keep the note; a verdict sent says it is committed', async () => {
    seed()
    renderAs(BOB, '/posture/decisions?open=cd-a')
    await waitFor(() => expect(actions()).toEqual(['Approve', 'Reject', 'Revoke']))
    fireEvent.click(screen.getByTestId('posture-decision-approve'))
    const d = within(await screen.findByTestId('posture-verdict-dialog'))
    expect(screen.getByRole('heading', { name: 'Approve the waiver' }).textContent).toBe('Approve the waiver')
    const note = d.getByTestId('posture-verdict-note') as HTMLTextAreaElement
    const send = async (expected: string) => {
      fireEvent.click(d.getByTestId('posture-verdict-send'))
      await waitFor(() => expect(d.getByTestId('posture-verdict-result').textContent).toBe(expected))
      expect(note.value).toBe('Agreed until the release.')
    }
    fireEvent.change(note, { target: { value: 'Agreed until the release.' } })
    server.failing.push({ end: '/approvals', status: 401, body: { error: 'unauthorized', message: 'a session with an e-mail address is required' } })
    await send('Your session has expired: sign in again, then send once more. Nothing was changed. What you typed is kept.')
    server.failing.splice(0, 1, { end: '/approvals', status: 503, body: { error: 'git-unavailable', message: 'the commit library is not configured' } })
    await send('catalyst-api refused the write: HTTP 503 git-unavailable, the commit library is not configured. Nothing was changed. What you typed is kept.')
    server.failing.splice(0, 1, { end: '/approvals', status: 0 })
    await send('The write did not reach catalyst-api (Failed to fetch). Nothing was changed. What you typed is kept.')
    server.failing.splice(0)
    // Alice withdraws her request while Bob's dialog is open.
    expect((await server.handle(ALICE, '/api/v1/sovereigns/d1/compliance/decisions/cd-a/revocation', { method: 'POST', body: '{"note":""}' })).status).toBe(202)
    server.apply()
    await send('Someone else decided this waiver in the meantime: it is now revoked. Nothing was changed. What you typed is kept.')
    const posts = server.count(BOB.email, '/approvals', 'POST')
    fireEvent.change(note, { target: { value: 'x'.repeat(501) } })
    fireEvent.click(d.getByTestId('posture-verdict-send'))
    await waitFor(() => expect(d.getByTestId('posture-verdict-result').textContent).toBe('The note has at most 500 characters; it has 501. Nothing was sent.'))
    expect(server.count(BOB.email, '/approvals', 'POST')).toBe(posts)
    cleanup()
    server.add('cd-e', ALICE, { target: { check: 'probes', namespace: 'acme', kind: 'Deployment', name: 'web' } })
    renderAs(BOB, '/posture/decisions?open=cd-e')
    await waitFor(() => expect(actions()).toEqual(['Approve', 'Reject', 'Revoke']))
    fireEvent.click(screen.getByTestId('posture-decision-reject'))
    const r = within(await screen.findByTestId('posture-verdict-dialog'))
    fireEvent.click(r.getByTestId('posture-verdict-send'))
    await waitFor(() => expect(r.getByTestId('posture-verdict-result').textContent).toBe('Rejected: commit c0ffee000000. The state on this screen changes once the regions have applied the commit.'))
    expect(server.requests.filter((q) => q.method === 'POST').map((q) => q.url.split('/').slice(-2).join('/'))).toEqual(['cd-a/approvals', 'cd-a/approvals', 'cd-a/approvals', 'cd-a/revocation', 'cd-a/approvals', 'cd-e/approvals'])
  })
})

/**
 * The one table of the states of a request (the ticket's field 3): what the
 * requester (Alice) and the approver (Bob) each see and may do. A cell the
 * ticket does not decide is "not allowed": no action.
 */
const STATES: Array<{ state: string; setup: () => void; alice: { sees: string; may: string[] }; bob: { sees: string; may: string[] } }> = [
  { state: 'pending', setup: () => void server.add('cd-1', ALICE), alice: { sees: 'pending, read from region c1', may: ['Withdraw'] }, bob: { sees: 'pending, read from region c1', may: ['Approve', 'Reject', 'Revoke'] } },
  { state: 'approved', setup: () => void server.add('cd-1', ALICE, { approvals: [{ by: { email: BOB.email, name: BOB.name }, at: iso(-60_000), verdict: 'approve' }] }), alice: { sees: 'active, read from region c1', may: ['Revoke'] }, bob: { sees: 'active, read from region c1', may: ['Revoke'] } },
  { state: 'refused', setup: () => void server.add('cd-1', ALICE, { approvals: [{ by: { email: BOB.email, name: BOB.name }, at: iso(-60_000), verdict: 'reject' }] }), alice: { sees: 'rejected, read from region c1', may: [] }, bob: { sees: 'rejected, read from region c1', may: [] } },
  { state: 'expired', setup: () => void server.add('cd-1', ALICE, { expiresAt: iso(-60_000) }), alice: { sees: 'expired, read from region c1', may: [] }, bob: { sees: 'expired, read from region c1', may: [] } },
  { state: 'withdrawn', setup: () => void server.add('cd-1', ALICE, { revoked: { by: { email: ALICE.email, name: ALICE.name }, at: iso(-60_000) } }), alice: { sees: 'withdrawn, read from region c1', may: [] }, bob: { sees: 'withdrawn, read from region c1', may: [] } },
  { state: 'revoked by an approver', setup: () => void server.add('cd-1', ALICE, { revoked: { by: { email: BOB.email, name: BOB.name }, at: iso(-60_000) } }), alice: { sees: 'revoked, read from region c1', may: [] }, bob: { sees: 'revoked, read from region c1', may: [] } },
]

describe('the states of a request against what each of the two users sees and may do', () => {
  it.each(STATES)('$state', async ({ setup, alice, bob }) => {
    setup()
    for (const [who, want] of [[ALICE, alice], [BOB, bob]] as const) {
      renderAs(who, '/posture/decisions?open=cd-1')
      await waitFor(() => expect(text('posture-decision-state')).toBe(want.sees))
      await waitFor(() => expect(actions()).toEqual(want.may))
      cleanup()
    }
  })

  it('drafted, refused by validation, sent, and the requester approving its own request: the requester sees the dialog or a refusal, the approver sees nothing until the regions applied it', async () => {
    renderAs(ALICE, '/posture?wl=c1/acme/Deployment/web')
    fireEvent.click(await screen.findByTestId('posture-request-waiver'))
    const d = within(await screen.findByTestId('posture-waiver-dialog'))
    await waitFor(() => expect((d.getByTestId('posture-waiver-code') as HTMLSelectElement).disabled).toBe(false))
    // Drafted: what is typed stays; Send request and Cancel are offered.
    fireEvent.change(d.getByTestId('posture-waiver-text'), { target: { value: 'too short' } })
    expect([d.getByTestId('posture-waiver-send').textContent, d.getByTestId('posture-waiver-cancel').textContent]).toEqual(['Send request', 'Cancel'])
    // Refused by validation: each field says why, and nothing is sent.
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-text-error').textContent).toBe('The reason has 20 characters or more; it has 9.'))
    expect(d.getByTestId('posture-waiver-code-error').textContent).toBe('Choose a reason code.')
    expect(d.getByTestId('posture-waiver-expiry-error').textContent).toBe('Choose the day the waiver ends, from 2026-12-06 to 2027-03-05.')
    expect(server.count(ALICE.email, '/decisions', 'POST')).toBe(0)
    // Sent: committed, not listed for either user until the regions applied it.
    fireEvent.change(d.getByTestId('posture-waiver-code'), { target: { value: 'accepted-risk' } })
    fireEvent.change(d.getByTestId('posture-waiver-text'), { target: { value: 'The risk is accepted for one week.' } })
    fireEvent.change(d.getByTestId('posture-waiver-expiry'), { target: { value: '2026-12-12' } })
    fireEvent.click(d.getByTestId('posture-waiver-send'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-result').textContent).toBe('Sent: the waiver cd-0000000001 is committed (commit c0ffee000000). It is listed as pending once the regions have applied the commit; a second person then gives the verdict.'))
    cleanup()
    renderAs(BOB, '/posture/decisions')
    await waitFor(() => expect(text('posture-decisions-table-empty')).toBe('No decision has been asked for in this Sovereign.'))
    cleanup()
    // Applied: pending. The requester is offered no verdict, and the API refuses one that reaches it.
    server.apply()
    renderAs(ALICE, '/posture/decisions?open=cd-0000000001')
    await waitFor(() => expect(text('posture-decision-me')).toBe('You asked for this waiver: a second person gives its verdict.'))
    expect(actions()).toEqual(['Withdraw'])
    const refused = await server.handle(ALICE, '/api/v1/sovereigns/d1/compliance/decisions/cd-0000000001/approvals', { method: 'POST', body: '{"verdict":"approve","note":""}' })
    expect([refused.status, ((await refused.json()) as { error: string }).error]).toEqual([403, 'self-approval'])
    expect(server.apply()).toBe(0)
  })
})

describe('posture hub — Decisions, pushed', () => {
  let undo: () => void
  beforeEach(() => {
    undo = FakeEventSource.install()
  })
  afterEach(() => {
    resetLiveStreams()
    undo()
  })
  const advance = async (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)))

  it('while the compliance stream is not connected the lists are read again every minute and the screen says so; once it opens they are read once and then only on a frame', async () => {
    seed()
    renderAs(BOB, '/posture/decisions')
    await waitFor(() => expect(keys()).toEqual(['cd-a', 'cd-b', 'cd-c', 'cd-d']))
    expect(text('posture-decisions-live')).toBe('Not live: the compliance stream is not connected, so the decisions are read again every minute.')
    const reads = server.count(BOB.email, '/decisions')
    await advance(60_000)
    await waitFor(() => expect(server.count(BOB.email, '/decisions')).toBe(reads + 3))
    const es = FakeEventSource.live().find((e) => e.url.includes('/compliance/stream')) as FakeEventSource
    act(() => es.open())
    await waitFor(() => expect(screen.queryByTestId('posture-decisions-live')).toBeNull())
    await advance(1000)
    const open = server.count(BOB.email, '/decisions')
    await advance(180_000)
    expect(server.count(BOB.email, '/decisions')).toBe(open)
    server.add('cd-f', ALICE, { target: { check: 'requests', namespace: 'acme', kind: 'Deployment', name: 'web' } })
    server.push()
    await waitFor(() => expect(keys()).toEqual(['cd-a', 'cd-b', 'cd-c', 'cd-d', 'cd-f']))
    expect(server.count(BOB.email, '/decisions')).toBe(open + 3)
    await waitFor(() => expect(value('waiting')).toBe('2'))
  })
})
