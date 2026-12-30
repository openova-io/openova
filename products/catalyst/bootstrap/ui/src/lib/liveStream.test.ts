/**
 * liveStream.test.ts — the shared streams of CTL-360: one
 * EventSource per stream endpoint and Sovereign, shared by reference count,
 * events routed by kind, back-off reconnect and the reconnect notice.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { FakeEventSource } from '@/test/fakeEventSource'
import { LINGER_MS, connectionCount, resetLiveStreams, subscribeCompliance, subscribeJobs, subscribeK8s, subscribeOps, type StreamListener } from './liveStream'

let undo: () => void

beforeEach(() => {
  vi.useFakeTimers()
  undo = FakeEventSource.install()
})

afterEach(() => {
  resetLiveStreams()
  undo()
  vi.useRealTimers()
})

function listener<E>() {
  const l = { events: [] as E[], states: [] as boolean[], reconnects: 0 }
  const s: StreamListener<E> = {
    event: (e) => l.events.push(e),
    state: (open) => l.states.push(open),
    reconnected: () => {
      l.reconnects += 1
    },
  }
  return { l, s }
}

/** Lets the microtask that connects a stream run. */
async function settle(): Promise<void> {
  await Promise.resolve()
  await Promise.resolve()
}

const app = (name: string) => ({ cluster: 'c1', kind: 'application', type: 'ADDED', object: { metadata: { name, namespace: 'acme' } }, at: 'now' })

describe('liveStream — one connection per stream endpoint and Sovereign', () => {
  it('two subscribers of one Sovereign share one EventSource that asks for the union of their kinds', async () => {
    const a = listener()
    const b = listener()
    subscribeK8s('d1', ['helmrelease', 'application'], a.s)
    subscribeK8s('d1', ['kustomization'], b.s)
    await settle()
    expect(FakeEventSource.instances).toHaveLength(1)
    const url = new URL(FakeEventSource.instances[0].url, 'http://x')
    expect(url.pathname).toMatch(/\/v1\/sovereigns\/d1\/k8s\/stream$/)
    expect(url.searchParams.get('kinds')).toBe('application,helmrelease,kustomization')
    expect(FakeEventSource.instances[0].withCredentials).toBe(true)
  })

  it('routes an object event only to the subscribers that name its kind, and drops the ready frame', async () => {
    const a = listener()
    const b = listener()
    subscribeK8s('d1', ['application'], a.s)
    subscribeK8s('d1', ['kustomization'], b.s)
    await settle()
    const es = FakeEventSource.instances[0]
    es.open()
    es.emit('message', { type: 'ready', cluster: 'c1', kinds: ['application'] })
    es.emit('message', app('wp'))
    expect(a.l.events).toHaveLength(1)
    expect(b.l.events).toHaveLength(0)
    expect(a.l.states).toEqual([false, true])
  })

  it('the jobs stream reads frames of event name jobs from /deployments/{id}/jobs/stream', async () => {
    const a = listener()
    subscribeJobs('dep1', a.s)
    await settle()
    const es = FakeEventSource.instances[0]
    expect(new URL(es.url, 'http://x').pathname).toMatch(/\/v1\/deployments\/dep1\/jobs\/stream$/)
    es.open()
    es.emit('message', { kind: 'job-upserted' })
    es.emit('jobs', { deploymentId: 'dep1', jobId: 'dep1:install-x', executionId: '', kind: 'job-upserted', seq: 1 })
    expect(a.l.events).toEqual([{ deploymentId: 'dep1', jobId: 'dep1:install-x', executionId: '', kind: 'job-upserted', seq: 1 }])
  })

  it('the compliance stream reads the change and resync frames of /sovereigns/{id}/compliance/stream and drops the others', async () => {
    const a = listener()
    subscribeCompliance('d1', a.s)
    await settle()
    const es = FakeEventSource.instances[0]
    expect(new URL(es.url, 'http://x').pathname).toMatch(/\/v1\/sovereigns\/d1\/compliance\/stream$/)
    es.open()
    const scopes = [{ scope: 'organization', id: 'acme' }, { scope: 'sovereign', id: '' }]
    es.emit('snapshot', { seq: 1, scopes, kinds: ['finding'] })
    es.emit('score', { type: 'score', cluster: 'c1', score: { scope: 'application', id: 'acme/web' } })
    es.emit('change', { seq: 2, cluster: 'c1', scopes: 'acme', kinds: ['finding'] })
    es.emit('change', { seq: 3, cluster: 'c1', scopes, kinds: ['finding'] })
    es.emit('resync', { seq: 4 })
    expect(a.l.events).toEqual([
      { type: 'change', seq: 3, cluster: 'c1', scopes, kinds: ['finding'] },
      { type: 'resync', seq: 4 },
    ])
  })

  it('the operations stream reads the hints of event name incident from /ops/stream, shared by its subscribers, and drops the others', async () => {
    const a = listener()
    const b = listener()
    subscribeOps(a.s)
    subscribeOps(b.s)
    await settle()
    expect(FakeEventSource.instances).toHaveLength(1)
    const es = FakeEventSource.instances[0]
    expect(new URL(es.url, 'http://x').pathname).toMatch(/\/v1\/ops\/stream$/)
    expect(es.withCredentials).toBe(true)
    es.open()
    es.emit('message', { organization: 'acme', kind: 'acknowledge' })
    es.emit('incident', { organization: 'acme' })
    es.emit('incident', { organization: 'acme', incidentId: 'inc-1', kind: 'merge' })
    es.emit('incident', { organization: 'acme', judgementId: 'jdg-1', kind: 'judgement' })
    const want = [
      { organization: 'acme', incidentId: 'inc-1', kind: 'merge' },
      { organization: 'acme', judgementId: 'jdg-1', kind: 'judgement' },
    ]
    expect(a.l.events).toEqual(want)
    expect(b.l.events).toEqual(want)
  })
})

