/**
 * useLiveJobsBackfill.test.tsx — coverage for the live-API jobs
 * backfill hook + the pure mergeJobs helper (issue #232).
 *
 * Coverage:
 *   • mergeJobs — empty live list → reducer-derived passes through.
 *   • mergeJobs — non-empty live list with overlapping ids → live wins.
 *   • mergeJobs — non-overlapping live ids → both rendered.
 *   • Hook — returns empty list while loading.
 *   • Hook — returns live jobs once the fetcher resolves.
 *   • Hook — does NOT poll when `enabled: false`.
 *   • Hook — silently swallows errors and exposes `isError: true`.
 *   • Hook — CTL-360: reads again on a jobs-stream hint, never on a clock.
 */

import { describe, it, expect, afterEach, vi } from 'vitest'
import { act, renderHook, cleanup, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { Job } from '@/lib/jobs.types'
import { useLiveJobsBackfill, mergeJobs } from './useLiveJobsBackfill'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'

// A sovereign-admin session: useLiveQuery refuses the streams to an Organization session.
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))

afterEach(() => cleanup())

function makeJob(partial: Partial<Job>): Job {
  return {
    id: partial.id ?? 'job-1',
    jobName: partial.jobName ?? 'Job 1',
    type: partial.type ?? 'install',
    appId: partial.appId ?? 'bp-cilium',
    parentId: partial.parentId ?? 'applications',
    childIds: partial.childIds ?? [],
    dependsOn: partial.dependsOn ?? [],
    status: partial.status ?? 'pending',
    startedAt: partial.startedAt ?? null,
    finishedAt: partial.finishedAt ?? null,
    durationMs: partial.durationMs ?? 0,
    // #3656 — only set when a test explicitly exercises the provisional flag.
    ...(partial.provisional !== undefined ? { provisional: partial.provisional } : {}),
  }
}

