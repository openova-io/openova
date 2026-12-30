// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const mode = vi.hoisted(() => ({ mode: 'sovereign' }))
vi.mock('./detectMode', () => ({ DETECTED_MODE: mode }))

import { checkSession, openEventSource, resetSessionEnd, sessionEndNotice } from './sessionEnded'

class FakeSource extends EventTarget {
  readyState = 1
  readonly url: string
  readonly init?: EventSourceInit
  constructor(url: string, init?: EventSourceInit) {
    super()
    this.url = url
    this.init = init
  }
}

const reload = vi.fn()
const originalLocation = window.location
let whoami = 200
const settle = () => vi.waitFor(() => expect(fetch).toHaveBeenCalled())
const open = () => openEventSource('/api/v1/x/stream') as unknown as FakeSource

beforeEach(() => {
  mode.mode = 'sovereign'
  resetSessionEnd()
  sessionStorage.clear()
  reload.mockClear()
  vi.stubGlobal('EventSource', FakeSource)
  vi.stubGlobal('fetch', vi.fn(async () => new Response('{}', { status: whoami })))
  Object.defineProperty(window, 'location', { configurable: true, value: { ...originalLocation, reload } })
})

afterEach(() => {
  Object.defineProperty(window, 'location', { configurable: true, value: originalLocation })
  vi.unstubAllGlobals()
})

describe('an open page whose session ends', () => {
  it('goes to the sign-in when the stream says that the key was renewed, and says why', async () => {
    whoami = 401
    open().dispatchEvent(new MessageEvent('session-ended', { data: '{}' }))
    await vi.waitFor(() => expect(reload).toHaveBeenCalledTimes(1))
    expect(sessionEndNotice()).toBe(
      'The console has a new signing key, so your session ended. Sign in again to continue.',
    )
  })

  it('goes to the sign-in when a stream is refused, once for all its streams', async () => {
    whoami = 401
    for (const es of [open(), open(), open()]) {
      es.readyState = 2
      es.dispatchEvent(new Event('error'))
    }
    await vi.waitFor(() => expect(reload).toHaveBeenCalledTimes(1))
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(sessionEndNotice()).toBe('Your session has ended. Sign in again to continue.')
  })

  it.each([200, 503])('stays when the session check answers %i', async (status) => {
    whoami = status
    open().dispatchEvent(new MessageEvent('session-ended'))
    await settle()
    await new Promise((r) => setTimeout(r, 0))
    expect(reload).not.toHaveBeenCalled()
    expect(sessionEndNotice()).toBe('')
  })

  it('asks nothing for a stream that only lost its connection', () => {
    const es = open()
    es.readyState = 0
    es.dispatchEvent(new Event('error'))
    expect(fetch).not.toHaveBeenCalled()
  })

  it('does nothing on the mothership', async () => {
    mode.mode = 'catalyst-zero'
    whoami = 401
    await checkSession()
    expect(fetch).not.toHaveBeenCalled()
    expect(reload).not.toHaveBeenCalled()
  })

  it('gives the reason to the sign-in that follows, not to a later one', () => {
    sessionStorage.setItem('catalyst:session-ended', JSON.stringify({ why: 'ended', at: Date.now() - 6 * 60_000 }))
    expect(sessionEndNotice()).toBe('')
    sessionStorage.setItem('catalyst:session-ended', JSON.stringify({ why: '<b>no</b>', at: Date.now() }))
    expect(sessionEndNotice()).toBe('')
  })
})
