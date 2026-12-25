/**
 * useHandoverLink.test.tsx: a hand-over link lives five minutes, so it is
 * read when it is used. The history (the replayed stream and the events
 * read) may say THAT the hand-over fired; whichever source comes first,
 * the link it may still carry is never opened.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { act, renderHook, waitFor } from '@testing-library/react'
import { handoverSignal } from './useDeploymentEvents'
import { HANDOVER_READ_TIMEOUT_MS, useHandoverLink } from './useHandoverLink'

const FIRED_AT = '2026-05-04T15:00:00Z'
const DEAD = 'https://console.otech.example.test/auth/handover?token=DEAD'
const link = (n: number) => `https://console.otech.example.test/auth/handover?token=FRESH-${n}`

const originalLocation = window.location
const originalFetch = globalThis.fetch
let assign: ReturnType<typeof vi.fn>

function answer(status: number, body: unknown) {
  return { ok: status < 400, status, json: () => Promise.resolve(body) } as unknown as Response
}

beforeEach(() => {
  assign = vi.fn()
  delete (window as { location?: Location }).location
  ;(window as unknown as { location: Partial<Location> }).location = {
    ...originalLocation,
    assign: assign as unknown as Location['assign'],
  } as Location
})

afterEach(() => {
  ;(window as unknown as { location: Location }).location = originalLocation
  globalThis.fetch = originalFetch
  vi.useRealTimers()
})

describe('handoverSignal keeps the fact and drops the link', () => {
  const oldEvent = { handoverURL: DEAD }
  const record = { handoverFiredAt: FIRED_AT, handoverURL: link(1) }

  it.each([
    ['the old event first', [oldEvent, record]],
    ['the record first', [record, oldEvent]],
  ])('%s: the hand-over has fired and no link is held', (_name, order) => {
    const seen = order.map((source) => handoverSignal(source as never))
    for (const signal of seen) {
      expect(signal).not.toBeNull()
      expect(JSON.stringify(signal)).not.toContain('token=')
    }
  })

  it('a record without a hand-over gives no signal', () => {
    expect(handoverSignal({} as never)).toBeNull()
  })
})

describe('useHandoverLink', () => {
  it('reads the record at every use and bypasses the browser cache', async () => {
    let reads = 0
    const fetchSpy = vi.fn<typeof fetch>(() => {
      reads += 1
      return Promise.resolve(answer(200, { handoverURL: link(reads) }))
    })
    globalThis.fetch = fetchSpy

    const { result } = renderHook(() => useHandoverLink('dep-1'))
    expect(fetchSpy).not.toHaveBeenCalled()

    act(() => result.current.open())
    await waitFor(() => expect(assign).toHaveBeenCalledWith(link(1)))
    expect(String(fetchSpy.mock.calls[0][0])).toMatch(/\/v1\/deployments\/dep-1$/)
    expect(fetchSpy.mock.calls[0][1]?.cache).toBe('no-store')
  })

  it.each([
    ['the record has no link', () => Promise.resolve(answer(200, { handoverFiredAt: FIRED_AT }))],
    ['only the kept result has one', () => Promise.resolve(answer(200, { result: { handoverURL: DEAD } }))],
    ['the parent answers an error', () => Promise.resolve(answer(502, {}))],
    ['the visitor is signed out', () => Promise.resolve(answer(401, {}))],
    ['the network fails', () => Promise.reject(new TypeError('failed'))],
  ])('%s: says so and goes nowhere', async (_name, respond) => {
    globalThis.fetch = vi.fn(respond) as unknown as typeof fetch
    const { result } = renderHook(() => useHandoverLink('dep-1'))
    act(() => result.current.open())
    await waitFor(() => expect(result.current.phase).toBe('failed'))
    expect(result.current.problem).toBeTruthy()
    expect(assign).not.toHaveBeenCalled()
  })

  it('a parent that never answers ends in words, not in a spinner', async () => {
    vi.useFakeTimers()
    globalThis.fetch = vi.fn(
      (_input: RequestInfo | URL, init?: RequestInit) =>
        new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
        }),
    ) as unknown as typeof fetch
    const { result } = renderHook(() => useHandoverLink('dep-1'))
    act(() => result.current.open())
    expect(result.current.phase).toBe('opening')
    await act(async () => {
      await vi.advanceTimersByTimeAsync(HANDOVER_READ_TIMEOUT_MS + 1)
    })
    expect(result.current.phase).toBe('failed')
  })

  it('cancel during the read: the answer that comes later opens nothing', async () => {
    let release: (r: Response) => void = () => {}
    globalThis.fetch = vi.fn(
      () => new Promise<Response>((resolve) => { release = resolve }),
    ) as unknown as typeof fetch
    const { result } = renderHook(() => useHandoverLink('dep-1'))
    act(() => result.current.open())
    act(() => result.current.cancel())
    await act(async () => {
      release(answer(200, { handoverURL: link(1) }))
    })
    expect(assign).not.toHaveBeenCalled()
    expect(result.current.phase).toBe('idle')
  })
})
