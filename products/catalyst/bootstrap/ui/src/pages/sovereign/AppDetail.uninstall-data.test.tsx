/**
 * AppDetail.uninstall-data.test.tsx — the detail read is the one that carries
 * spec.parameters (the status read does not), so the page hands them to the
 * Settings tab and the uninstall texts name the managed databases that go.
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
import { AppDetail } from './AppDetail'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'

function renderDetail() {
  const rootRoute = createRootRoute({ component: () => <Outlet /> })
  const detailRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId/app/$componentId',
    component: () => <AppDetail disableStream />,
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([detailRoute]),
    history: createMemoryHistory({ initialEntries: ['/provision/d-1/app/test'] }),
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

describe('AppDetail — what an uninstall does to the data', () => {
  async function openSettings(parameters: Record<string, unknown>) {
    vi.spyOn(catalogApi, 'getApplication').mockResolvedValue({
      name: 'test',
      namespace: 'acme',
      blueprint: 'bp-wordpress',
      conditions: [],
      parameters,
    } as unknown as Detail)
    renderDetail()
    await screen.findByTestId('app-detail-phase')
    fireEvent.click(await screen.findByTestId('app-tab-settings'))
    await screen.findByTestId('settings-tab-uninstall-data')
  }

  it('names the bound managed database in the tab and in the dialog', async () => {
    await openSettings({ bindings: { db: { capability: 'postgres', implementation: 'bp-postgres-managed' } } })
    const sentence = 'Warning: uninstalling deletes this managed database at once, with all data: db.'
    expect((await screen.findByTestId('settings-tab-uninstall-managed-databases')).textContent).toBe(sentence)
    fireEvent.click(screen.getByTestId('settings-tab-uninstall-btn'))
    expect(screen.getByTestId('uninstall-dialog-managed-databases').textContent).toBe(sentence)
  })

  it('names none when the Application binds none', async () => {
    await openSettings({ domain: 'shop.acme.com' })
    fireEvent.click(screen.getByTestId('settings-tab-uninstall-btn'))
    expect(screen.getByTestId('uninstall-dialog-data')).toBeTruthy()
    expect(screen.queryByTestId('uninstall-dialog-managed-databases')).toBeNull()
    expect(screen.queryByTestId('settings-tab-uninstall-managed-databases')).toBeNull()
  })
})
