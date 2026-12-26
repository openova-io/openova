/**
 * ModelAccessSection.test.tsx: Settings → Model access, driven by clicks against a stand-in of the route
 * /api/v1/sovereign/simulation-credential: what each state says, storing a key (the body, the cleared field,
 * the second look), what is refused before it is sent, and each refusal of the route.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent, act } from '@testing-library/react'
import { ModelAccessSection } from './ModelAccessSection'

const STORED = '2026-01-05T10:00:00Z'
const LATER = '2026-01-05T10:00:20Z'
const EARLIER = '2026-01-05T09:00:00Z'
const KEY = 'sk-ant-api03-not-a-real-key'

type Answer = { status: number; body: unknown }
const answers: Answer[] = []
const calls: { method: string; body?: string }[] = []

const access = (axon: Record<string, string>, stored: object = { version: 1, updatedAt: STORED }): Answer => ({
  status: 200,
  body: { stored, axon },
})
const ABSENT = access({ state: 'absent' }, { version: 0, updatedAt: '' })

/** Shows the section over the given answers; the last one is given again and again. */
async function show(...given: Answer[]) {
  answers.push(...given)
  render(<ModelAccessSection />)
  await act(async () => {})
}

const state = () => screen.getByTestId('settings-model-access-state').textContent
const field = () => screen.getByTestId<HTMLInputElement>('settings-model-access-key')
async function store(key: string) {
  fireEvent.change(field(), { target: { value: key } })
  await act(async () => void fireEvent.submit(screen.getByTestId('settings-model-access-form')))
}

