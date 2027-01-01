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

const order = (id: string, status: string, marks: Record<string, boolean | string> = {}) => ({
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
    [{ launchWaits: true }, 'bss-orders-launch-waits-marked', 'Paid, not launched', 'if the Organization is deleted'],
    [
      { launchWaits: true, changeFailure: 'the plan is unknown' },
      'bss-orders-launch-waits-marked',
      'Paid, change not in force',
      'The change is not in force: the plan is unknown. It is tried again by itself.',
    ],
    [{ deletedAfterLaunch: true }, 'bss-orders-deleted-after-launch-marked', 'Paid, Organization deleted', 'a person decides'],
  ])('%j: is marked and stands above every other order', async (marks, testId, words, why) => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        new Response(
          JSON.stringify({
            orders: [order('pending', 'pending'), order('launched', 'completed'), order('marked', 'completed', marks)],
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
    expect(mark.title).toContain(why)
    if ('changeFailure' in marks) expect(mark.title).not.toContain('deleted')
    expect(screen.getAllByText(words)).toHaveLength(1)
    const firstRow = document.querySelector('tbody tr')
    expect(firstRow?.contains(mark)).toBe(true)
  })
})
