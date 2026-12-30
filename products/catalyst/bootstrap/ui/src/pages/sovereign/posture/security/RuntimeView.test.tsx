/**
 * RuntimeView.test.tsx — screen S5, Security › Runtime (CMP-101), on route
 * R13 as the API answers it: the tiles each counted from the rows, a tile
 * that filters, the regions not delivered named with their sentence, a row
 * that opens its last events, the sensor that stopped reporting, an answer
 * that is not known, and a Sovereign whose API does not serve the route.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from '../PostureLayout'
import { installFetch } from '../fixture'
import type { RuntimeAnswer, RuntimeRow } from '../api'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

const ago = (ms: number) => new Date(Date.now() - ms).toISOString()
const HOUR = 3_600_000

const row = (kind: string, name: string, rule: string, priority: string, state: 'open' | 'expected', events: Array<[number, string]>): RuntimeRow => ({
  rule, priority, state, subject: { cluster: 'c1', namespace: 'acme', kind, name }, organization: 'acme', runsAs: 'root', events: events.length + 5,
  firstSeen: ago(72 * HOUR), lastSeen: ago(events[0][0]),
  last: events.map(([age, proc]) => ({ time: ago(age), procName: proc, evtType: 'execve', fdName: proc === 'cat' ? '/etc/shadow' : '' })),
  unattributed: false,
})

const ANSWER: RuntimeAnswer = {
  items: [
    row('Pod', 'shadow-reader', 'Read sensitive file untrusted', 'warning', 'open', [[HOUR, 'cat']]),
    row('Deployment', 'web', 'Terminal shell in container', 'notice', 'expected', [[2 * HOUR, 'bash'], [30 * HOUR, 'sh']]),
  ],
  known: true,
  reason: '',
  sensor: { reporting: true, lastEvent: ago(HOUR) },
  notDelivered: ['c2'],
}

let asked: string[]
let answer: { status: number; body: unknown }
beforeEach(() => {
  asked = installFetch()
  answer = { status: 200, body: ANSWER }
  const fixture = globalThis.fetch
  vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    if (!u.pathname.endsWith('/compliance/runtime')) return fixture(input)
    asked.push(u.pathname + u.search)
    return new Response(JSON.stringify(answer.body), { status: answer.status, headers: { 'Content-Type': 'application/json' } })
  })
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderRuntime(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const routes = [
    createRoute({ getParentRoute: () => root, path: '/posture', component: () => <PostureLayout tab="overview" /> }),
    createRoute({ getParentRoute: () => root, path: '/posture/security/runtime', component: () => <PostureLayout tab="runtime" /> }),
  ]
  const router = createRouter({ routeTree: root.addChildren(routes), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return { router, search: () => new URLSearchParams(router.state.location.searchStr), path: () => router.state.location.pathname }
}

const value = (tile: string) => screen.getByTestId(`posture-tile-${tile}-value`).textContent
const keys = () => screen.queryAllByTestId('posture-runtime-findings-row').map((r) => r.getAttribute('data-key'))

describe('posture hub — Security › Runtime (S5)', () => {
  it('counts each tile from the rows of route R13 and names every region not delivered with its sentence', async () => {
    renderRuntime('/posture/security/runtime')
    await waitFor(() => expect(keys()).toEqual(['c1/acme/Pod/shadow-reader|Read sensitive file untrusted', 'c1/acme/Deployment/web|Terminal shell in container']))
    // One open finding; two events of the last 24 hours (the shell's event of 30 hours ago is not one); one workload with an open finding.
    expect([value('runtime-open'), value('runtime-events'), value('runtime-workloads'), value('runtime-sensor'), value('runtime-not-delivered')]).toEqual(['1', '2', '1', 'reporting', '1'])
    expect(screen.getByTestId('posture-runtime-region').textContent).toBe('c2: Runtime detections are not delivered from this region.')
    expect(screen.getByTestId('posture-question').textContent).toBe('What happened inside containers?')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/runtime')
  })

  it('the tile Needs a decision sets tile=open and keeps the open findings; a second click clears it', async () => {
    const h = renderRuntime('/posture/security/runtime')
    await waitFor(() => expect(keys()).toHaveLength(2))
    fireEvent.click(screen.getByTestId('posture-tile-runtime-open'))
    await waitFor(() => expect(h.search().get('tile')).toBe('open'))
    expect(keys()).toEqual(['c1/acme/Pod/shadow-reader|Read sensitive file untrusted'])
    fireEvent.click(screen.getByTestId('posture-tile-runtime-open'))
    await waitFor(() => expect(h.search().get('tile')).toBeNull())
    expect(keys()).toHaveLength(2)
  })

  it('a row opens its last events with the kept fields, and the address restores the drawer', async () => {
    const h = renderRuntime('/posture/security/runtime')
    await waitFor(() => expect(keys()).toHaveLength(2))
    fireEvent.click(screen.getAllByTestId('posture-runtime-findings-row')[1])
    await waitFor(() => expect(h.search().get('open')).toBe('c1/acme/Deployment/web|Terminal shell in container'))
    const events = () => screen.getAllByTestId('posture-runtime-event').map((r) => Array.from(r.children).slice(1).map((c) => c.textContent).join(' '))
    expect(events()).toEqual(['bash execve —', 'sh execve —'])
    const address = h.router.state.location.href
    cleanup()
    renderRuntime(address)
    await waitFor(() => expect(events()).toEqual(['bash execve —', 'sh execve —']))
  })

  it('a sensor that stopped reporting reads not reporting with the reason', async () => {
    answer = { status: 200, body: { ...ANSWER, sensor: { reporting: false, lastEvent: ago(30 * HOUR) } } }
    renderRuntime('/posture/security/runtime')
    await waitFor(() => expect(value('runtime-sensor')).toBe('not reporting'))
    expect(screen.getByTestId('posture-tile-runtime-sensor-reason').textContent).toBe('The runtime sensor has not reported in 24 hours.')
  })

  it('an answer that is not known reads so with its reason, counts nothing and marks a finding whose workload is not known', async () => {
    const gone = { ...row('Pod', 'web-7d9f-x2', 'Read sensitive file untrusted', 'warning', 'open', [[HOUR, 'cat']]), unattributed: true }
    answer = { status: 200, body: { ...ANSWER, items: [gone], known: false, reason: 'the runtime detections are not read: nats: connection closed' } }
    renderRuntime('/posture/security/runtime')
    await waitFor(() => expect(screen.getByTestId('posture-runtime-unknown').textContent).toBe('Runtime detections are not known now: the runtime detections are not read: nats: connection closed. The rows below are those known last.'))
    expect([value('runtime-open'), value('runtime-events'), value('runtime-workloads')]).toEqual(['n/a', 'n/a', 'n/a'])
    expect(screen.getByTestId('posture-tile-runtime-open-reason').textContent).toBe('Not known: the runtime detections are not read: nats: connection closed')
    expect(screen.getByTestId('posture-runtime-findings').textContent).toContain('Pod acme/web-7d9f-x2 (workload not known)')
    cleanup() // the tile of the Overview reads the same answer: no count either
    renderRuntime('/posture')
    await waitFor(() => expect(value('runtime')).toBe('n/a'))
    expect(screen.getByTestId('posture-tile-runtime-reason').textContent).toBe('Not known: the runtime detections are not read: nats: connection closed')
  })

  it('a Sovereign whose API does not serve route R13 reads so, and the tab is reached from the tab bar', async () => {
    answer = { status: 404, body: { error: '', detail: '' } }
    const h = renderRuntime('/posture')
    fireEvent.click(await screen.findByTestId('posture-tab-runtime'))
    await waitFor(() => expect(h.path()).toBe('/posture/security/runtime'))
    await waitFor(() => expect(screen.getByTestId('posture-error').textContent).toBe('The API of this Sovereign does not serve this view.'))
  })
})
