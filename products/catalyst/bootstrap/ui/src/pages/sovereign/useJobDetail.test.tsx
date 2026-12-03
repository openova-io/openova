/**
 * useJobDetail.test.tsx — CTL-360: the job detail is pushed. It reads again on
 * a hint of the deployment's jobs stream about its own job (the store's id
 * "<deploymentId>:<jobName>", or the bare name the page may hold), not on a
 * hint about another job, not on log-appended, and not on a clock.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, renderHook } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'
import { useJobDetail } from './useJobDetail'

// A sovereign-admin session: useLiveQuery refuses the streams to an Organization session.
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

let undo: () => void

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  undo = FakeEventSource.install()
})

afterEach(() => {
  cleanup()
  resetLiveStreams()
  undo()
  vi.useRealTimers()
})

function wrapper({ children }: { children: ReactNode }) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return <QueryClientProvider client={qc}>{children}</QueryClientProvider>
}

async function advance(ms: number): Promise<void> {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
  })
}

const hint = (kind: string, jobId: string) => ({ deploymentId: 'd-1', jobId, executionId: 'e1', kind, seq: 1 })

describe('useJobDetail — CTL-360 jobs stream', () => {
  it('reads again on a hint about its job only', async () => {
    const fetcher = vi.fn(async () => ({ job: undefined, executions: [] }))
    renderHook(() => useJobDetail({ deploymentId: 'd-1', jobId: 'install-x', fetcher }), { wrapper })
    await vi.waitFor(() => expect(FakeEventSource.live()).toHaveLength(1))
    const es = FakeEventSource.live()[0]
    expect(es.url).toContain('/v1/deployments/d-1/jobs/stream')
    act(() => es.open())
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(1))
    await advance(120_000)
    expect(fetcher, 'no read on a clock while the stream is open').toHaveBeenCalledTimes(1)
    act(() => es.emit('jobs', hint('job-upserted', 'd-1:install-y')))
    act(() => es.emit('jobs', hint('log-appended', '')))
    await advance(300)
    expect(fetcher).toHaveBeenCalledTimes(1)
    act(() => es.emit('jobs', hint('execution-started', 'd-1:install-x')))
    await advance(300)
    expect(fetcher).toHaveBeenCalledTimes(2)
  })
})
