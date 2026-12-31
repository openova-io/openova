/**
 * VouchersPage.refused.test.tsx — a person whose role may not see the
 * vouchers reads that in words, with no empty list beside it.
 */

import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({
  useResolvedDeploymentId: () => ({ deploymentId: 'dep-1', loading: false }),
}))
vi.mock('../useDeploymentEvents', () => ({
  useDeploymentEvents: () => ({ snapshot: null }),
}))
vi.mock('../PortalShell', () => ({
  PortalShell: ({ children }: { children?: React.ReactNode }) => <div>{children}</div>,
}))
vi.mock('./BillingSectionNav', () => ({ BillingSectionNav: () => null }))

import { VouchersPage } from './VouchersPage'

function renderWith(status: number, body: string) {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(body, { status })))
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <VouchersPage />
    </QueryClientProvider>,
  )
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('VouchersPage without a list', () => {
  it('says that the role may not see the vouchers, without an empty list or an issue button', async () => {
    const { container } = renderWith(403, '{"error":"forbidden"}')
    expect(await screen.findByText('Your role may not see the vouchers.')).toBeTruthy()
    expect(container.textContent).not.toMatch(/HTTP|403|forbidden/)
    expect(screen.queryByTestId('bss-vouchers-empty')).toBeNull()
    expect(screen.queryByTestId('bss-vouchers-issue-cta')).toBeNull()
  })

  it('blames the server and not the role when the server fails', async () => {
    renderWith(502, 'bad gateway')
    expect(
      await screen.findByText('The vouchers could not be read: the server answered 502.'),
    ).toBeTruthy()
    expect(screen.queryByTestId('bss-vouchers-empty')).toBeNull()
    expect(screen.getByTestId('bss-vouchers-issue-cta')).toBeTruthy()
  })
})
