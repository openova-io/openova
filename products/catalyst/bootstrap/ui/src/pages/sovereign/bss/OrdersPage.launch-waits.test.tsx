/**
 * A paid order whose Organization is not launched, or was deleted after its
 * launch, is marked and stands on top.
 */
import { describe, it, expect, afterEach, vi } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  RouterProvider,
  createRouter,
  createRootRoute,
  createMemoryHistory,
} from '@tanstack/react-router'
import { getOrders } from '@/lib/bss.api'
import { OrdersPage } from './OrdersPage'

const order = (id: string, status: string, marks: Record<string, boolean> = {}) => ({
  id,
  tenantOrg: `org-${id}`,
  product: 'm',
  status,
  createdAt: '2026-06-20T10:00:00Z',
  updatedAt: '2026-06-20T10:00:00Z',
  totalCents: 9000,
  currency: 'OMR',
  ...marks,
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('OrdersPage: a paid order that needs a look', () => {
  it.each([
    ['launchWaits', 'bss-orders-launch-waits-marked', 'Paid, not launched'],
    ['deletedAfterLaunch', 'bss-orders-deleted-after-launch-marked', 'Paid, Organization deleted'],
  ])('%s: is marked and stands above every other order', async (field, testId, words) => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        new Response(
          JSON.stringify({
            orders: [order('pending', 'pending'), order('launched', 'completed'), order('marked', 'completed', { [field]: true })],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        ),
      ),
    )
    const data = await getOrders()
    const root = createRootRoute({ component: () => <OrdersPage initialOrdersOverride={data} /> })
    const router = createRouter({
      routeTree: root,
      history: createMemoryHistory({ initialEntries: ['/'] }),
    })
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <RouterProvider router={router as never} />
      </QueryClientProvider>,
    )
    const mark = await screen.findByTestId(testId)
    expect(mark.textContent).toContain(words)
    expect(screen.getAllByText(words)).toHaveLength(1)
    const firstRow = document.querySelector('tbody tr')
    expect(firstRow?.contains(mark)).toBe(true)
  })
})
