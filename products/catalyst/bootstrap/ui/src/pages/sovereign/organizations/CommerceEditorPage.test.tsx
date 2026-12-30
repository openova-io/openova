/**
 * CommerceEditorPage.test.tsx — the commerce editor surface (issue #3378
 * DoD 7/8). Renders the Bundles editor table from the exact store.go struct
 * fields, opens the create modal, and exercises the field renderers
 * (apps multi-select, discount number). Uses the initialRowsOverride +
 * initialAppsOverride seams so it's deterministic without the fetch path.
 *
 * Plans and add-ons have no editor here any more: they are packages of
 * the committed commerce offer (BSS-108).
 */

import { describe, it, expect, afterEach } from 'vitest'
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

import { CommerceEditorPage } from './CommerceEditorPage'
import type { CommerceApp, CommerceBundle } from '@/lib/commerce.api'

const BUNDLES: CommerceBundle[] = [
  {
    id: 'b-s',
    slug: 'starter',
    name: 'Starter',
    tagline: 'the first apps',
    apps: ['wordpress', 'nextcloud'],
    discount: 10,
    recommended_size: 's',
  },
  {
    id: 'b-w',
    slug: 'test-w',
    name: 'Test W',
    tagline: 'walk bundle',
    apps: [],
    discount: 9,
    recommended_size: 'm',
  },
]

const APPS: CommerceApp[] = [
  { slug: 'wordpress', name: 'WordPress' },
  { slug: 'nextcloud', name: 'Nextcloud' },
]

function renderEditor(rows: readonly CommerceBundle[]) {
  const rootRoute = createRootRoute({ component: () => <Outlet /> })
  const route = createRoute({
    getParentRoute: () => rootRoute,
    path: '/organizations/commerce/bundles',
    component: () => (
      <CommerceEditorPage
        kind="bundles"
        initialRowsOverride={rows as unknown as Record<string, unknown>[]}
        initialAppsOverride={APPS}
      />
    ),
  })
  const orgRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/organizations',
    component: () => <div data-testid="orgs-stub" />,
  })
  const tree = rootRoute.addChildren([route, orgRoute])
  const router = createRouter({
    routeTree: tree,
    history: createMemoryHistory({ initialEntries: ['/organizations/commerce/bundles'] }),
  })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

afterEach(() => cleanup())

describe('CommerceEditorPage — Bundles (DoD 7)', () => {
  it('renders one row per bundle with the table columns', async () => {
    renderEditor(BUNDLES)
    expect(await screen.findByTestId('commerce-bundles-page')).toBeTruthy()
    expect(screen.getByTestId('commerce-row-starter')).toBeTruthy()
    expect(screen.getByTestId('commerce-row-test-w')).toBeTruthy()
    // discount column renders the value; apps column renders the count
    expect(screen.getByTestId('commerce-cell-discount-test-w').textContent).toBe('9')
    expect(screen.getByTestId('commerce-cell-apps-starter').textContent).toBe('2')
  })

  it('opens the create modal with every store.go field', async () => {
    renderEditor(BUNDLES)
    fireEvent.click(await screen.findByTestId('commerce-create-button'))
    expect(screen.getByTestId('commerce-modal')).toBeTruthy()
    // the field renderers for the struct fields are present
    expect(screen.getByTestId('commerce-field-slug')).toBeTruthy()
    expect(screen.getByTestId('commerce-field-tagline')).toBeTruthy()
    expect(screen.getByTestId('commerce-field-apps')).toBeTruthy() // multi-select
    expect(screen.getByTestId('commerce-field-discount')).toBeTruthy()
    expect(screen.getByTestId('commerce-field-recommended_size')).toBeTruthy()
  })

  it('opens the edit modal pre-filled and locks the slug', async () => {
    renderEditor(BUNDLES)
    fireEvent.click(await screen.findByTestId('commerce-edit-test-w'))
    const slug = screen.getByTestId('commerce-field-slug') as HTMLInputElement
    expect(slug.value).toBe('test-w')
    expect(slug.disabled).toBe(true)
    const discount = screen.getByTestId('commerce-field-discount') as HTMLInputElement
    expect(discount.value).toBe('9')
  })

  it('renders the empty state when there are no bundles', async () => {
    renderEditor([])
    expect(await screen.findByTestId('commerce-empty')).toBeTruthy()
  })
})
