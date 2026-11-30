/**
 * VClustersPage.test.tsx — list-page lock-in.
 */

import { describe, it, expect, afterEach, beforeEach } from 'vitest'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  RouterProvider,
  createRouter,
  createRootRoute,
  createRoute,
  createMemoryHistory,
  Outlet,
} from '@tanstack/react-router'

import { CloudPage } from '../CloudPage'
import { VClustersPage } from './VClustersPage'
import { infrastructureTopologyFixture } from '@/test/fixtures/infrastructure-topology.fixture'
import type { HierarchicalInfrastructure } from '@/lib/infrastructure.types'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'

// The fixture with no provider on its first region, and the provider shown in a detail drawer (CLD-123).
const regions = infrastructureTopologyFixture.topology.regions.map((r, i) => (i === 0 ? { ...r, provider: '' } : r))
const noProvider = { ...infrastructureTopologyFixture, topology: { ...infrastructureTopologyFixture.topology, regions } }
const named = infrastructureTopologyFixture.topology.regions[1].provider
const providerOf = (id: string) => screen.getByTestId(id).querySelector('.cloud-list-detail-row-value')?.textContent

function renderPage(data: HierarchicalInfrastructure) {
  useWizardStore.setState({ ...INITIAL_WIZARD_STATE })
  globalThis.fetch = (() =>
    Promise.resolve({
      ok: true,
      json: () => Promise.resolve({ events: [], state: undefined, done: false }),
    } as unknown as Response)) as typeof fetch

  const rootRoute = createRootRoute({ component: () => <Outlet /> })
  const cloudRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId/cloud',
    component: () => <CloudPage disableStream initialDataOverride={data} deploymentsOverride={[]} />,
  })
  const computeRoute = createRoute({
    getParentRoute: () => cloudRoute,
    path: '/compute',
    component: () => <Outlet />,
  })
  const route = createRoute({
    getParentRoute: () => computeRoute,
    path: '/vclusters',
    component: VClustersPage,
  })
  const tree = rootRoute.addChildren([cloudRoute.addChildren([computeRoute.addChildren([route])])])
  const router = createRouter({
    routeTree: tree,
    history: createMemoryHistory({
      initialEntries: ['/provision/d-1/cloud/compute/vclusters'],
    }),
  })
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  if (typeof window !== 'undefined') window.localStorage.clear()
})
afterEach(() => cleanup())

describe('VClustersPage', () => {
  it('renders 4 vCluster rows from the fixture', async () => {
    renderPage(infrastructureTopologyFixture)
    expect(await screen.findByTestId('cloud-vclusters-row-vc-eu-central-dmz')).toBeTruthy()
    expect(screen.getByTestId('cloud-vclusters-row-vc-eu-central-rtz')).toBeTruthy()
    expect(screen.getByTestId('cloud-vclusters-row-vc-eu-central-mgmt')).toBeTruthy()
    expect(screen.getByTestId('cloud-vclusters-row-vc-hel-rtz')).toBeTruthy()
    expect(screen.getByTestId('cloud-vclusters-count').textContent).toBe('4')
  })

  it('clicking a row opens the detail drawer with parent cluster info', async () => {
    renderPage(infrastructureTopologyFixture)
    fireEvent.click(await screen.findByTestId('cloud-vclusters-row-vc-eu-central-dmz'))
    const body = screen.getByTestId('cloud-vclusters-detail-body')
    expect(body.textContent).toContain('omantel-primary')
    expect(body.textContent).toContain('dmz')
  })

  it('says one virtual cluster per Organization and shows the Organization column', async () => {
    renderPage(infrastructureTopologyFixture)
    const header = await screen.findByTestId('cloud-vclusters-header')
    expect(header.textContent).toContain('One virtual cluster per Organization.')
    expect(header.textContent).not.toMatch(/DMZ|RTZ|MGMT/)
    expect(screen.getByTestId('cloud-vclusters-th-organization').textContent).toContain('Organization')
    expect(screen.queryByTestId('cloud-vclusters-th-isolation')).toBeNull()
    fireEvent.click(screen.getByTestId('cloud-vclusters-row-vc-hel-rtz'))
    const body = screen.getByTestId('cloud-vclusters-detail-body')
    expect(body.textContent).toContain('Organization')
    expect(body.textContent).not.toContain('Isolation')
  })

  it('shows unknown as the provider of a region that has none, else the provider of the region (CLD-123)', async () => {
    expect(named).not.toBe('')
    renderPage(noProvider)
    fireEvent.click(await screen.findByTestId('cloud-vclusters-row-vc-eu-central-dmz'))
    expect(providerOf('cloud-vclusters-detail-provider')).toBe('unknown')
    fireEvent.click(screen.getByTestId('cloud-vclusters-row-vc-hel-rtz'))
    expect(providerOf('cloud-vclusters-detail-provider')).toBe(named)
  })
})