beforeEach(() => {
  vi.useFakeTimers()
  answers.length = 0
  calls.length = 0
  vi.stubGlobal('fetch', async (_url: string, init?: RequestInit) => {
    calls.push({ method: init?.method ?? 'GET', body: init?.body as string | undefined })
    const { status, body } = answers.length > 1 ? answers.shift()! : answers[0]!
    if (status === 0) throw new TypeError('Failed to fetch')
    return { ok: status < 300, status, json: async () => body }
  })
})
afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('ModelAccessSection', () => {
  it.each([
    ['no key', ABSENT, 'Not connected: the model service has no key.'],
    ['a key that works', access({ state: 'valid', lastRefreshAt: LATER }), 'Connected. Every model answered on'],
    ['a refused key', access({ state: 'rejected', lastRefreshAt: LATER }), 'The provider refused the stored key'],
    ['a key younger than the last try', access({ state: 'valid', lastRefreshAt: EARLIER }), 'not every model has answered to it yet'],
    ['a key without a try', access({ state: 'valid' }), 'not every model has answered to it yet'],
    ['a sign-in that works', access({ state: 'valid', expiresAt: LATER, lastRefreshAt: LATER }), 'A sign-in is in use.'],
    ['a sign-in that ended', access({ state: 'expired', expiresAt: EARLIER, lastRefreshAt: EARLIER }), 'The stored sign-in no longer works.'],
  ])('says what is true with %s', async (_name, answer, text) => {
    await show(answer)
    expect(state()).toContain(text)
    expect(field()).toBeTruthy()
  })

  it('stores a key once, clears the field and looks again by itself, once', async () => {
    await show(ABSENT, { status: 200, body: { stored: { version: 1 } } }, access({ state: 'absent' }), access({ state: 'valid', lastRefreshAt: LATER }))
    await store(`  ${KEY}\n`)
    expect(calls[1]).toEqual({ method: 'PUT', body: JSON.stringify({ apiKey: { key: KEY } }) })
    expect(field().value).toBe('')
    expect(state()).toContain('is being tried')
    await act(async () => void vi.advanceTimersByTime(40_000))
    expect(state()).toContain('Connected.')
    await act(async () => void vi.advanceTimersByTime(600_000))
    expect(calls).toHaveLength(4)
    expect(document.body.innerHTML).not.toContain(KEY)
  })

  it.each([
    ['answers for some models only', { state: 'valid' }, 'not every model has answered to it yet'],
    ['never reached the model service', { state: 'absent' }, 'Not connected: the model service has no key.'],
  ])('does not say for ever that a key is being tried when it %s', async (_name, axon, text) => {
    await show(ABSENT, { status: 200, body: { stored: { version: 1 } } }, access(axon))
    await store(KEY)
    expect(state()).toContain('is being tried')
    await act(async () => void vi.advanceTimersByTime(40_000))
    expect(state()).toContain(text)
  })

  it('shields the key from the eye and from every password store', async () => {
    await show(ABSENT)
    // a password field is what a browser offers to keep
    expect(field().type).toBe('text')
    expect(field().className).toContain('[-webkit-text-security:disc]')
    expect(field().autocomplete).toBe('off')
    for (const name of ['data-1p-ignore', 'data-lpignore', 'data-bwignore']) expect(field().getAttribute(name)).toBe('true')
  })

  it('gives every request an end, so that a hanging store clears the field too', async () => {
    const limit = new AbortController()
    const timeout = vi.spyOn(AbortSignal, 'timeout').mockReturnValue(limit.signal)
    await show(ABSENT)
    vi.stubGlobal('fetch', (_url: string, init: RequestInit) =>
      new Promise((_, reject) => init.signal!.addEventListener('abort', () => reject(new DOMException('late', 'TimeoutError')))),
    )
    await store(KEY)
    expect(field().value).toBe(KEY)
    await act(async () => limit.abort())
    expect(field().value).toBe('')
    expect(screen.getByTestId('settings-model-access-error').textContent).toContain('The platform did not answer.')
    expect(timeout.mock.calls).toEqual([[20_000], [20_000]])
    timeout.mockRestore()
  })

  it('a slow answer does not replace that of a later look', async () => {
    await show(ABSENT)
    const open: ((axon: Record<string, string>) => void)[] = []
    vi.stubGlobal('fetch', () =>
      new Promise((resolve) => open.push((axon) => resolve({ ok: true, status: 200, json: async () => access(axon).body }))),
    )
    fireEvent.click(screen.getByTestId('settings-model-access-look'))
    fireEvent.click(screen.getByTestId('settings-model-access-look'))
    await act(async () => open[1]!({ state: 'valid', lastRefreshAt: LATER }))
    await act(async () => open[0]!({ state: 'absent' }))
    expect(state()).toContain('Connected.')
  })

  it('looks again when it is asked to', async () => {
    await show(access({ state: 'valid' }), access({ state: 'valid', lastRefreshAt: LATER }))
    await act(async () => void fireEvent.click(screen.getByTestId('settings-model-access-look')))
    expect(state()).toContain('Connected.')
  })

  it.each([
    ['', 'Paste the key.'],
    ['sk-ant-admin01-x', 'This is an admin key'],
    ['sk-ant-oat01-x', 'This is not an API key'],
    ['sk-ant-api03-a b', 'This is not an API key'],
    ['something else', 'This is not an API key'],
  ])('sends nothing for %j', async (key, text) => {
    await show(ABSENT)
    await store(key)
    expect(screen.getByTestId('settings-model-access-error').textContent).toContain(text)
    expect(document.activeElement).toBe(field())
    expect(calls).toHaveLength(1)
    // the words go as soon as the person writes again
    fireEvent.input(field(), { target: { value: 'sk' } })
    expect(screen.queryByTestId('settings-model-access-error')).toBeNull()
  })

  it.each([
    [409, 'version-moved', 'Somebody stored another key'],
    [422, 'not-a-credential-document', 'did not take this key'],
    [503, 'openbao-unavailable', 'The secret store does not answer now.'],
    [502, undefined, 'HTTP 502'],
    [0, undefined, 'The platform did not answer.'],
  ])('clears the field and gives the reason when the route answers %i %s', async (status, error, text) => {
    await show(ABSENT, { status, body: error ? { error } : null })
    await store(KEY)
    expect(screen.getByTestId('settings-model-access-error').textContent).toContain(text)
    expect(field().value).toBe('')
    expect(calls).toHaveLength(2)
  })

  it.each([
    [403, 'forbidden', 'Only an administrator', false],
    [401, undefined, 'Your session has ended.', false],
    [503, 'openbao-unavailable', 'The secret store does not answer now.', false],
    [503, 'axon-unavailable', 'A key can still be stored.', true],
  ])('a read that answers %i %s says why, and offers the form only when a key can be stored', async (status, error, text, form) => {
    await show({ status, body: error ? { error } : null })
    expect(state()).toContain(text)
    expect(screen.queryByTestId('settings-model-access-form') !== null).toBe(form)
  })

  it('an answer without a state is no answer', async () => {
    await show({ status: 200, body: { events: [] } })
    expect(state()).toContain('an answer without a state')
  })
})
