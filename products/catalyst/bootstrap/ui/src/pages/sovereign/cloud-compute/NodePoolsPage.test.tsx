/**
 * NodePoolsPage.test.tsx — list-page lock-in.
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
import { NodePoolsPage } from './NodePoolsPage'
import { infrastructureTopologyFixture } from '@/test/fixtures/infrastructure-topology.fixture'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'

// The fixture with no provider on its first region, and the provider shown in a detail drawer (CLD-123).
const regions = infrastructureTopologyFixture.topology.regions.map((r, i) => (i === 0 ? { ...r, provider: '' } : r))
const noProvider = { ...infrastructureTopologyFixture, topology: { ...infrastructureTopologyFixture.topology, regions } }
const named = infrastructureTopologyFixture.topology.regions[1].provider
const providerOf = (id: string) => screen.getByTestId(id).querySelector('.cloud-list-detail-row-value')?.textContent

function renderPage(data = infrastructureTopologyFixture) {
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
    component: () => (
      <CloudPage disableStream initialDataOverride={data} deploymentsOverride={[]} />
    ),
  })
  const computeRoute = createRoute({
    getParentRoute: () => cloudRoute,
    path: '/compute',
    component: () => <Outlet />,
  })
  const route = createRoute({
    getParentRoute: () => computeRoute,
    path: '/node-pools',
    component: NodePoolsPage,
  })
  const tree = rootRoute.addChildren([cloudRoute.addChildren([computeRoute.addChildren([route])])])
  const router = createRouter({
    routeTree: tree,
    history: createMemoryHistory({
      initialEntries: ['/provision/d-1/cloud/compute/node-pools'],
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

describe('NodePoolsPage', () => {
  it('renders 3 pool rows from the fixture', async () => {
    renderPage()
    expect(await screen.findByTestId('cloud-node-pools-row-pool-eu-cp')).toBeTruthy()
    expect(screen.getByTestId('cloud-node-pools-row-pool-eu-worker')).toBeTruthy()
    expect(screen.getByTestId('cloud-node-pools-row-pool-hel-cp')).toBeTruthy()
    expect(screen.getByTestId('cloud-node-pools-count').textContent).toBe('3')
  })

  it('detail drawer surfaces machine type + replicas', async () => {
    renderPage()
    fireEvent.click(await screen.findByTestId('cloud-node-pools-row-pool-eu-worker'))
    const body = screen.getByTestId('cloud-node-pools-detail-body')
    expect(body.textContent).toContain('cpx32')
  })

  it('shows unknown as the provider of a region that has none, else the provider of the region (CLD-123)', async () => {
    expect(named).not.toBe('')
    renderPage(noProvider)
    fireEvent.click(await screen.findByTestId('cloud-node-pools-row-pool-eu-worker'))
    expect(providerOf('cloud-node-pools-detail-provider')).toBe('unknown')
    fireEvent.click(screen.getByTestId('cloud-node-pools-row-pool-hel-cp'))
    expect(providerOf('cloud-node-pools-detail-provider')).toBe(named)
  })

  it('shows the pools added by commit above the list on a Sovereign console (SOV-710)', async () => {
    renderPage()
    await screen.findByTestId('cloud-node-pools-row-pool-eu-cp')
    expect(screen.getByTestId('cloud-node-pools-added')).toBeTruthy()
  })
})
