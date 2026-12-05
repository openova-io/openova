// @vitest-environment happy-dom
/// <reference types="node" />
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { describe, expect, it, vi } from 'vitest'
import type { CostSource, PackagesDoc } from '../api/types'

/**
 * The price of a unit above the package, as the Overage modal shows it, for
 * the document the engine publishes from its default plans book
 * (internal/offerpub/testdata/published-default-offer.json, written by the
 * engine's own builder): a GB of disk 0.035 OMR and an Mbps 1.253 OMR a month,
 * the meters' prices in the package's grow. The document names no add-on for
 * a quantity feature (the offer contract's addon_sku is an add-on).
 */

;(globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT: boolean }).IS_REACT_ACT_ENVIRONMENT = true

const engineDefault = JSON.parse(readFileSync(join(__dirname, '..', '..', '..', 'internal', 'offerpub', 'testdata', 'published-default-offer.json'), 'utf8')) as PackagesDoc

vi.mock('../lib/useQuery', () => ({
  useQuery: (path: string | null) => ({ data: path === '/pricebooks/plans/packages' ? engineDefault : null, error: '', loading: false, reload: async () => {}, setData: () => {} }),
}))

vi.mock('../api/client', () => ({
  api: { put: async () => ({}), del: async () => ({}), post: async () => ({}), patch: async () => ({}) },
  asList: (data: unknown, key: string) => ((data as Record<string, unknown[]>)?.[key] ?? []) as unknown[],
  errorText: (e: unknown) => String(e),
}))

import { OverageModal } from './SourcesPanel'

const source: CostSource = { id: 's1', customer_id: 'c1', kind: 'openova-org', layer: 'platform', price_book_id: 'plans', region: '', project_id: 'sohar', status: 'verified', overage_mode: 'grow' }

describe('the engine’s default offer in the Overage modal', () => {
  it('names no add-on for bandwidth and disk, and prices a unit above every package at the meters’ prices', async () => {
    expect(engineDefault.features.filter((f) => f.kind === 'quantity').map((f) => [f.key, f.addon_sku])).toEqual([
      ['bandwidth', undefined],
      ['disk', undefined],
    ])
    for (const slug of ['s', 'm', 'l', 'xl']) {
      const host = document.createElement('div')
      document.body.appendChild(host)
      const root = createRoot(host)
      await act(async () => root.render(<OverageModal customerId="c1" source={source} planSlug={slug} onClose={() => {}} onDone={() => {}} />))
      const rates = host.querySelector('[data-testid="overage-rates"]')?.textContent ?? ''
      expect(rates, slug).toContain('0.035 OMR per GB / month')
      expect(rates, slug).toContain('1.253 OMR per Mbps / month')
      await act(async () => root.unmount())
      host.remove()
    }
  })
})
