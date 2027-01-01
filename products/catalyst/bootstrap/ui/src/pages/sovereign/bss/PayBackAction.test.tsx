/**
 * The orders page pays an order back that cannot be launched: the action stands
 * only where it can work, says what it deletes, asks for the Organization's name
 * and a reason, and shows what billing answered.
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

const failedSetup = {
  order_id: 'waits',
  organization: { name: 'Acme GmbH', slug: 'acme', status: 'failed' },
  launch_started_at: '2026-06-20T10:05:00Z',
  deletes: true,
  refused: '',
}

/** The page over a stand-in of the API; returns the pay-back requests it got. */
async function openPage(
  answer: () => Response,
  after: Record<string, boolean>,
  preview: () => Response = () => json(200, failedSetup),
) {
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
      if (url.endsWith('/waits/pay-back')) return preview()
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

async function payBackWith(reason: string, name = 'Acme GmbH') {
  fireEvent.click(screen.getByTestId('bss-orders-pay-back-waits'))
  fireEvent.change(await screen.findByTestId('bss-orders-pay-back-reason-waits'), { target: { value: reason } })
  fireEvent.change(screen.getByTestId('bss-orders-pay-back-name-waits'), { target: { value: name } })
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
    await payBackWith('   ')
    expect((screen.getByTestId('bss-orders-pay-back-confirm-waits') as HTMLButtonElement).disabled).toBe(true)
    expect(asked).toHaveLength(0)
  })

  it('sends the reason once and reads the list again', async () => {
    const asked = await openPage(() => json(202, {}), { payingBack: true })
    await payBackWith(' the setup failed twice ')
    await screen.findByTestId('bss-orders-paying-back-waits')
    expect(screen.queryByTestId('bss-orders-pay-back-waits')).toBeNull()
    expect(asked).toHaveLength(1)
    expect(asked[0].url).toMatch(/\/v1\/org\/orders\/waits\/pay-back$/)
    expect(asked[0].body).toEqual({ reason: 'the setup failed twice', organization: 'Acme GmbH' })
  })

  it('shows why nothing was paid back', async () => {
    await openPage(() => json(409, { error: 'the Organization runs and is kept; nothing was paid back' }), {})
    await payBackWith('the setup failed')
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('nothing was paid back'))
  })

  it('names the Organization, says that its data are deleted, and sends nothing without its name', async () => {
    const asked = await openPage(() => json(200, {}), {})
    await payBackWith('the setup failed', 'Acme')
    const said = screen.getByTestId('bss-orders-pay-back-deletes-waits').textContent
    expect(said).toContain('Acme GmbH (acme) and all its data are deleted for good')
    expect(said).toContain('its setup was started on')
    expect((screen.getByTestId('bss-orders-pay-back-confirm-waits') as HTMLButtonElement).disabled).toBe(true)
    fireEvent.submit(screen.getByTestId('bss-orders-pay-back-confirm-waits').closest('form')!)
    expect(asked).toHaveLength(0)
  })

  it('offers no confirmation for an Organization that is in use', async () => {
    await openPage(() => json(200, {}), {}, () =>
      json(200, { ...failedSetup, deletes: false, refused: 'the Organization "Acme GmbH" is in use, these Applications are ready: wordpress' }),
    )
    fireEvent.click(screen.getByTestId('bss-orders-pay-back-waits'))
    expect((await screen.findByTestId('bss-orders-pay-back-refused-waits')).textContent).toContain('is in use')
    expect(screen.queryByTestId('bss-orders-pay-back-confirm-waits')).toBeNull()
  })

  it('offers no confirmation when what it would delete cannot be read', async () => {
    const answers = [json(503, { error: 'the Organization cannot be read' }), json(200, {}), json(200, failedSetup)]
    await openPage(() => json(200, {}), {}, () => answers.shift()!)
    fireEvent.click(screen.getByTestId('bss-orders-pay-back-waits'))
    expect((await screen.findByRole('alert')).textContent).toContain('cannot be read')
    fireEvent.click(screen.getByText('Read again'))
    await waitFor(() => expect(screen.getByRole('alert').textContent).toContain('does not say'))
    expect(screen.queryByTestId('bss-orders-pay-back-confirm-waits')).toBeNull()
    fireEvent.click(screen.getByText('Read again'))
    expect(await screen.findByTestId('bss-orders-pay-back-confirm-waits')).toBeTruthy()
  })

  it('withdraws a change that failed: says why, deletes nothing and asks for no name', async () => {
    const asked = await openPage(() => json(202, {}), { payingBack: true }, () =>
      json(200, {
        ...failedSetup, organization: { ...failedSetup.organization, status: 'active' },
        deletes: false, change: true, failed_for: 'the plan is unknown',
      }),
    )
    fireEvent.click(screen.getByTestId('bss-orders-pay-back-waits'))
    const said = (await screen.findByTestId('bss-orders-pay-back-withdraws-waits')).textContent
    expect(said).toContain('not in force: the plan is unknown.')
    expect(said).toContain('the Organization and its data stay as they are')
    expect(screen.queryByText(/already deleted/)).toBeNull()
    expect(screen.queryByTestId('bss-orders-pay-back-name-waits')).toBeNull()
    fireEvent.change(screen.getByTestId('bss-orders-pay-back-reason-waits'), { target: { value: 'asked' } })
    expect(screen.getByTestId('bss-orders-pay-back-confirm-waits').textContent).toBe('Pay the order back')
    fireEvent.click(screen.getByTestId('bss-orders-pay-back-confirm-waits'))
    await waitFor(() => expect(asked).toHaveLength(1))
  })

  it('asks for no name when the Organization is already deleted', async () => {
    const asked = await openPage(() => json(202, {}), { payingBack: true }, () =>
      json(200, { ...failedSetup, organization: { name: '', slug: '', status: 'deleted' }, deletes: false }),
    )
    fireEvent.click(screen.getByTestId('bss-orders-pay-back-waits'))
    fireEvent.change(await screen.findByTestId('bss-orders-pay-back-reason-waits'), { target: { value: 'gone' } })
    expect(screen.queryByTestId('bss-orders-pay-back-name-waits')).toBeNull()
    fireEvent.click(screen.getByTestId('bss-orders-pay-back-confirm-waits'))
    await waitFor(() => expect(asked).toHaveLength(1))
  })
})
