/**
 * useLiveQuery.test.tsx — the hook of CTL-360: update on
 * event, coalescing of invalidations, the 60-second poll only while a stream is
 * disconnected, no poll and the client's staleTime for a query that depends on
 * no stream, one invalidation on reconnect, a reference-counted close, and
 * no stream at all in an Organization session (the one gate of the console).
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, renderHook } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { FakeEventSource } from '@/test/fakeEventSource'
import { LINGER_MS, resetLiveStreams } from './liveStream'
import {
  FALLBACK_POLL_MS,
  INVALIDATE_WINDOW_MS,
  useK8sEvents,
  useLiveQuery,
  type K8sStreamEvent,
  type LiveOptions,
} from './useLiveQuery'

const scope = vi.hoisted(() => ({ orgScoped: false, loading: false }))
vi.mock('@/shared/lib/useConsoleScope', () => ({
  useConsoleScope: () => ({ orgScoped: scope.orgScoped, org: scope.orgScoped ? 'acme' : null, loading: scope.loading }),
}))

let undo: () => void
let qc: QueryClient

beforeEach(() => {
  vi.useFakeTimers()
  undo = FakeEventSource.install()
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
})

afterEach(() => {
  cleanup()
  qc.clear()
  resetLiveStreams()
  undo()
  vi.useRealTimers()
  scope.orgScoped = false
  scope.loading = false
})

function wrapper({ children }: { children: ReactNode }) {
  return <QueryClientProvider client={qc}>{children}</QueryClientProvider>
}

/** A fetcher that answers its call count. */
function counter() {
  let n = 0
  const fn = vi.fn(async () => {
    n += 1
    return n
  })
  return fn
}

/** Mounts the hook; the render reads data and live, as a page does. */
function mount<T>(o: LiveOptions<T>) {
  return renderHook(
    () => {
      const r = useLiveQuery<T>(o)
      return { data: r.data, live: r.live }
    },
    { wrapper },
  )
}

/** Runs pending microtasks and timers up to ms, inside act. */
async function advance(ms: number): Promise<void> {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms)
  })
}

const ev = (kind: string, name: string, type: K8sStreamEvent['type'] = 'MODIFIED') => ({
  cluster: 'c1',
  kind,
  type,
  object: { metadata: { name, namespace: 'acme' } },
  at: 'now',
})

function k8s(): FakeEventSource {
  const live = FakeEventSource.live()
  expect(live, 'one open Kubernetes stream').toHaveLength(1)
  return live[0]
}

describe('useLiveQuery — update on event', () => {
  it('an event of a kind the query names invalidates it once its 250 ms window ends', async () => {
    const fetcher = counter()
    const { result } = mount({ queryKey: ['t', 'a'], queryFn: fetcher, sovereignId: 'd1', kinds: ['application'] })
    await advance(0)
    expect(fetcher).toHaveBeenCalledTimes(1)
    act(() => k8s().open())
    expect(result.current.live).toBe(true)
    act(() => k8s().emit('message', ev('application', 'wp')))
    await advance(INVALIDATE_WINDOW_MS - 1)
    expect(fetcher).toHaveBeenCalledTimes(1)
    await advance(1)
    expect(fetcher).toHaveBeenCalledTimes(2)
    await vi.waitFor(() => expect(result.current.data).toBe(2))
  })

  it('reduce updates the cached value in place, with no read; the same value back is no change', async () => {
    const fetcher = vi.fn(async () => ['wp'])
    const { result } = mount<string[]>({
      queryKey: ['t', 'b'],
      queryFn: fetcher,
      sovereignId: 'd1',
      kinds: ['application'],
      reduce: (cur, e) => {
        const name = (e.object['metadata'] as { name: string }).name
        if (name === 'other') return cur
        return cur === undefined ? undefined : [...cur, name]
      },
    })
    await advance(0)
    act(() => k8s().open())
    act(() => k8s().emit('message', ev('application', 'ghost', 'ADDED')))
    await advance(0)
    expect(result.current.data).toEqual(['wp', 'ghost'])
    const before = result.current.data
    act(() => k8s().emit('message', ev('application', 'other')))
    await advance(0)
    expect(result.current.data).toBe(before)
    await advance(FALLBACK_POLL_MS * 2)
    expect(fetcher).toHaveBeenCalledTimes(1)
  })
})

describe('useLiveQuery — coalescing', () => {
  it('three events inside one window make one read; an event after it makes the next', async () => {
    const fetcher = counter()
    mount({ queryKey: ['t', 'c'], queryFn: fetcher, sovereignId: 'd1', kinds: ['helmrelease'] })
    await advance(0)
    act(() => k8s().open())
    act(() => {
      k8s().emit('message', ev('helmrelease', 'a'))
      k8s().emit('message', ev('helmrelease', 'b'))
    })
    await advance(100)
    act(() => k8s().emit('message', ev('helmrelease', 'c')))
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
    act(() => k8s().emit('message', ev('helmrelease', 'd')))
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(3)
  })
})

