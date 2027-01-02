/**
 * An order's total is shown in the order's own currency, with that currency's
 * decimals. Billing counts thousandths of the unit in every currency.
 */
import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRouter,
} from '@tanstack/react-router'
import { getOrders } from '@/lib/bss.api'
import { OrdersPage } from './OrdersPage'

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

it('a list with orders in two currencies shows each amount in its own', async () => {
  const order = (id: string, totalCents: number, currency?: string) => ({
    id,
    status: 'completed',
    createdAt: '2026-06-20T10:00:00Z',
    totalCents,
    currency,
  })
  const orders = [
    order('usd2', 13990, 'USD'),
    order('usd3', 13995, 'USD'),
    order('omr', 4490, 'OMR'),
    order('none', 9000),
    order('odd', 9000, 'not a code'),
  ]
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ orders }), { status: 200 })))
  const data = await getOrders()
  const router = createRouter({
    routeTree: createRootRoute({ component: () => <OrdersPage initialOrdersOverride={data} /> }),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <RouterProvider router={router as never} />
    </QueryClientProvider>,
  )
  await screen.findByTestId('bss-orders-cell-total-usd2')
  const shown = orders.map(({ id }) => screen.getByTestId(`bss-orders-cell-total-${id}`).textContent?.replace(/\s/g, ' '))
  expect(shown).toEqual(['USD 13.99', 'USD 13.995', 'OMR 4.490', 'OMR 9.000', 'not a code 9.000'])
})