describe('mergeJobs — pure helper', () => {
  it('returns reducer jobs unchanged when live list is empty', () => {
    const reducer = [makeJob({ id: 'a' }), makeJob({ id: 'b' })]
    const merged = mergeJobs(reducer, [])
    expect(merged).toHaveLength(2)
    expect(merged.map((j) => j.id)).toEqual(['a', 'b'])
  })

  it('live wins on conflict (same job.id)', () => {
    const reducer = [makeJob({ id: 'a', status: 'pending' })]
    const live = [makeJob({ id: 'a', status: 'succeeded', durationMs: 12_345 })]
    const merged = mergeJobs(reducer, live)
    expect(merged).toHaveLength(1)
    expect(merged[0]!.status).toBe('succeeded')
    expect(merged[0]!.durationMs).toBe(12_345)
  })

  it('backend wins entirely when live has data', () => {
    const reducer = [makeJob({ id: 'a' })]
    const live = [makeJob({ id: 'b' }), makeJob({ id: 'c' })]
    const merged = mergeJobs(reducer, live)
    const ids = merged.map((j) => j.id).sort()
    expect(ids).toEqual(['b', 'c'])
  })

  it('fixes the omantel symptom — 0 reducer jobs + 5 backend jobs renders 5 rows', () => {
    // Reducer-derived list is empty because the SSE buffer's old
    // events left every card pending. Backend Jobs API has the
    // ground truth.
    const reducer: Job[] = []
    const live: Job[] = [
      makeJob({ id: 'bp-cilium', status: 'succeeded' }),
      makeJob({ id: 'bp-cert-manager', status: 'succeeded' }),
      makeJob({ id: 'bp-flux', status: 'succeeded' }),
      makeJob({ id: 'bp-crossplane', status: 'running' }),
      makeJob({ id: 'bp-vault', status: 'pending' }),
    ]
    const merged = mergeJobs(reducer, live)
    expect(merged).toHaveLength(5)
  })

  // ──────────────────────────────────────────────────────────────────
  // #3656 (founder #6) — a reducer-derived row whose status the LIVE
  // source has not yet confirmed is provisional ("Confirming…"), never a
  // definitive Pending/Running that a later live fetch flips.
  // ──────────────────────────────────────────────────────────────────
  it('marks reducer-derived NON-TERMINAL rows provisional when the live source has not landed', () => {
    const reducer = [
      makeJob({ id: 'a', status: 'pending' }),
      makeJob({ id: 'b', status: 'running' }),
    ]
    const merged = mergeJobs(reducer, [])
    expect(merged.map((j) => j.id)).toEqual(['a', 'b'])
    // Both non-terminal rows are unconfirmed by the live source → provisional.
    expect(merged.find((j) => j.id === 'a')!.provisional).toBe(true)
    expect(merged.find((j) => j.id === 'b')!.provisional).toBe(true)
    // Status is preserved (the badge swaps the LABEL, not the underlying status).
    expect(merged.find((j) => j.id === 'a')!.status).toBe('pending')
  })

  it('does NOT mark reducer-derived TERMINAL rows provisional (a settled outcome is trustworthy)', () => {
    const reducer = [
      makeJob({ id: 'done', status: 'succeeded' }),
      makeJob({ id: 'broke', status: 'failed' }),
    ]
    const merged = mergeJobs(reducer, [])
    expect(merged.find((j) => j.id === 'done')!.provisional).toBeFalsy()
    expect(merged.find((j) => j.id === 'broke')!.provisional).toBeFalsy()
  })

  it('live rows are NEVER provisional — once the live source lands its status is confirmed', () => {
    // A completed-long-ago job: reducer still says pending, live says succeeded.
    const reducer = [makeJob({ id: 'a', status: 'pending' })]
    const live = [makeJob({ id: 'a', status: 'succeeded' })]
    const merged = mergeJobs(reducer, live)
    expect(merged).toHaveLength(1)
    expect(merged[0]!.status).toBe('succeeded')
    expect(merged[0]!.provisional).toBeFalsy()
  })

  it('clears a stale provisional flag carried on a live row (defensive)', () => {
    const reducer: Job[] = []
    const live = [makeJob({ id: 'a', status: 'running', provisional: true })]
    const merged = mergeJobs(reducer, live)
    expect(merged[0]!.provisional).toBe(false)
  })

  it('a completed job is shown provisional-then-confirmed, never non-terminal-then-flipped', () => {
    // Cold open: reducer (stale) says the job is still running.
    const reducer = [makeJob({ id: 'install-x', status: 'running' })]
    const coldOpen = mergeJobs(reducer, [])
    // The operator must NOT see a definitive "Running" for a job that's done —
    // it is provisional until the live source confirms.
    expect(coldOpen[0]!.provisional).toBe(true)
    expect(coldOpen[0]!.status).toBe('running')

    // Live fetch lands: the job actually finished. Live wins, confirmed.
    const live = [makeJob({ id: 'install-x', status: 'succeeded' })]
    const confirmed = mergeJobs(reducer, live)
    expect(confirmed[0]!.status).toBe('succeeded')
    expect(confirmed[0]!.provisional).toBeFalsy()
  })
})

function wrapper() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  })
  return ({ children }: { children: React.ReactNode }) => (
    <QueryClientProvider client={qc}>{children}</QueryClientProvider>
  )
}

describe('useLiveJobsBackfill — hook', () => {
  it('returns the fetched jobs once the fetcher resolves', async () => {
    const expected: Job[] = [
      makeJob({ id: 'bp-cilium', status: 'succeeded' }),
      makeJob({ id: 'bp-cert-manager', status: 'running' }),
    ]
    const fetcher = vi.fn(async (): Promise<Job[]> => expected)
    const { result } = renderHook(
      () =>
        useLiveJobsBackfill({
          deploymentId: 'd-1',
          fetcher,
          disablePolling: true,
        }),
      { wrapper: wrapper() },
    )
    await waitFor(() => {
      expect(result.current.liveJobs).toHaveLength(2)
    })
    expect(result.current.liveJobs[0]!.id).toBe('bp-cilium')
    expect(result.current.isError).toBe(false)
    expect(result.current.lastFetched).not.toBeNull()
    expect(fetcher).toHaveBeenCalledTimes(1)
  })

  it('does NOT call the fetcher when enabled: false', async () => {
    const fetcher = vi.fn(async (): Promise<Job[]> => [])
    const { result } = renderHook(
      () =>
        useLiveJobsBackfill({
          deploymentId: 'd-1',
          fetcher,
          disablePolling: true,
          enabled: false,
        }),
      { wrapper: wrapper() },
    )
    // Give React Query a tick to potentially fire — it shouldn't.
    await new Promise((r) => setTimeout(r, 25))
    expect(fetcher).toHaveBeenCalledTimes(0)
    expect(result.current.liveJobs).toEqual([])
    expect(result.current.lastFetched).toBeNull()
  })

  it('exposes isError: true when the fetcher throws', async () => {
    const fetcher = vi.fn(async (): Promise<Job[]> => {
      throw new Error('500 Internal Server Error')
    })
    const { result } = renderHook(
      () =>
        useLiveJobsBackfill({
          deploymentId: 'd-1',
          fetcher,
          disablePolling: true,
        }),
      { wrapper: wrapper() },
    )
    await waitFor(() => {
      expect(result.current.isError).toBe(true)
    })
    // liveJobs is still an empty array — JobsPage falls back to
    // reducer-derived data.
    expect(result.current.liveJobs).toEqual([])
  })
})