describe('liveStream — reference-counted close', () => {
  it('stays open while one subscriber is left and closes LINGER_MS after the last one leaves', async () => {
    const a = listener()
    const b = listener()
    const offA = subscribeK8s('d1', ['application'], a.s)
    const offB = subscribeK8s('d1', ['application'], b.s)
    await settle()
    const es = FakeEventSource.instances[0]
    es.open()
    offA()
    await vi.advanceTimersByTimeAsync(LINGER_MS + 10)
    expect(es.closed).toBe(false)
    offB()
    await vi.advanceTimersByTimeAsync(LINGER_MS - 10)
    expect(es.closed).toBe(false)
    await vi.advanceTimersByTimeAsync(20)
    expect(es.closed).toBe(true)
    expect(connectionCount()).toBe(0)
  })

  it('a subscriber that comes back within LINGER_MS keeps the same connection, already open', async () => {
    const a = listener()
    const off = subscribeK8s('d1', ['application'], a.s)
    await settle()
    FakeEventSource.instances[0].open()
    off()
    await vi.advanceTimersByTimeAsync(LINGER_MS / 2)
    const b = listener()
    subscribeK8s('d1', ['application'], b.s)
    await settle()
    await vi.advanceTimersByTimeAsync(LINGER_MS)
    expect(FakeEventSource.instances).toHaveLength(1)
    expect(FakeEventSource.live()).toHaveLength(1)
    expect(b.l.states).toEqual([true])
  })
})

describe('liveStream — reconnect', () => {
  it('a failed stream connects again after a back-off; a subscriber that had it open hears one reconnect', async () => {
    const a = listener()
    subscribeK8s('d1', ['application'], a.s)
    await settle()
    FakeEventSource.instances[0].open()
    expect(a.l.reconnects).toBe(0)
    FakeEventSource.instances[0].fail()
    expect(a.l.states).toEqual([false, true, false])
    await vi.advanceTimersByTimeAsync(499)
    expect(FakeEventSource.instances).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(FakeEventSource.instances).toHaveLength(2)
    FakeEventSource.instances[1].open()
    expect(a.l.reconnects).toBe(1)
    expect(a.l.states).toEqual([false, true, false, true])
  })

  it('the back-off doubles while the stream keeps failing', async () => {
    const a = listener()
    subscribeK8s('d1', ['application'], a.s)
    await settle()
    FakeEventSource.instances[0].fail()
    await vi.advanceTimersByTimeAsync(500)
    FakeEventSource.instances[1].fail()
    await vi.advanceTimersByTimeAsync(999)
    expect(FakeEventSource.instances).toHaveLength(2)
    await vi.advanceTimersByTimeAsync(1)
    expect(FakeEventSource.instances).toHaveLength(3)
    expect(a.l.reconnects).toBe(0)
  })

  it('a subscriber with a kind the open connection lacks makes it connect again with the wider list', async () => {
    const a = listener()
    subscribeK8s('d1', ['application'], a.s)
    await settle()
    const first = FakeEventSource.instances[0]
    first.open()
    const b = listener()
    subscribeK8s('d1', ['kustomization'], b.s)
    await settle()
    expect(first.closed).toBe(true)
    const second = FakeEventSource.instances[1]
    expect(new URL(second.url, 'http://x').searchParams.get('kinds')).toBe('application,kustomization')
    second.open()
    expect(a.l.reconnects).toBe(1)
    expect(b.l.reconnects).toBe(0)
  })
})
