/**
 * hub.test.tsx — the posture hub (CMP-052) on the routes of fixture.ts: the
 * tiles of the Overview each from their route, a tile that filters, a
 * workload that opens with one row per check, the axes of the posture card,
 * Readiness, the filter bar, and the address that restores the view.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { PostureLayout } from './PostureLayout'
import { CHECKS, installFetch, manySubjects, WEB } from './fixture'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

let asked: string[]
beforeEach(() => {
  asked = installFetch()
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderHub(entry: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const routes = [
    createRoute({ getParentRoute: () => root, path: '/posture', component: () => <PostureLayout tab="overview" /> }),
    createRoute({ getParentRoute: () => root, path: '/posture/readiness', component: () => <PostureLayout tab="readiness" /> }),
    createRoute({ getParentRoute: () => root, path: '/cloud/resource/$kind/$ns/$name/$tab', component: () => null }),
  ]
  const router = createRouter({ routeTree: root.addChildren(routes), history: createMemoryHistory({ initialEntries: [entry] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return {
    router,
    search: () => new URLSearchParams(router.state.location.searchStr),
    path: () => router.state.location.pathname,
  }
}

const value = (tile: string) => screen.getByTestId(`posture-tile-${tile}-value`).textContent
const keys = (table: string) => screen.queryAllByTestId(`${table}-row`).map((r) => r.getAttribute('data-key'))

describe('posture hub — Overview (S1)', () => {
  it('reads each tile from its route, and writes n/a with the reason of a view the API does not serve or a kind not read', async () => {
    renderHub('/posture')
    await waitFor(() => expect(value('waivers')).toBe('1'))
    await waitFor(() => expect(value('posture')).toBe('71'))
    expect([value('workloads'), value('mandatory'), value('critical-overdue'), value('decisions')]).toEqual(['3', '1', '2', '1'])
    expect(screen.getByTestId('posture-tile-posture').textContent).toContain('level L3')
    await waitFor(() => expect(value('runtime')).toBe('n/a'))
    expect(screen.getByTestId('posture-tile-runtime-reason').textContent).toBe('The API of this Sovereign does not serve this view.')
    expect(value('backups')).toBe('n/a')
    expect(screen.getByTestId('posture-tile-backups-reason').textContent).toBe('The kinds of the backup tool are not read yet: schedule.')
    expect(keys('posture-workloads')).toEqual(['c1/acme/Deployment/web', 'c1/acme/StatefulSet/db', 'c1/kube-system/Deployment/coredns'])
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/posture')
    expect(screen.getByTestId('posture-question').textContent).toBe('How ready and how secure is this scope, and where is the biggest gap?')
  })

  it('the tile Mandatory checks failing sets tile= and keeps the workloads with one; a second click clears it', async () => {
    const h = renderHub('/posture')
    await waitFor(() => expect(keys('posture-workloads')).toHaveLength(3))
    fireEvent.click(screen.getByTestId('posture-tile-mandatory'))
    await waitFor(() => expect(h.search().get('tile')).toBe('mandatory'))
    expect(keys('posture-workloads')).toEqual(['c1/acme/Deployment/web'])
    expect(screen.getByTestId('posture-tile-mandatory').getAttribute('aria-pressed')).toBe('true')
    fireEvent.click(screen.getByTestId('posture-tile-mandatory'))
    await waitFor(() => expect(h.search().get('tile')).toBeNull())
    expect(keys('posture-workloads')).toHaveLength(3)
  })

  it('the posture card: an axis not measured reads n/a with its reason, the biggest gap names the check and its fix, an axis opens its checks', async () => {
    const h = renderHub('/posture')
    await waitFor(() => expect(screen.getByTestId('posture-axis-runtime').textContent).toContain('n/aNo runtime data.'))
    expect(screen.getByTestId('posture-axis-exposure').textContent).toContain('Biggest gap: No node port, 8 weight lost. Fix: use a gateway route (Organization).')
    expect(screen.getByTestId('posture-axis-exposure').textContent).toContain('Sovereign 50')
    fireEvent.click(screen.getByTestId('posture-axis-reliability'))
    await waitFor(() => expect(h.path()).toBe('/posture/readiness'))
    expect(h.search().get('axis')).toBe('reliability')
    await waitFor(() => expect(keys('posture-readiness-checks')).toEqual(['replicas', 'probes']))
  })
})

describe('posture hub — a workload (S2) and the address', () => {
  it('a workload opens with one row per check of the model, a row opens its finding, and the address restores the view', async () => {
    const h = renderHub('/posture?tile=mandatory')
    await waitFor(() => expect(keys('posture-workloads')).toEqual(['c1/acme/Deployment/web']))
    fireEvent.click(screen.getAllByTestId('posture-workloads-row')[0])
    await waitFor(() => expect(h.search().get('wl')).toBe('c1/acme/Deployment/web'))
    await waitFor(() => expect(keys('posture-checks-of-workload')).toEqual(WEB.findings.map((f) => f.check)))
    expect(screen.getByTestId('posture-question').textContent).toBe('Why does this workload score what it scores?')
    expect([value('score'), value('failing'), value('waived'), value('not-measured')]).toEqual(['62', '1', '0', '1'])
    const nodeport = screen.getAllByTestId('posture-checks-of-workload-row').find((r) => r.getAttribute('data-key') === 'nodeport') as HTMLElement
    expect(within(nodeport).getByText('enforce')).toBeTruthy()
    fireEvent.click(screen.getAllByTestId('posture-checks-of-workload-row')[0])
    await waitFor(() => expect(h.search().get('open')).toBe('replicas'))
    expect(screen.getByTestId('posture-finding').textContent).toContain('one replica')
    expect(screen.getByTestId('posture-evidence').getAttribute('href')).toBe('/cloud/resource/policyreport/acme/r/yaml')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/subjects/c1/acme/Deployment/web')

    const address = h.router.state.location.href
    cleanup()
    renderHub(address)
    await waitFor(() => expect(keys('posture-checks-of-workload')).toEqual(WEB.findings.map((f) => f.check)))
    expect(screen.getByTestId('posture-workload').getAttribute('data-wl')).toBe('c1/acme/Deployment/web')
    expect(screen.getByTestId('posture-finding').textContent).toContain('one replica')
    expect(screen.getByTestId('posture-filter-wl').textContent).toContain('c1/acme/Deployment/web')
  })
})

describe('posture hub — Readiness (S3) and the filter bar', () => {
  it('lists the axes of the group run and their checks; a check opens its failing subjects, and a subject opens it in the hub', async () => {
    const h = renderHub('/posture/readiness')
    await waitFor(() => expect(keys('posture-readiness-checks')).toEqual(['replicas', 'probes', 'requests', 'hpa']))
    expect(screen.getByTestId('posture-readiness-axes').textContent).toBe('Reliability83L4Capacity100L5')
    expect([value('checks-failing'), value('subjects-failing'), value('subjects')]).toEqual(['1', '2', '3'])
    const replicas = screen.getAllByTestId('posture-readiness-checks-row')[0]
    expect(replicas.querySelector('[data-col="fix"]')?.textContent).toBe(CHECKS[0].remediation)
    fireEvent.click(replicas)
    await waitFor(() => expect(screen.getAllByTestId('posture-failing-subject')).toHaveLength(1))
    expect(screen.getByTestId('posture-failing-subject').textContent).toBe('Deployment acme/webone replica')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/findings?check=replicas&result=fail&limit=100')
    fireEvent.click(within(screen.getByTestId('posture-failing-subject')).getByRole('button'))
    await waitFor(() => expect(h.path()).toBe('/posture'))
    expect(h.search().get('wl')).toBe('c1/acme/Deployment/web')
  })

  it('an Organization of the bar narrows every read to its scope, and the address keeps it; a namespace chosen after an Application leaves both, an Application row chosen in a namespace leaves it', async () => {
    const h = renderHub('/posture')
    await waitFor(() => expect(screen.getByTestId('posture-filter-org').querySelectorAll('option')).toHaveLength(2))
    await waitFor(() => expect(value('runtime')).toBe('n/a'))
    const before = asked.length
    fireEvent.change(screen.getByTestId('posture-filter-org'), { target: { value: 'acme' } })
    await waitFor(() => expect(h.search().get('org')).toBe('acme'))
    // Every read of the scope is asked again, of the Organization: a read left on the Sovereign scope is missing here.
    const acme = (path: string, more = '') => `/api/v1/sovereigns/d1/compliance${path}?scope=organization&scopeId=acme${more}`
    const reads = [acme('/checks'), acme('/posture'), acme('/resilience', '&view=schedules'), acme('/runtime', '&state=open'), acme('/subjects', '&limit=100'), acme('/vulnerabilities', '&view=workloads&limit=1')]
    await waitFor(() => expect([...new Set(asked.slice(before))].sort()).toEqual(reads))

    // An Application, then a namespace: every read is of the namespace, and the bar shows no Application or Organization beside it.
    const posture = (scope: string, id: string) => `/api/v1/sovereigns/d1/compliance/posture?scope=${scope}&scopeId=${encodeURIComponent(id)}&region=c1`
    const shown = (f: string) => (screen.getByTestId(`posture-filter-${f}`) as HTMLSelectElement).value
    fireEvent.change(screen.getByTestId('posture-filter-app'), { target: { value: 'acme/web' } })
    await waitFor(() => expect(h.search().get('app')).toBe('web'))
    fireEvent.change(screen.getByTestId('posture-filter-ns'), { target: { value: 'c1/kube-system' } })
    await waitFor(() => expect(h.search().get('ns')).toBe('kube-system'))
    expect([h.search().get('org'), h.search().get('app'), h.search().get('region')]).toEqual([null, null, 'c1'])
    expect([shown('org'), shown('app'), shown('ns')]).toEqual(['', '', 'c1/kube-system'])
    await waitFor(() => expect(asked).toContain(posture('namespace', 'c1/kube-system')))
    await waitFor(() => expect(keys('posture-workloads')).toEqual(['c1/kube-system/Deployment/coredns']))

    // In a namespace, a row of the Applications view makes that Application the scope and leaves the namespace.
    fireEvent.change(screen.getByTestId('posture-filter-ns'), { target: { value: 'c1/acme' } })
    await waitFor(() => expect(h.search().get('ns')).toBe('acme'))
    fireEvent.click(screen.getByTestId('posture-view-applications'))
    await waitFor(() => expect(keys('posture-applications')).toEqual(['acme/web', 'acme/db']))
    fireEvent.click(screen.getAllByTestId('posture-applications-row')[0])
    await waitFor(() => expect(h.search().get('app')).toBe('web'))
    expect([h.search().get('org'), h.search().get('ns'), h.search().get('view')]).toEqual(['acme', null, null])
    expect([shown('app'), shown('ns')]).toEqual(['acme/web', ''])
    await waitFor(() => expect(asked).toContain(posture('application', 'acme/web')))
  })

  it('a namespace whose cluster no read names says why it is not read, instead of waiting for ever', async () => {
    asked = installFetch({ failing: ['/subjects'] })
    renderHub('/posture?ns=acme')
    expect((await screen.findByTestId('posture-scope-error')).textContent).toBe('The namespace acme is not read: The route answered HTTP 500 internal: no answer.')
    expect(screen.queryByTestId('posture-overview')).toBeNull()
  })
})

describe('posture hub — more than one page of subjects', () => {
  const groups = { applications: ['acme/early', 'acme/late'], namespaces: ['c1/early', 'c1/late'] }

  it.each(['applications', 'namespaces', 'map'] as const)('the variant %s is built from every page of the subjects: a workload of page 2 is in it', async (view) => {
    asked = installFetch({ subjects: manySubjects(150), pageSize: 100 })
    renderHub(`/posture?view=${view}`)
    if (view === 'map') {
      await waitFor(() => expect(screen.getAllByTestId('posture-map-box')).toHaveLength(150))
      expect(screen.getAllByTestId('posture-map-box').map((b) => b.getAttribute('data-key'))).toContain('c1/late/Deployment/w149')
    } else {
      await waitFor(() => expect(keys(`posture-${view}`)).toEqual(groups[view]))
      const row = screen.getAllByTestId(`posture-${view}-row`)[1]
      expect(row.querySelector('[data-col="workloads"]')?.textContent).toBe('50')
    }
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/subjects?cursor=100&limit=500')
  })

  it('a sort of the Workloads table is asked of the subjects route with its direction, and the page keeps the order of the answer', async () => {
    const h = renderHub('/posture')
    await waitFor(() => expect(keys('posture-workloads')).toHaveLength(3))
    expect(screen.queryByTestId('posture-workloads-sort-runtime')).toBeNull()
    fireEvent.click(screen.getByTestId('posture-workloads-sort-score'))
    await waitFor(() => expect(h.search().get('sort')).toBe('score'))
    fireEvent.click(screen.getByTestId('posture-workloads-sort-score'))
    await waitFor(() => expect(h.search().get('sort')).toBe('-score'))
    await waitFor(() => expect(asked).toContain('/api/v1/sovereigns/d1/compliance/subjects?sort=-score&limit=100'))
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/subjects?sort=score&limit=100')
    await waitFor(() => expect(keys('posture-workloads')).toEqual(['c1/acme/Deployment/web', 'c1/acme/StatefulSet/db', 'c1/kube-system/Deployment/coredns']))
    expect(screen.getByTestId('posture-workloads-sort-score').textContent).toBe('Score ▼')
  })

  it('choosing a variant keeps the page of the Workloads table', async () => {
    asked = installFetch({ subjects: manySubjects(150), pageSize: 100 })
    const h = renderHub('/posture')
    await waitFor(() => expect(keys('posture-workloads')).toHaveLength(100))
    fireEvent.click(screen.getByTestId('posture-workloads-next'))
    await waitFor(() => expect(keys('posture-workloads')[0]).toBe('c1/late/Deployment/w100'))
    fireEvent.click(screen.getByTestId('posture-view-map'))
    await waitFor(() => expect(screen.getAllByTestId('posture-map-box')).toHaveLength(150))
    expect((h.router.state.location.search as Record<string, unknown>).page).toBe('100')
    fireEvent.click(screen.getByTestId('posture-view-workloads'))
    await waitFor(() => expect(keys('posture-workloads')[0]).toBe('c1/late/Deployment/w100'))
    expect(keys('posture-workloads')).toHaveLength(50)
  })

  it('the Backups tile writes no count of schedules while its read is in flight', async () => {
    asked = installFetch({ pending: ['/resilience'] })
    renderHub('/posture')
    await waitFor(() => expect(value('posture')).toBe('71'))
    expect(value('backups')).toBe('…')
    expect(screen.getByTestId('posture-tile-backups').textContent).not.toContain('schedules')
  })
})
