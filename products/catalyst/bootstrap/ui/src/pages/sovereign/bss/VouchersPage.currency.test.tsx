/**
 * A voucher's credit is shown in the voucher's own currency, with that
 * currency's decimals, in the list and in the drawer; the issue form names the
 * currency its amount will have.
 */
import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({
  useResolvedDeploymentId: () => ({ deploymentId: 'dep-test-1', loading: false }),
}))
vi.mock('../useDeploymentEvents', () => ({
  useDeploymentEvents: () => ({ snapshot: null }),
}))
vi.mock('../PortalShell', () => ({
  PortalShell: ({ children }: { children?: React.ReactNode }) => <div>{children}</div>,
}))
vi.mock('@/lib/commerce.api', () => ({ listOfferPlans: () => Promise.resolve([]) }))

import { VouchersPage } from './VouchersPage'

const voucher = (code: string, credit_omr: number, currency?: string) => ({
  code,
  credit_omr,
  currency,
  description: '',
  active: true,
  max_redemptions: 0,
  times_redeemed: 0,
  created_at: '2026-11-01T00:00:00Z',
})

const read = (id: string) => screen.getByTestId(id).textContent?.replace(/\s/g, ' ')

afterEach(cleanup)

it('each voucher, and the form, name the currency of the credit', () => {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <VouchersPage
        disableStream
        disableFetch
        initialItemsOverride={[
          voucher('DOLLARS2027', 25, 'USD'),
          voucher('RIALS2027', 5000, 'OMR'),
          voucher('OLDER2027', 7),
        ]}
      />
    </QueryClientProvider>,
  )
  expect(read('bss-voucher-row-DOLLARS2027')).toContain('USD 25.00')
  expect(read('bss-voucher-row-RIALS2027')).toContain('OMR 5,000.000')
  expect(read('bss-voucher-row-OLDER2027')).toContain('OMR 7.000')
  fireEvent.click(screen.getByTestId('bss-voucher-toggle-DOLLARS2027'))
  expect(read('bss-voucher-drawer-DOLLARS2027')).toContain('USD 25.00')
  expect(read('bss-vouchers-page')).not.toContain('25 OMR')

  fireEvent.click(screen.getByTestId('bss-vouchers-issue-cta'))
  expect(read('bss-issue-voucher-modal')).toContain('Credit (OMR)')
  fireEvent.change(screen.getByTestId('bss-issue-voucher-code'), {
    target: { value: 'dollars2027' },
  })
  expect(read('bss-issue-voucher-modal')).toContain('Credit (USD)')
})