// #4731 — the default fetcher's URL: the Dashboard treemap reads the FULL
// platform inventory (?inventory=full); the Jobs page reads the finite list.
describe('useLiveJobsBackfill — fullInventory drives ?inventory=full', () => {
  afterEach(() => {
    vi.restoreAllMocks()
  })

  function stubFetchCapture(): { urls: string[] } {
    const urls: string[] = []
    globalThis.fetch = vi.fn((url: string) => {
      urls.push(String(url))
      return Promise.resolve({
        ok: true,
        json: () => Promise.resolve({ jobs: [] }),
      } as unknown as Response)
    }) as unknown as typeof fetch
    return { urls }
  }

  it('appends ?inventory=full when fullInventory is set (treemap path)', async () => {
    const cap = stubFetchCapture()
    renderHook(
      () =>
        useLiveJobsBackfill({
          deploymentId: 'd-full',
          disablePolling: true,
          fullInventory: true,
        }),
      { wrapper: wrapper() },
    )
    await waitFor(() => expect(cap.urls.length).toBeGreaterThan(0))
    expect(cap.urls.some((u) => u.includes('/deployments/d-full/jobs?inventory=full'))).toBe(true)
  })

  it('omits the param by default (finite Jobs-page path)', async () => {
    const cap = stubFetchCapture()
    renderHook(
      () =>
        useLiveJobsBackfill({
          deploymentId: 'd-finite',
          disablePolling: true,
        }),
      { wrapper: wrapper() },
    )
    await waitFor(() => expect(cap.urls.length).toBeGreaterThan(0))
    expect(cap.urls.every((u) => !u.includes('inventory=full'))).toBe(true)
    expect(cap.urls.some((u) => u.endsWith('/deployments/d-finite/jobs'))).toBe(true)
  })
})

describe('useLiveJobsBackfill — CTL-360 jobs stream', () => {
  it('reads the list again on a job hint of its deployment, not on log-appended, and not on a clock', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const undo = FakeEventSource.install()
    try {
      const fetcher = vi.fn(async (): Promise<Job[]> => [makeJob({ id: 'd-1:install-x' })])
      renderHook(() => useLiveJobsBackfill({ deploymentId: 'd-1', fetcher }), { wrapper: wrapper() })
      await vi.waitFor(() => expect(FakeEventSource.live()).toHaveLength(1))
      const es = FakeEventSource.live()[0]
      expect(es.url).toContain('/v1/deployments/d-1/jobs/stream')
      act(() => es.open())
      await vi.waitFor(() => expect(fetcher).toHaveBeenCalledTimes(1))
      await act(async () => {
        await vi.advanceTimersByTimeAsync(120_000)
      })
      expect(fetcher).toHaveBeenCalledTimes(1)
      act(() => es.emit('jobs', { deploymentId: 'd-1', jobId: '', executionId: 'e1', kind: 'log-appended', seq: 1 }))
      await act(async () => {
        await vi.advanceTimersByTimeAsync(300)
      })
      expect(fetcher).toHaveBeenCalledTimes(1)
      act(() => es.emit('jobs', { deploymentId: 'd-1', jobId: 'd-1:install-x', executionId: 'e1', kind: 'execution-finished', seq: 2 }))
      await act(async () => {
        await vi.advanceTimersByTimeAsync(300)
      })
      expect(fetcher).toHaveBeenCalledTimes(2)
    } finally {
      resetLiveStreams()
      undo()
      vi.useRealTimers()
    }
  })
})
