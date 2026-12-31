/**
 * VouchersPage.revoked.test.tsx — a revoked voucher stays in the operator's
 * list with its state, the person who revoked it and the time (BSS-608).
 */

import { describe, it, expect, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({
  useResolvedDeploymentId: () => ({ deploymentId: 'dep-test-1', loading: false }),
}))
vi.mock('../useDeploymentEvents', () => ({
  useDeploymentEvents: () => ({ snapshot: { sovereignFQDN: 'sov.example.test' } }),
}))
vi.mock('../PortalShell', () => ({
  PortalShell: ({ children }: { children?: React.ReactNode }) => <div>{children}</div>,
}))

import type { Voucher } from '@/lib/bss.api'
import { VouchersPage } from './VouchersPage'

const REVOKED_AT = '2026-12-01T10:30:00Z'

function voucher(over: Partial<Voucher>): Voucher {
  return {
    code: 'LIVECODE2026',
    credit_omr: 10,
    description: '',
    active: true,
    max_redemptions: 0,
    times_redeemed: 0,
    created_at: '2026-11-01T00:00:00Z',
    ...over,
  }
}

function renderPage(items: Voucher[]) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <VouchersPage disableStream disableFetch initialItemsOverride={items} />
    </QueryClientProvider>,
  )
}

afterEach(cleanup)

describe('VouchersPage — revoked vouchers', () => {
  it('shows the state, the person and the time of a revoked voucher', () => {
    renderPage([
      voucher({}),
      voucher({
        code: 'GONECODE2026',
        active: false,
        deleted_at: REVOKED_AT,
        revoked_by: 'admin@example.test',
      }),
    ])
    expect(screen.getByTestId('bss-voucher-status-GONECODE2026').textContent).toBe('Revoked')
    expect(screen.getByTestId('bss-voucher-revoked-GONECODE2026').textContent).toBe(
      `by admin@example.test, ${new Date(REVOKED_AT).toLocaleString()}`,
    )
    expect(screen.queryByTestId('bss-voucher-revoked-LIVECODE2026')).toBeNull()
  })

  it('says so when the person was not recorded', () => {
    renderPage([voucher({ code: 'OLDCODE2026X', active: false, deleted_at: REVOKED_AT })])
    expect(screen.getByTestId('bss-voucher-revoked-OLDCODE2026X').textContent).toContain(
      'by not recorded, ',
    )
  })

  it('offers neither the redeem link nor a second revoke on a revoked voucher', () => {
    renderPage([
      voucher({ code: 'GONECODE2026', active: false, deleted_at: REVOKED_AT, revoked_by: 'a' }),
    ])
    fireEvent.click(screen.getByText('GONECODE2026'))
    expect(screen.getByTestId('bss-voucher-redeem-refused-GONECODE2026')).toBeTruthy()
    expect(screen.queryByTestId('bss-voucher-redeem-url-GONECODE2026')).toBeNull()
    expect(screen.queryByTestId('bss-voucher-revoke-GONECODE2026')).toBeNull()
  })

  it('keeps the redeem link and the revoke button on a live voucher', () => {
    renderPage([voucher({})])
    fireEvent.click(screen.getByText('LIVECODE2026'))
    expect(screen.getByTestId('bss-voucher-redeem-url-LIVECODE2026')).toBeTruthy()
    expect(screen.getByTestId('bss-voucher-revoke-LIVECODE2026')).toBeTruthy()
  })
})
