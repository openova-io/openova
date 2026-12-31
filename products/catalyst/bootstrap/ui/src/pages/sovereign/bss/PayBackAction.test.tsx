/**
 * The orders page pays an order back that cannot be launched: the action stands
 * only where it can work, asks for a reason, and shows what billing answered.
 */
import { describe, it, expect, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  RouterProvider,
  createRouter,
  createRootRoute,
  createMemoryHistory,
} from '@tanstack/react-router'
import { OrdersPage } from './OrdersPage'

const order = (id: string, marks: Record<string, boolean> = {}) => ({
  id,
  tenantOrg: `org-${id}`,
  product: 'm',
  status: 'completed',
  createdAt: '2026-06-20T10:00:00Z',
  updatedAt: '2026-06-20T10:00:00Z',
  totalCents: 9000,
  currency: 'OMR',
  ...marks,
})

const json = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })

/** The page over a stand-in of the API; returns the pay-back requests it got. */
async function openPage(answer: () => Response, after: Record<string, boolean>) {
  const asked: { url: string; body: unknown }[] = []
  let marks: Record<string, boolean> = { launchWaits: true }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      if (init?.method === 'POST' && url.endsWith('/pay-back')) {
        asked.push({ url, body: JSON.parse(String(init.body)) })
        const res = answer()
        if (res.ok) marks = after
        return res
      }
      if (url.endsWith('/v1/org/orders')) {
        return json(200, {
          orders: [order('waits', marks), order('ended', { deletedAfterLaunch: true }), order('runs'), order('begun', { payingBack: true })],
        })
      }
      return json(404, {})
    }),
  )
  const root = createRootRoute({ component: () => <OrdersPage disableStream /> })
  const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <RouterProvider router={router as never} />
    </QueryClientProvider>,
  )
  await screen.findByTestId('bss-orders-pay-back-waits')
  return asked
}

function payBackWith(reason: string) {
  fireEvent.click(screen.getByTestId('bss-orders-pay-back-waits'))
  fireEvent.change(screen.getByTestId('bss-orders-pay-back-reason-waits'), { target: { value: reason } })
  fireEvent.click(screen.getByTestId('bss-orders-pay-back-confirm-waits'))
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('OrdersPage: an order is paid back', () => {
  it('offers the action only on an order that cannot be launched', async () => {
    await openPage(() => json(200, {}), {})
    expect(screen.getByTestId('bss-orders-pay-back-ended')).toBeTruthy()
    expect(screen.queryByTestId('bss-orders-pay-back-runs')).toBeNull()
    expect(screen.queryByTestId('bss-orders-pay-back-begun')).toBeNull()
    expect(screen.getByTestId('bss-orders-paying-back-begun').textContent).toBe('Being paid back')
  })

  it('sends nothing without a reason', async () => {
    const asked = await openPage(() => json(200, {}), {})
    payBackWith('   ')
    expect((screen.getByTestId('bss-orders-pay-back-confirm-waits') as HTMLButtonElement).disabled).toBe(true)
    expect(asked).toHaveLength(0)
  })

  it('sends the reason once and reads the list again', async () => {
    const asked = await openPage(() => json(202, {}), { payingBack: true })
    payBackWith(' the setup failed twice ')
    await screen.findByTestId('bss-orders-paying-back-waits')
    expect(screen.queryByTestId('bss-orders-pay-back-waits')).toBeNull()
    expect(asked).toHaveLength(1)
    expect(asked[0].url).toMatch(/\/v1\/org\/orders\/waits\/pay-back$/)
    expect(asked[0].body).toEqual({ reason: 'the setup failed twice' })
  })

  it('shows why nothing was paid back', async () => {
    await openPage(() => json(409, { error: 'the Organization runs and is kept; nothing was paid back' }), {})
    payBackWith('the setup failed')
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('nothing was paid back'))
  })
})
