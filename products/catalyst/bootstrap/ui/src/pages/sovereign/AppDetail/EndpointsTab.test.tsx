/**
 * EndpointsTab.test.tsx — unit tests for the G117.3 (#2742) read-only
 * Endpoints/Ingress tab.
 *
 * The catalog.api module is mocked so no network is hit; the tests
 * assert the list rendering and that the tab offers no action that
 * creates, edits or deletes an endpoint.
 */
import { describe, it, expect, afterEach, beforeEach, vi } from 'vitest'
import { render, screen, cleanup } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

import { EndpointsTab } from './EndpointsTab'
import type { ResolvedEndpoint } from '@/lib/catalog.api'

/* ── Mock the API client ─────────────────────────────────────────────── */

const listEndpoints = vi.fn()

vi.mock('@/lib/catalog.api', () => ({
  listEndpoints: (...a: unknown[]) => listEndpoints(...a),
}))

function withProviders(node: React.ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return <QueryClientProvider client={qc}>{node}</QueryClientProvider>
}

const SAMPLE_EP: ResolvedEndpoint = {
  name: 'web',
  hostnameTemplate: '{AppName}.{OrgSlug}.omani.homes',
  hostname: 'shop.acme.omani.homes',
  port: 443,
  protocol: 'https',
  tls: true,
  visibility: 'public',
  ssoEnabled: true,
  launchDefault: true,
  status: 'Ready',
}

function renderTab(overrides: Partial<React.ComponentProps<typeof EndpointsTab>> = {}) {
  return render(
    withProviders(
      <EndpointsTab
        applicationName="shop"
        sovereignId="d-1"
        appUID="uid-123"
        externalURL=""
        sovereignFQDN="t99.omani.works"
        {...overrides}
      />,
    ),
  )
}

beforeEach(() => {
  listEndpoints.mockReset().mockResolvedValue({ items: [SAMPLE_EP] })
})
afterEach(() => cleanup())

describe('EndpointsTab', () => {
  it('lists endpoints from the API with name + hostname + an Open link', async () => {
    renderTab()
    expect(await screen.findByTestId('sov-endpoints-table')).toBeTruthy()
    expect(screen.getByTestId('sov-endpoint-row-shop.acme.omani.homes')).toBeTruthy()
    expect(screen.getByText('web')).toBeTruthy()
    expect(screen.getByText('shop.acme.omani.homes')).toBeTruthy()
    expect(screen.getByTestId('sov-endpoint-open').getAttribute('href')).toBe(
      'https://shop.acme.omani.homes',
    )
    expect(listEndpoints).toHaveBeenCalledWith('uid-123')
  })

  it('offers no button: no New, Edit or Delete action', async () => {
    renderTab()
    await screen.findByTestId('sov-endpoints-table')
    expect(screen.getByTestId('app-tab-endpoints-body').querySelectorAll('button')).toHaveLength(0)
    expect(screen.queryByTestId('endpoint-new')).toBeNull()
    expect(screen.queryByTestId('endpoint-edit-web')).toBeNull()
    expect(screen.queryByTestId('endpoint-delete-web')).toBeNull()
  })

  it('falls back to a read-only externalURL row when the API returns none', async () => {
    listEndpoints.mockResolvedValue({ items: [] })
    renderTab({ externalURL: 'https://shop.acme.omani.homes/' })
    await screen.findByTestId('sov-endpoints-table')
    expect(screen.getByTestId('sov-endpoint-row-shop.acme.omani.homes')).toBeTruthy()
    expect(screen.getByTestId('app-tab-endpoints-body').querySelectorAll('button')).toHaveLength(0)
  })

  it('claims no emptiness and calls no API when there is no appUID', async () => {
    renderTab({ appUID: '' })
    expect((await screen.findByTestId('sov-endpoints-unknown')).textContent).toContain('not known')
    expect(screen.queryByTestId('sov-endpoints-empty')).toBeNull()
    expect(listEndpoints).not.toHaveBeenCalled()
  })

  it('shows the empty state when the API answers that there is none', async () => {
    listEndpoints.mockResolvedValue({ items: [] })
    renderTab()
    expect(await screen.findByTestId('sov-endpoints-empty')).toBeTruthy()
    expect(screen.getByRole('heading', { level: 2 }).textContent).toContain('(0)')
  })

  it('a failed call is shown as failed, not as an Application without endpoints', async () => {
    listEndpoints.mockRejectedValue(new Error('HTTP 503'))
    renderTab()
    const failed = await screen.findByTestId('sov-endpoints-error', {}, { timeout: 5000 })
    expect(failed.textContent).toContain('HTTP 503')
    expect(screen.getByTestId('sov-endpoints-unknown')).toBeTruthy()
    expect(screen.queryByTestId('sov-endpoints-empty')).toBeNull()
    expect(screen.getByRole('heading', { level: 2 }).textContent).not.toContain('(0)')
  })

  it('the row made from the URL alone states nothing that was not reported', async () => {
    listEndpoints.mockRejectedValue(new Error('HTTP 503'))
    renderTab({ externalURL: 'http://shop.acme.omani.homes/' })
    await screen.findByTestId('sov-endpoints-error', {}, { timeout: 5000 })
    const cells = [...screen.getByTestId('sov-endpoint-row-shop.acme.omani.homes').children].map(
      (c) => c.textContent,
    )
    expect(cells.slice(2, 6)).toEqual(['http', 'none', 'Not known', 'Not known'])
    expect(screen.getByTestId('sov-endpoint-open').getAttribute('href')).toBe(
      'http://shop.acme.omani.homes',
    )
  })

  it('a missing value and the status Unknown read "Not known", never Ready', async () => {
    listEndpoints.mockResolvedValue({
      items: [
        { name: 'a', hostnameTemplate: 'a', hostname: 'a.acme.omani.homes' },
        { ...SAMPLE_EP, name: 'b', hostname: 'b.acme.omani.homes', status: 'Unknown' },
      ],
    })
    renderTab()
    const a = [...(await screen.findByTestId('sov-endpoint-row-a.acme.omani.homes')).children]
    expect(a.slice(2, 6).map((c) => c.textContent)).toEqual(Array(4).fill('Not known'))
    const b = [...screen.getByTestId('sov-endpoint-row-b.acme.omani.homes').children]
    expect(b.slice(2, 6).map((c) => c.textContent)).toEqual(['https:443', 'yes', 'yes', 'Not known'])
    expect(screen.queryByText('Ready')).toBeNull()
  })
})
