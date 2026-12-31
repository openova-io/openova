/**
 * ClustersPage.test.tsx — list-page lock-in for /cloud/compute/clusters.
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
import { ClustersPage } from './ClustersPage'
import { infrastructureTopologyFixture } from '@/test/fixtures/infrastructure-topology.fixture'
import type { HierarchicalInfrastructure } from '@/lib/infrastructure.types'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'

// The fixture with no provider on its first region, and the provider shown in a detail drawer (CLD-123).
const regions = infrastructureTopologyFixture.topology.regions.map((r, i) => (i === 0 ? { ...r, provider: '' } : r))
const noProvider = { ...infrastructureTopologyFixture, topology: { ...infrastructureTopologyFixture.topology, regions } }
const named = infrastructureTopologyFixture.topology.regions[1].provider
const providerOf = (id: string) => screen.getByTestId(id).querySelector('.cloud-list-detail-row-value')?.textContent

// The admitted cluster classes the route answers (NET-328).
const classFeature = (id: string, available: boolean, reason?: string) => ({ id, title: id, available, reason })
const admittedClasses = {
  provider: 'huawei',
  classes: [
    {
      name: 'cce-standard-vpc',
      kind: 'managed-byo-cilium',
      provider: 'huawei',
      distribution: 'cce',
      mayHostControlPlane: false,
      capabilities: {},
      features: [
        classFeature('control-plane', false, 'the class file sets mayHostControlPlane to false'),
        classFeature('organization-workloads', true),
        classFeature('multi-region', false, 'mesh.cilium is false on this class'),
      ],
    },
  ],
}

function renderClusters(data: HierarchicalInfrastructure) {
  useWizardStore.setState({ ...INITIAL_WIZARD_STATE })
  globalThis.fetch = ((input: RequestInfo | URL) => {
    const url = typeof input === 'string' ? input : input.toString()
    const body = url.endsWith('/v1/sovereign/cluster-classes')
      ? admittedClasses
      : { events: [], state: undefined, done: false }
    return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(body) } as unknown as Response)
  }) as typeof fetch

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
  const clustersRoute = createRoute({
    getParentRoute: () => computeRoute,
    path: '/clusters',
    component: ClustersPage,
  })
  const tree = rootRoute.addChildren([
    cloudRoute.addChildren([computeRoute.addChildren([clustersRoute])]),
  ])
  const router = createRouter({
    routeTree: tree,
    history: createMemoryHistory({
      initialEntries: ['/provision/d-1/cloud/compute/clusters'],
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

describe('ClustersPage', () => {
  it('renders header + count badge + back link', async () => {
    renderClusters(infrastructureTopologyFixture)
    expect(await screen.findByTestId('cloud-clusters-page')).toBeTruthy()
    expect(screen.getByTestId('cloud-clusters-title').textContent).toContain('Clusters')
    expect(screen.getByTestId('cloud-clusters-count').textContent).toBe('2')
    expect(screen.getByTestId('cloud-clusters-back')).toBeTruthy()
  })

  it('renders 2 cluster rows from the fixture', async () => {
    renderClusters(infrastructureTopologyFixture)
    expect(await screen.findByTestId('cloud-clusters-row-cluster-eu-central-primary')).toBeTruthy()
    expect(screen.getByTestId('cloud-clusters-row-cluster-eu-helsinki-secondary')).toBeTruthy()
  })

  it('clicking a row opens the detail drawer', async () => {
    renderClusters(infrastructureTopologyFixture)
    fireEvent.click(await screen.findByTestId('cloud-clusters-row-cluster-eu-central-primary'))
    expect(screen.getByTestId('cloud-clusters-detail')).toBeTruthy()
    expect(screen.getByTestId('cloud-clusters-detail-body').textContent).toContain('omantel-primary')
  })

  it('clicking the close button closes the detail drawer', async () => {
    renderClusters(infrastructureTopologyFixture)
    fireEvent.click(await screen.findByTestId('cloud-clusters-row-cluster-eu-central-primary'))
    expect(screen.getByTestId('cloud-clusters-detail')).toBeTruthy()
    fireEvent.click(screen.getByTestId('cloud-clusters-detail-close'))
    expect(screen.queryByTestId('cloud-clusters-detail')).toBeNull()
  })

  it('search filters rows', async () => {
    renderClusters(infrastructureTopologyFixture)
    const search = (await screen.findByTestId('cloud-clusters-search')) as HTMLInputElement
    fireEvent.change(search, { target: { value: 'helsinki' } })
    expect(screen.queryByTestId('cloud-clusters-row-cluster-eu-central-primary')).toBeNull()
    expect(screen.getByTestId('cloud-clusters-row-cluster-eu-helsinki-secondary')).toBeTruthy()
  })

  it('empty data renders the empty state', async () => {
    const empty: HierarchicalInfrastructure = {
      cloud: [],
      topology: { pattern: 'solo', regions: [] },
      storage: { pvcs: [], buckets: [], volumes: [] },
    }
    renderClusters(empty)
    expect(await screen.findByTestId('cloud-clusters-empty')).toBeTruthy()
  })

  it('shows the version of a cluster, and unknown while the cluster reports none (CTL-616)', async () => {
    const data = structuredClone(infrastructureTopologyFixture)
    data.topology.regions[0].clusters[0].version = 'v1.99.7'
    renderClusters(data)
    const row = await screen.findByTestId('cloud-clusters-row-cluster-eu-central-primary')
    expect(row.textContent).toContain('v1.99.7')
    fireEvent.click(row)
    expect(providerOf('cloud-clusters-detail-version')).toBe('v1.99.7')
    cleanup()
    data.topology.regions[0].clusters[0].version = ''
    renderClusters(data)
    fireEvent.click(await screen.findByTestId('cloud-clusters-row-cluster-eu-central-primary'))
    expect(providerOf('cloud-clusters-detail-version')).toBe('unknown')
  })

  it('shows unknown as the provider of a region that has none, else the provider of the region (CLD-123)', async () => {
    expect(named).not.toBe('')
    renderClusters(noProvider)
    fireEvent.click(await screen.findByTestId('cloud-clusters-row-cluster-eu-central-primary'))
    expect(providerOf('cloud-clusters-detail-provider')).toBe('unknown')
    fireEvent.click(screen.getByTestId('cloud-clusters-row-cluster-eu-helsinki-secondary'))
    expect(providerOf('cloud-clusters-detail-provider')).toBe(named)
  })

  it('opens the cluster class chooser from the header; a feature the class cannot have shows with its reason (NET-328)', async () => {
    renderClusters(infrastructureTopologyFixture)
    expect(screen.queryByTestId('cloud-clusters-class')).toBeNull()
    const open = await screen.findByTestId('cloud-clusters-new-btn')
    expect(open.textContent).toBe('Cluster classes')
    fireEvent.click(open)
    const drawer = screen.getByTestId('cloud-clusters-class')
    expect(drawer.getAttribute('aria-label')).toBe('Cluster class of a region')
    expect(drawer.querySelector('.cloud-list-drawer-title')?.textContent).toBe('Cluster class of a region')
    fireEvent.click(await screen.findByTestId('cloud-clusters-class-chooser-radio-cce-standard-vpc'))
    const multi = screen.getByTestId('cloud-clusters-class-chooser-feature-multi-region')
    expect(multi.getAttribute('data-available')).toBe('false')
    expect(multi.textContent).toContain('Not available on this class: mesh.cilium is false on this class')
    fireEvent.click(screen.getByTestId('cloud-clusters-class-close'))
    expect(screen.queryByTestId('cloud-clusters-class')).toBeNull()
  })

  it('shows unknown in the provider column for a region that has none (CLD-123)', async () => {
    expect(named).not.toBe('')
    renderClusters(noProvider)
    expect((await screen.findByTestId('cloud-clusters-provider-cluster-eu-central-primary')).textContent).toBe('unknown')
    expect(screen.getByTestId('cloud-clusters-provider-cluster-eu-helsinki-secondary').textContent).toBe(named)
  })
})
