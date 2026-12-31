/**
 * A paid order whose Organization is not launched is marked and stands on top.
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

const order = (id: string, status: string, launchWaits?: boolean) => ({
  id,
  tenantOrg: `org-${id}`,
  product: 'm',
  status,
  createdAt: '2026-06-20T10:00:00Z',
  updatedAt: '2026-06-20T10:00:00Z',
  totalCents: 9000,
  currency: 'OMR',
  ...(launchWaits === undefined ? {} : { launchWaits }),
})

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('OrdersPage: a paid order that waits for its launch', () => {
  it('is marked and stands above every other order', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        new Response(
          JSON.stringify({
            orders: [order('pending', 'pending'), order('launched', 'completed'), order('waiting', 'completed', true)],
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
    const mark = await screen.findByTestId('bss-orders-launch-waits-waiting')
    expect(mark.textContent).toContain('Paid, not launched')
    expect(screen.getAllByText('Paid, not launched')).toHaveLength(1)
    const firstRow = document.querySelector('tbody tr')
    expect(firstRow?.contains(mark)).toBe(true)
  })
})
