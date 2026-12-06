/**
 * twoUsers.test.tsx — the waiver flow of two users by push (CMP-082). Each
 * session is its own module graph, as a second browser is: its own identity
 * on every request, its own connection to the compliance stream. Alice
 * requests a waiver on the workload view, Bob finds it under "Waiting for
 * me" and approves it, and Alice's open page shows the check waived: each
 * screen changes on a pushed frame, never by a reload or a timed request. A
 * write the API refuses changes nothing and pushes no frame, and the other
 * session then reads nothing.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/react'
import { FakeEventSource } from '@/test/fakeEventSource'
import { ALICE, BOB, DecisionServer, type Session } from '@/test/decisionServer'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

let server: DecisionServer
let undo: () => void
const resets: Array<() => void> = []

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  undo = FakeEventSource.install()
  server = new DecisionServer()
  sessionStorage.clear()
})
afterEach(() => {
  cleanup()
  for (const r of resets.splice(0)) r()
  undo()
  vi.useRealTimers()
  vi.doUnmock('@/shared/lib/authedFetch')
  vi.unstubAllGlobals()
})

/** A session: a module graph of its own whose requests carry the identity of who, rendered at entry. */
async function open(who: Session, entry: string) {
  vi.resetModules()
  vi.doMock('@/shared/lib/authedFetch', () => ({ authedFetch: (input: RequestInfo | URL, init?: RequestInit) => server.handle(who, input, init) }))
  const { PostureLayout } = await import('./PostureLayout')
  const { resetLiveStreams } = await import('@/lib/liveStream')
  const { QueryClient, QueryClientProvider } = await import('@tanstack/react-query')
  const { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } = await import('@tanstack/react-router')
  resets.push(resetLiveStreams)
  const root = createRootRoute({ component: () => <Outlet /> })
  const tabs = ['overview', 'readiness', 'decisions'] as const
  const routes = tabs.map((t) => createRoute({ getParentRoute: () => root, path: t === 'overview' ? '/posture' : `/posture/${t}`, component: () => <PostureLayout tab={t} /> }))
  const router = createRouter({ routeTree: root.addChildren(routes), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  const container = document.body.appendChild(document.createElement('div'))
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
    { container },
  )
  const page = within(container)
  // A dialog renders in a portal: the one of this session is the one whose about-line or action names what it acts on.
  return { page, router, search: () => new URLSearchParams(router.state.location.searchStr) }
}

/**
 * The bound of every wait of this test on a screen change. It is only an upper limit: a wait ends the moment the
 * change is on the screen (milliseconds on a quiet machine). The default of 1 s, and vitest's default of 5 s for the
 * whole test (two sessions, each importing its own module graph), are both met by a busy machine (6 December: "Test
 * timed out in 5000ms" on three pull requests that do not touch this test).
 */
const EVENT = { timeout: 30_000 }
const advance = async (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)))
/** Opens every compliance stream of both sessions; returns how many are open. */
const openStreams = async (n: number) => {
  await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes('/compliance/stream'))).toHaveLength(n), EVENT)
  act(() => FakeEventSource.live().forEach((e) => e.open()))
}
const cellOf = (page: { getAllByTestId: (id: string) => HTMLElement[] }, table: string, key: string, col: string) =>
  page.getAllByTestId(`${table}-row`).find((r) => r.getAttribute('data-key') === key)?.querySelector(`[data-col="${col}"]`)?.textContent
const dialog = (id: string) => document.querySelector(`[data-testid="${id}"]`) as HTMLElement

