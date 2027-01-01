/**
 * MetricsPanel.unknown.test.tsx — CTL-617: without a source the panel says the
 * figures are not known; with one it names how many pods they cover.
 */
import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'

import type { MetricsResponse } from '@/pages/sovereign/cloud-list/resource.api'

import { MetricsPanel } from './MetricsPanel'

afterEach(cleanup)

function show(part: Partial<MetricsResponse>) {
  const initial: MetricsResponse = {
    kind: 'deployment', name: 'wp', current: {}, series: [], source: 'unavailable', ...part,
  }
  render(<MetricsPanel deploymentId="d" kind="deployment" ns="default" name="wp" initial={initial} />)
}

describe('MetricsPanel without a measurement', () => {
  it('says not known and shows no figure', () => {
    show({})
    expect(screen.getByTestId('metrics-panel-unavailable').textContent).toContain('not known')
    expect(screen.queryByTestId('metrics-panel-cpu')).toBeNull()
  })

  it('shows what the time-series store measured', () => {
    show({ source: 'mimir', current: { cpuMilli: 12, memBytes: 1024 } })
    expect(screen.getByTestId('metrics-panel-cpu').textContent).toContain('12m')
  })

  it('names the pods that were not measured', () => {
    show({ source: 'metrics.k8s.io', current: { cpuMilli: 12, memBytes: 1024, podCount: 3, measuredPods: 2 } })
    expect(screen.getByTestId('metrics-panel-podcount').textContent).toBe('Aggregated across 2 of 3 pods.')
  })
})
