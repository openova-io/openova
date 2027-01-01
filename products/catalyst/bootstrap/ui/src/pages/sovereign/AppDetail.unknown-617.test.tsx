/**
 * AppDetail.unknown-617.test.tsx: the page takes a value away and says that it
 * is not known; a call that failed is shown as failed (CTL-617).
 */
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'
import {
  RouterProvider,
  createRouter,
  createRootRoute,
  createRoute,
  createMemoryHistory,
  Outlet,
} from '@tanstack/react-router'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import * as catalogApi from '@/lib/catalog.api'
import * as infrastructureTypes from '@/lib/infrastructure.types'
import { AppDetail } from './AppDetail'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'

function renderDetail(componentId = 'test') {
  const rootRoute = createRootRoute({ component: () => <Outlet /> })
  const detailRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId/app/$componentId',
    component: () => <AppDetail disableStream />,
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([detailRoute]),
    history: createMemoryHistory({ initialEntries: [`/provision/d-1/app/${componentId}`] }),
  })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

type Detail = Awaited<ReturnType<typeof catalogApi.getApplication>>

beforeEach(() => {
  useWizardStore.setState({ ...INITIAL_WIZARD_STATE })
  globalThis.fetch = (() =>
    Promise.resolve({
      ok: true,
      json: () => Promise.resolve({ events: [], state: undefined, done: false }),
    } as unknown as Response)) as typeof fetch
})

afterEach(() => {
  vi.restoreAllMocks()
  cleanup()
})

const answer = (over: Record<string, unknown> = {}) =>
  ({ name: 'test', blueprint: 'bp-wordpress', conditions: [], ...over }) as unknown as Detail

describe('AppDetail without a source', () => {
  it('a failed detail call is shown as failed, not as "App not found"', async () => {
    vi.spyOn(catalogApi, 'getApplication').mockRejectedValue(new Error('HTTP 503'))
    renderDetail()
    const failed = await screen.findByTestId('sov-app-load-failed', {}, { timeout: 8000 })
    expect(failed.textContent).toContain('not known')
    expect(failed.textContent).toContain('HTTP 503')
    expect(screen.queryByTestId('sov-app-not-found')).toBeNull()
  }, 12000)

  it('an answered 404 still reads "App not found"', async () => {
    vi.spyOn(catalogApi, 'getApplication').mockResolvedValue(null as unknown as Detail)
    renderDetail()
    expect(await screen.findByTestId('sov-app-not-found')).toBeTruthy()
    expect(screen.queryByTestId('sov-app-load-failed')).toBeNull()
  })

  it('a component of the wizard with a failed detail call claims no source and no empty dependencies', async () => {
    vi.spyOn(catalogApi, 'getApplication').mockRejectedValue(new Error('HTTP 503'))
    renderDetail('bp-cilium')
    const failed = await screen.findByTestId('sov-app-detail-failed', {}, { timeout: 8000 })
    expect(failed.textContent).toContain('HTTP 503')
    expect(screen.getByTestId('app-detail-source').textContent).toBe('source: not known')
    fireEvent.click(screen.getByTestId('app-tab-dependencies'))
    await screen.findByTestId('app-tab-dependencies-panel')
    expect(screen.queryByTestId('sov-app-dependencies-empty')).toBeNull()
  }, 12000)

  it('a namespace nobody reported is not "default", and nothing is listed from it', async () => {
    vi.spyOn(catalogApi, 'getApplication').mockResolvedValue(answer())
    renderDetail()
    expect((await screen.findByTestId('app-detail-overview-namespace')).textContent).toBe('not known')
    expect(screen.getByTestId('app-detail-namespace').textContent).toBe('namespace not known')
    fireEvent.click(screen.getByTestId('app-tab-resources'))
    expect((await screen.findByTestId('sov-app-namespace-unknown')).textContent).toContain('not known')
  })

  it('names no primary region that the API did not report', async () => {
    vi.spyOn(catalogApi, 'getApplication').mockResolvedValue(
      answer({ namespace: 'acme', regions: ['region-a', 'region-b'] }),
    )
    renderDetail()
    expect(await screen.findByTestId('app-detail-overview-region-region-a')).toBeTruthy()
    expect(screen.queryByTestId('app-detail-overview-primary-region')).toBeNull()
  })

  it('a failed topology call does not turn the regions of the app into the inventory', async () => {
    vi.spyOn(catalogApi, 'getApplication').mockResolvedValue(
      answer({ namespace: 'acme', regions: ['region-a'] }),
    )
    vi.spyOn(infrastructureTypes, 'getHierarchicalInfrastructure').mockRejectedValue(new Error('HTTP 502'))
    renderDetail()
    expect(await screen.findByText(/regions of this Sovereign are not known: HTTP 502/)).toBeTruthy()
    expect(screen.queryByTestId('app-detail-region-known-region-a')).toBeNull()
  })
})
