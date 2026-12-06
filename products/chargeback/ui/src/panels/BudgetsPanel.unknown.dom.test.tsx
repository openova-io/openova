// @vitest-environment happy-dom
import { act } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Budget, BudgetStatus } from '../api/types'
import { Budgets } from '../pages/Budgets'
import { BudgetsPanel } from './BudgetsPanel'

/**
 * The customer's budgets panel and the operator's Budgets page when the
 * month's total leaves usage out (a rate is missing): the row says "unknown"
 * with the reason the server gave, and nothing on it reads as on track.
 */

;(globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT: boolean }).IS_REACT_ACT_ENVIRONMENT = true

const budgets: Budget[] = [{ id: 'b-1', name: 'Bravo cap', customer_id: 'c-1', amount: 50, currency: 'OMR', period: 'monthly', thresholds: [50, 80, 100], notify_emails: [], active: true }]

const status: BudgetStatus = {
  id: 'b-1',
  name: 'Bravo cap',
  customer_id: 'c-1',
  amount: 50,
  currency: 'OMR',
  actual: 3.36,
  forecast: null,
  pct_actual: 6.72,
  pct_forecast: null,
  status: 'unknown',
  status_reason: 'no rate for ecs.p2s.2xlarge',
  thresholds: [
    { pct: 50, crossed: false },
    { pct: 80, crossed: false },
    { pct: 100, crossed: false },
  ],
}

vi.mock('../lib/useQuery', () => ({
  useQuery: () => ({ data: { budgets }, error: '', loading: false, reload: async () => {}, setData: () => {} }),
}))

vi.mock('../api/client', () => ({
  api: { get: async () => status },
  asList: (d: { budgets: unknown[] }) => d.budgets,
  errorText: (e: unknown) => String(e),
}))

let host: HTMLDivElement
let root: Root | undefined

beforeEach(() => {
  host = document.createElement('div')
  document.body.appendChild(host)
})

afterEach(async () => {
  await act(async () => root?.unmount())
  host.remove()
})

describe('a budget whose total is not known', () => {
  it('shows unknown with its reason, never on track', async () => {
    await act(async () => {
      root = createRoot(host)
      root.render(<BudgetsPanel customerId="c-1" canManage={false} currency="OMR" />)
    })
    await act(async () => {
      await Promise.resolve()
    })
    const badges = [...host.querySelectorAll('.badge')].map((b) => [b.textContent, b.className])
    expect(badges).toEqual([['unknown', 'badge ']])
    expect(host.textContent).toContain('no rate for ecs.p2s.2xlarge')
    expect(host.querySelector('.badge.ok')).toBeNull()
    expect(host.textContent).toContain('0 exceeded · 0 warning')
  })

  it('the Budgets page shows it unknown with its reason, never on track', async () => {
    await act(async () => {
      root = createRoot(host)
      root.render(<Budgets />)
    })
    await act(async () => {
      await Promise.resolve()
    })
    const badges = [...host.querySelectorAll('.badge')].map((b) => [b.textContent, b.className])
    expect(badges).toEqual([['unknown', 'badge ']])
    expect(host.textContent).toContain('no rate for ecs.p2s.2xlarge')
    expect(host.querySelector('.badge.ok')).toBeNull()
    const kpis = [...host.querySelectorAll('.kpi')].map((k) => [k.querySelector('.k')?.textContent, k.querySelector('.v')?.textContent, k.className])
    expect(kpis.slice(1)).toEqual([
      ['Exceeded', '0', 'kpi '],
      ['Warning', '0', 'kpi '],
      ['On track', '0', 'kpi '],
    ])
  })
})