describe('useLiveQuery — fallback poll while disconnected', () => {
  it('polls every 60 s while the stream is not open, and not at all once it is', async () => {
    const fetcher = counter()
    const { result } = mount({ queryKey: ['t', 'd'], queryFn: fetcher, sovereignId: 'd1', kinds: ['application'] })
    await advance(0)
    expect(result.current.live).toBe(false)
    await advance(FALLBACK_POLL_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
    act(() => k8s().open())
    expect(result.current.live).toBe(true)
    await advance(FALLBACK_POLL_MS * 3)
    expect(fetcher).toHaveBeenCalledTimes(2)
  })

  it('a query whose stream cannot open (no Sovereign) stays on the 60 s poll', async () => {
    const fetcher = counter()
    const { result } = mount({ queryKey: ['t', 'e'], queryFn: fetcher, sovereignId: '', kinds: ['application'] })
    await advance(0)
    expect(FakeEventSource.instances).toHaveLength(0)
    expect(result.current.live).toBe(false)
    await advance(FALLBACK_POLL_MS * 2)
    expect(fetcher).toHaveBeenCalledTimes(3)
  })

  it('a query that depends on no stream is not polled and keeps the client staleTime, so a remount reads it again', async () => {
    qc.setDefaultOptions({ queries: { retry: false, staleTime: 30_000 } })
    const fetcher = counter()
    const o = { queryKey: ['t', 'none'], queryFn: fetcher, sovereignId: 'd1' }
    const first = mount(o)
    await advance(0)
    expect(FakeEventSource.instances).toHaveLength(0)
    expect(first.result.current.live).toBe(true)
    await advance(FALLBACK_POLL_MS * 2)
    expect(fetcher).toHaveBeenCalledTimes(1)
    first.unmount()
    mount(o)
    await advance(0)
    expect(fetcher).toHaveBeenCalledTimes(2)
  })
})

describe('useLiveQuery — reconnect', () => {
  it('two mounted queries of one key are read once when the stream opens again, and the poll stops', async () => {
    const fetcher = counter()
    const o = { queryKey: ['t', 'f'], queryFn: fetcher, sovereignId: 'd1', kinds: ['application'] }
    mount(o)
    mount(o)
    await advance(0)
    expect(fetcher).toHaveBeenCalledTimes(1)
    act(() => k8s().open())
    act(() => k8s().fail())
    await advance(500)
    act(() => k8s().open())
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
    await advance(FALLBACK_POLL_MS * 2)
    expect(fetcher).toHaveBeenCalledTimes(2)
  })
})

describe('useLiveQuery — reference-counted close', () => {
  it('queries of one Sovereign share one EventSource, which closes after the last one unmounts', async () => {
    const a = mount({ queryKey: ['t', 'g1'], queryFn: counter(), sovereignId: 'd1', kinds: ['application'] })
    const b = mount({ queryKey: ['t', 'g2'], queryFn: counter(), sovereignId: 'd1', kinds: ['application'] })
    await advance(0)
    expect(FakeEventSource.instances).toHaveLength(1)
    a.unmount()
    await advance(LINGER_MS * 2)
    expect(FakeEventSource.live()).toHaveLength(1)
    b.unmount()
    await advance(LINGER_MS)
    expect(FakeEventSource.live()).toHaveLength(0)
  })
})

describe('useLiveQuery — jobs hints', () => {
  it('a hint the query accepts reads it again; another is ignored; resync always reads', async () => {
    const fetcher = counter()
    mount({
      queryKey: ['t', 'h'],
      queryFn: fetcher,
      sovereignId: '',
      jobsDeploymentId: 'dep1',
      jobsHint: (h) => h.kind !== 'log-appended',
    })
    await advance(0)
    const es = FakeEventSource.live()[0]
    act(() => es.open())
    act(() => es.emit('jobs', { deploymentId: 'dep1', jobId: '', executionId: 'x', kind: 'log-appended', seq: 1 }))
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(1)
    act(() => es.emit('jobs', { deploymentId: 'dep1', jobId: 'dep1:a', executionId: '', kind: 'job-upserted', seq: 2 }))
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
    act(() => es.emit('jobs', { deploymentId: 'dep1', jobId: '', executionId: '', kind: 'resync', seq: 3 }))
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(3)
  })
})

describe('useLiveQuery — the scope of the session', () => {
  it('an Organization session, and a session whose scope is loading, open neither stream and stay on the 60 s poll', async () => {
    for (const s of [{ orgScoped: true, loading: false }, { orgScoped: false, loading: true }]) {
      Object.assign(scope, s)
      const fetcher = counter()
      const heard = vi.fn()
      const q = mount({ queryKey: ['t', 'scope', s.loading], queryFn: fetcher, sovereignId: 'd1', kinds: ['application'], jobsDeploymentId: 'dep1' })
      const e = renderHook(() => useK8sEvents('d1', ['application'], heard), { wrapper })
      await advance(0)
      expect(FakeEventSource.instances).toHaveLength(0)
      expect(q.result.current.live).toBe(false)
      await advance(FALLBACK_POLL_MS * 2)
      expect(FakeEventSource.instances).toHaveLength(0)
      expect(fetcher).toHaveBeenCalledTimes(3)
      q.unmount()
      e.unmount()
    }
  })
})
