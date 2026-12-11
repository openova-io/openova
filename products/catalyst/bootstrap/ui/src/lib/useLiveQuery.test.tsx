/**
 * useLiveQuery.test.tsx — the hook of CTL-360: update on
 * event, coalescing of invalidations, the 60-second poll only while a stream is
 * disconnected, no poll and the client's staleTime for a query that depends on
 * no stream, one invalidation on reconnect, a reference-counted close, and
 * no stream at all in an Organization session (the one gate of the console).
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, renderHook } from '@testing-library/react'
import { QueryClient, QueryClientProvider, focusManager } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { FakeEventSource } from '@/test/fakeEventSource'
import { ALL_SUBJECTS_WINDOW_MS, SOVEREIGN, useAllSubjects, useSubjects } from '@/pages/sovereign/posture/api'
import { installFetch } from '@/pages/sovereign/posture/fixture'
import { LINGER_MS, ORGANIZATION_HUB, resetLiveStreams } from './liveStream'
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
  vi.unstubAllGlobals()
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

describe('useLiveQuery — the operations stream (AIP-228)', () => {
  const hint = (kind: string, incidentId?: string) => ({ organization: 'acme', kind, ...(incidentId ? { incidentId } : {}) })

  it('opens the operations stream, reads again on a hint the query accepts, ignores another, polls only while it is closed, reads once when it opens again, and reads nothing on a window focus while it is open', async () => {
    const fetcher = counter()
    const { result } = mount({ queryKey: ['t', 'ops'], queryFn: fetcher, sovereignId: '', ops: (h) => h.incidentId === 'inc-1' })
    await advance(0)
    const es = FakeEventSource.live()
    expect(es).toHaveLength(1)
    expect(es[0].url).toContain('/v1/ops/stream')
    expect(result.current.live).toBe(false)
    await advance(FALLBACK_POLL_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
    act(() => es[0].open())
    expect(result.current.live).toBe(true)
    act(() => es[0].emit('incident', hint('acknowledge', 'inc-2')))
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
    act(() => es[0].emit('incident', hint('resolve', 'inc-1')))
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(3)
    await advance(FALLBACK_POLL_MS * 2)
    expect(fetcher).toHaveBeenCalledTimes(3)
    // The open stream keeps the value current: a window focus reads nothing (the client's staleTime is 0).
    act(() => {
      focusManager.setFocused(false)
      focusManager.setFocused(true)
      focusManager.setFocused(undefined)
    })
    await advance(10)
    expect(fetcher).toHaveBeenCalledTimes(3)
    // The hints of the time it was closed are lost: it reads once when it opens again.
    act(() => es[0].fail())
    expect(result.current.live).toBe(false)
    await advance(500)
    const again = FakeEventSource.live()
    expect(again).toHaveLength(1)
    act(() => again[0].open())
    expect(result.current.live).toBe(true)
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(4)
  })

  it('ops: true reads again on every hint, also a judgement one without an incident', async () => {
    const fetcher = counter()
    mount({ queryKey: ['t', 'ops-all'], queryFn: fetcher, sovereignId: '', ops: true })
    await advance(0)
    const es = FakeEventSource.live()[0]
    act(() => es.open())
    act(() => es.emit('incident', hint('judgement')))
    await advance(INVALIDATE_WINDOW_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
  })

  it('an Organization session opens no operations stream and stays on the 60 s poll', async () => {
    scope.orgScoped = true
    const fetcher = counter()
    const { result } = mount({ queryKey: ['t', 'ops-org'], queryFn: fetcher, sovereignId: '', ops: true })
    await advance(0)
    expect(FakeEventSource.instances).toHaveLength(0)
    expect(result.current.live).toBe(false)
    await advance(FALLBACK_POLL_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
  })
})

describe('useLiveQuery — the compliance stream (CMP-052)', () => {
  const change = (scopes: Array<[string, string]>, kinds = ['finding']) => ({ seq: 1, cluster: 'c1', scopes: scopes.map(([scope, id]) => ({ scope, id })), kinds })

  it('a change frame invalidates a query whose scope it names (a workload id without regard to case), not one of another scope', async () => {
    const acme = counter()
    const web = counter()
    const other = counter()
    mount({ queryKey: ['p', 'acme'], queryFn: acme, sovereignId: 'd1', compliance: { scope: 'organization', id: 'acme' } })
    mount({ queryKey: ['p', 'web'], queryFn: web, sovereignId: 'd1', compliance: { scope: 'workload', id: 'c1/acme/deployment/web' } })
    mount({ queryKey: ['p', 'other'], queryFn: other, sovereignId: 'd1', compliance: { scope: 'organization', id: 'other' } })
    await advance(0)
    const es = FakeEventSource.live()
    expect(es, 'the three queries share one compliance stream').toHaveLength(1)
    expect(new URL(es[0].url, 'http://x').pathname).toMatch(/\/v1\/sovereigns\/d1\/compliance\/stream$/)
    act(() => es[0].open())
    act(() => es[0].emit('change', change([['workload', 'c1/acme/Deployment/web'], ['organization', 'acme'], ['sovereign', '']])))
    await advance(INVALIDATE_WINDOW_MS)
    expect([acme.mock.calls.length, web.mock.calls.length, other.mock.calls.length]).toEqual([2, 2, 1])
  })

  it('true reads the Sovereign scope, which every change frame names; a policy frame and a resync reach every scope', async () => {
    const all = counter()
    const other = counter()
    mount({ queryKey: ['p', 'all'], queryFn: all, sovereignId: 'd1', compliance: true })
    mount({ queryKey: ['p', 'o2'], queryFn: other, sovereignId: 'd1', compliance: { scope: 'organization', id: 'other' } })
    await advance(0)
    const es = FakeEventSource.live()[0]
    act(() => es.open())
    act(() => es.emit('change', change([['organization', 'acme'], ['sovereign', '']])))
    await advance(INVALIDATE_WINDOW_MS)
    expect([all.mock.calls.length, other.mock.calls.length]).toEqual([2, 1])
    act(() => es.emit('change', change([['sovereign', '']], ['policy'])))
    await advance(INVALIDATE_WINDOW_MS)
    expect([all.mock.calls.length, other.mock.calls.length]).toEqual([3, 2])
    act(() => es.emit('resync', { seq: 9 }))
    await advance(INVALIDATE_WINDOW_MS)
    expect([all.mock.calls.length, other.mock.calls.length]).toEqual([4, 3])
  })

  it('polls every 60 s until the compliance stream opens, and not after', async () => {
    const fetcher = counter()
    const { result } = mount({ queryKey: ['p', 'poll'], queryFn: fetcher, sovereignId: 'd1', compliance: true })
    await advance(0)
    expect(result.current.live).toBe(false)
    await advance(FALLBACK_POLL_MS)
    expect(fetcher).toHaveBeenCalledTimes(2)
    act(() => FakeEventSource.live()[0].open())
    expect(result.current.live).toBe(true)
    await advance(FALLBACK_POLL_MS * 2)
    expect(fetcher).toHaveBeenCalledTimes(2)
  })

  it('a burst of frames makes one read of every page of the subjects in its window, never over one in flight; one page reads again at once', async () => {
    installFetch()
    const answer = globalThis.fetch
    const started: string[] = []
    // A read of every page (limit 500) lasts 12 s, longer than the window.
    vi.stubGlobal('fetch', (u: string, init?: RequestInit) => {
      started.push(u)
      return u.includes('limit=500') ? new Promise((r) => setTimeout(() => r(answer(u, init)), 12_000)) : answer(u, init)
    })
    const reads = (limit: number) => started.filter((u) => u.endsWith(`limit=${limit}`)).length
    renderHook(() => [useAllSubjects('d1', SOVEREIGN, '', {}), useSubjects('d1', SOVEREIGN, '', {})], { wrapper })
    await advance(0)
    act(() => FakeEventSource.live()[0].open())
    for (let i = 0; i < 5; i++) {
      act(() => FakeEventSource.live()[0].emit('change', change([['sovereign', '']])))
      await advance(ALL_SUBJECTS_WINDOW_MS / 5)
    }
    expect([reads(100), reads(500)], 'each frame read the page again; the window ended over the first full read').toEqual([6, 1])
    await advance(ALL_SUBJECTS_WINDOW_MS - 1)
    expect(reads(500)).toBe(1)
    await advance(1)
    expect(reads(500), 'five frames, one read of every page').toBe(2)
  })
})

describe('useLiveQuery — the scope of the session', () => {
  it('an Organization session, and a session whose scope is loading, open neither stream and stay on the 60 s poll', async () => {
    for (const s of [{ orgScoped: true, loading: false }, { orgScoped: false, loading: true }]) {
      Object.assign(scope, s)
      const fetcher = counter()
      const heard = vi.fn()
      const q = mount({ queryKey: ['t', 'scope', s.loading], queryFn: fetcher, sovereignId: 'd1', kinds: ['application'], jobsDeploymentId: 'dep1', compliance: true })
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

  it('an Organization session opens the compliance stream of its own Organization for the hub, and an open stream ends the poll', async () => {
    scope.orgScoped = true
    const fetcher = counter()
    const q = mount({ queryKey: ['t', 'hub'], queryFn: fetcher, sovereignId: ORGANIZATION_HUB, compliance: true })
    await advance(0)
    expect(FakeEventSource.instances.map((i) => new URL(i.url, 'http://console.test').pathname)).toEqual(['/api/v1/org/compliance/stream'])
    expect(q.result.current.live).toBe(false)
    act(() => FakeEventSource.live()[0].open())
    expect(q.result.current.live).toBe(true)
    await advance(FALLBACK_POLL_MS * 2)
    expect(fetcher).toHaveBeenCalledTimes(1)
  })

  it('a hub query that also hears kinds of the cluster opens no stream of the cluster, so it is not live and stays on the 60 s poll', async () => {
    scope.orgScoped = true
    const fetcher = counter()
    const q = mount({ queryKey: ['t', 'hub-kinds'], queryFn: fetcher, sovereignId: ORGANIZATION_HUB, kinds: ['compliancemodel'] })
    const heard = vi.fn()
    const e = renderHook(() => useK8sEvents(ORGANIZATION_HUB, ['compliancemodel'], heard), { wrapper })
    await advance(0)
    expect(FakeEventSource.instances).toHaveLength(0)
    expect(q.result.current.live).toBe(false)
    await advance(FALLBACK_POLL_MS * 2)
    expect(fetcher).toHaveBeenCalledTimes(3)
    expect(heard).not.toHaveBeenCalled()
    e.unmount()
  })
})
