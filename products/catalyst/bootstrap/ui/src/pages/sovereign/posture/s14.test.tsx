/**
 * s14.test.tsx — the Compliance tabs of an Application and of a resource
 * (CMP-052) read the posture routes: the Application its scope's posture
 * (R1) and failing findings (R3), the resource itself as a subject (R5) in
 * the cluster that R1 reports.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import type { ReactNode } from 'react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'
import { ComplianceTab } from '@/pages/sovereign/AppDetail/ComplianceTab'
import { ResourceComplianceTab } from '@/pages/sovereign/cloud-list/ResourceComplianceTab'
import { installFetch, WEB } from './fixture'

vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

let asked: string[]
beforeEach(() => {
  asked = installFetch()
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function mount(node: ReactNode) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const page = createRoute({ getParentRoute: () => root, path: '/', component: () => node })
  const any = ['/posture', '/cloud/resource/$kind/$ns/$name/$tab'].map((path) => createRoute({ getParentRoute: () => root, path, component: () => null }))
  const router = createRouter({ routeTree: root.addChildren([page, ...any]), history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

describe('Application › Compliance', () => {
  it('reads the posture and the failing findings of the scope <organization>/<application>', async () => {
    mount(<ComplianceTab sovereignId="d1" applicationName="web" application={{ data: { namespace: 'acme' }, error: null }} />)
    await waitFor(() => expect(screen.getByTestId('app-compliance-score').getAttribute('data-score')).toBe('71'))
    await waitFor(() => expect(screen.getAllByTestId('app-compliance-failing-row')).toHaveLength(1))
    expect(screen.getByTestId('app-compliance-failing-row').textContent).toBe('Deployment acme/webreplicasone replicafix replicasOrganization')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/posture?scope=application&scopeId=acme%2Fweb')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/findings?scope=application&scopeId=acme%2Fweb&result=fail&limit=100')
    expect(screen.getByTestId('app-compliance-hub').getAttribute('href')).toBe('/posture?org=acme&app=web')
  })

  it('reads nothing while the Organization of the Application is not known', async () => {
    mount(<ComplianceTab sovereignId="d1" applicationName="web" application={{ error: null }} />)
    await screen.findByTestId('app-compliance-tab')
    expect(asked.filter((u) => u.includes('/compliance/'))).toEqual([])
  })

  it('a failed read of the Application says so and reads nothing', async () => {
    mount(<ComplianceTab sovereignId="d1" applicationName="web" application={{ error: new Error('getApplication: HTTP 502') }} />)
    expect((await screen.findByTestId('app-compliance-error')).textContent).toBe('The Application is not read (getApplication: HTTP 502), so neither is its posture.')
    expect(asked.filter((u) => u.includes('/compliance/'))).toEqual([])
  })

  it('an Application the Sovereign does not know (404) is unknown, not a platform Application', async () => {
    mount(<ComplianceTab sovereignId="d1" applicationName="web" application={{ data: null, error: null }} />)
    expect((await screen.findByTestId('app-compliance-error')).textContent).toBe('This Sovereign has no Application “web”, so there is no posture to read.')
    expect(asked.filter((u) => u.includes('/compliance/'))).toEqual([])
  })

  it('a failed read of the failing checks (R3) says so', async () => {
    asked = installFetch({ failing: ['/findings'] })
    mount(<ComplianceTab sovereignId="d1" applicationName="web" application={{ data: { namespace: 'acme' }, error: null }} />)
    expect((await screen.findByTestId('app-compliance-failing-error')).textContent).toBe('The failing checks are not read: The route answered HTTP 500 internal: no answer.')
    expect(screen.queryByTestId('app-compliance-failing')).toBeNull()
  })
})

describe('Resource › Compliance', () => {
  it('reads the resource as a subject of the cluster R1 reports, one row per check of the model', async () => {
    mount(<ResourceComplianceTab sovereignId="d1" kind="deployment" ns="acme" name="web" />)
    await waitFor(() => expect(screen.getAllByTestId('resource-compliance-check')).toHaveLength(WEB.findings.length))
    expect(screen.getAllByTestId('resource-compliance-check').map((r) => `${r.getAttribute('data-check')}:${r.getAttribute('data-result')}`)).toEqual(WEB.findings.map((f) => `${f.check}:${f.result}`))
    expect(screen.getByTestId('resource-compliance-score').getAttribute('data-score')).toBe('62')
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/subjects/c1/acme/deployment/web')
    expect(screen.getByTestId('resource-detail-compliance-drilldown').getAttribute('href')).toBe('/posture?wl=c1%2Facme%2Fdeployment%2Fweb')
  })

  it('a resource that is not a subject says so', async () => {
    mount(<ResourceComplianceTab sovereignId="d1" kind="pod" ns="acme" name="web-1" />)
    await waitFor(() => expect(screen.getByTestId('resource-compliance-error').textContent).toBe('This pod is not a subject of the compliance model: a Pod that a workload owns is judged with that workload.'))
  })
})