describe('the waiver flow of two users, by push (CMP-G10 in the browser)', () => {
  it('Alice requests on the workload, Bob approves under Waiting for me, and each screen changes on a pushed frame without a reload; a refused write pushes nothing', { timeout: 60_000 }, async () => {
    const alice = await open(ALICE, '/posture?wl=c1/acme/Deployment/web')
    await waitFor(() => expect(cellOf(alice.page, 'posture-checks-of-workload', 'replicas', 'result')).toBe('fail'), EVENT)
    const bob = await open(BOB, '/posture/decisions?tile=waiting')
    await waitFor(() => expect(bob.page.getByTestId('posture-tile-decisions-waiting-value').textContent).toBe('0'), EVENT)
    expect(bob.page.getByTestId('posture-decisions-table-empty').textContent).toBe('No decision waits for your verdict.')
    await openStreams(2)
    await advance(1000)

    // Three minutes with both streams open: no timed request of either session.
    const before = server.requests.length
    await advance(180_000)
    expect(server.requests.length).toBe(before)

    // Alice asks: the dialog sends one request, and nothing changes on either screen until the regions applied it.
    fireEvent.click(within(alice.page.getAllByTestId('posture-checks-of-workload-row').find((r) => r.getAttribute('data-key') === 'replicas') as HTMLElement).getByText('Request waiver'))
    await waitFor(() => expect(dialog('posture-waiver-model').textContent).toBe('The reason codes and the longest waiver are those of the compliance model of region c1, which judges the request; it needs 1 approval by another person.'), EVENT)
    const d = within(dialog('posture-waiver-dialog'))
    fireEvent.change(d.getByTestId('posture-waiver-code'), { target: { value: 'fix-scheduled' } })
    fireEvent.change(d.getByTestId('posture-waiver-text'), { target: { value: 'The second replica ships with release 4.2.' } })
    fireEvent.change(d.getByTestId('posture-waiver-expiry'), { target: { value: new Date(Date.now() + 10 * 86_400_000).toISOString().slice(0, 10) } })
    fireEvent.click(d.getByText('Send request'))
    await waitFor(() => expect(d.getByTestId('posture-waiver-result').textContent).toMatch(/^Sent: the waiver cd-0000000001 is committed \(commit c0ffee000000\)\. It is listed as pending once the regions have applied the commit/), EVENT)
    fireEvent.click(d.getByTestId('posture-waiver-close'))
    const bobReads = server.count(BOB.email, '/decisions')
    await advance(1000)
    expect(server.count(BOB.email, '/decisions')).toBe(bobReads)

    // The regions apply it: one frame, and both screens change without a reload.
    expect(server.apply()).toBe(1)
    await waitFor(() => expect(bob.page.getByTestId('posture-tile-decisions-waiting-value').textContent).toBe('1'), EVENT)
    await waitFor(() => expect(cellOf(bob.page, 'posture-decisions-table', 'cd-0000000001', 'state')).toBe('pending'), EVENT)
    await waitFor(() => expect(cellOf(alice.page, 'posture-checks-of-workload', 'replicas', 'waiver')).toBe('Waiver pending'), EVENT)
    expect(cellOf(alice.page, 'posture-checks-of-workload', 'replicas', 'result')).toBe('fail')

    // A write the API refuses changes nothing: Alice approving her own request is refused, and no frame reaches Bob.
    const reads = server.requests.filter((r) => r.who === BOB.email).length
    const refused = await server.handle(ALICE, '/api/v1/sovereigns/d1/compliance/decisions/cd-0000000001/approvals', { method: 'POST', body: JSON.stringify({ verdict: 'approve', note: '' }) })
    expect(refused.status).toBe(403)
    expect(server.apply()).toBe(0)
    await advance(1000)
    expect(server.requests.filter((r) => r.who === BOB.email).length).toBe(reads)

    // Bob approves from the drawer.
    fireEvent.click(bob.page.getAllByTestId('posture-decisions-table-row')[0])
    await waitFor(() => expect(bob.search().get('open')).toBe('cd-0000000001'), EVENT)
    await waitFor(() => expect(bob.page.getByTestId('posture-decision-approve').textContent).toBe('Approve'), EVENT)
    fireEvent.click(bob.page.getByTestId('posture-decision-approve'))
    const v = within(dialog('posture-verdict-dialog'))
    fireEvent.change(v.getByTestId('posture-verdict-note'), { target: { value: 'Agreed until 4.2.' } })
    fireEvent.click(v.getByTestId('posture-verdict-send'))
    await waitFor(() => expect(v.getByTestId('posture-verdict-result').textContent).toMatch(/^Approved: commit c0ffee000000\. The state on this screen changes once the regions have applied the commit\.$/), EVENT)
    fireEvent.click(v.getByTestId('posture-verdict-close'))

    // Applied: Alice's open page shows the check waived, without a reload.
    const aliceAddress = alice.router.state.location.href
    expect(server.apply()).toBe(1)
    await waitFor(() => expect(cellOf(alice.page, 'posture-checks-of-workload', 'replicas', 'result')).toBe('waived'), EVENT)
    expect(cellOf(alice.page, 'posture-checks-of-workload', 'replicas', 'waiver')).toBe('Waiver active')
    expect(alice.router.state.location.href).toBe(aliceAddress)
    await waitFor(() => expect(bob.page.getByTestId('posture-tile-decisions-waiting-value').textContent).toBe('0'), EVENT)
    expect(bob.page.getByTestId('posture-decision-state').textContent).toBe('active, read from region c1')
    expect(server.frames).toBe(2)
  })
})
