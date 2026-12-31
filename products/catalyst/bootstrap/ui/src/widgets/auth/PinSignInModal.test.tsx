/**
 * PinSignInModal.test.tsx — what the sign-in dialog says about the mail with
 * the PIN: sent, still on its way, or failed after the dialog was answered.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { PinSignInModal } from './PinSignInModal'

const PERSON = 'person@example.test'
const pass = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms))
const said = () => screen.getByTestId('pin-modal-subtitle').textContent

/** The API's refusal of a second PIN within a minute of the first. */
const TOO_SOON = { error: 'pin-rate-limited', retryAfterSec: 42 }
const WAIT = 'Please wait 42s before requesting another code.'

/** Answers each POST with the next of `issued`, and the state reads with `failed()`. */
let posts: string[] = []
function answer(issued: object[], failed: () => boolean = () => false) {
  const reads: string[] = []
  posts = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === 'POST') {
        posts.push(url.replace(/.*\/v1\/auth\//, ''))
        const reply = issued.shift()
        return new Response(JSON.stringify(reply), { status: reply === TOO_SOON ? 429 : 200 })
      }
      reads.push(url)
      return new Response(JSON.stringify({ failed: failed() }))
    }),
  )
  return reads
}

async function askForPin(address?: string) {
  if (address) {
    fireEvent.change(screen.getByTestId('pin-modal-email-input'), { target: { value: address } })
  }
  fireEvent.click(screen.getByTestId('pin-modal-submit-email'))
  await pass(0)
}

function open(onAuthenticated: (email: string) => void = () => {}) {
  render(
    <PinSignInModal
      open
      onClose={() => {}}
      onAuthenticated={onAuthenticated}
      initialEmail={PERSON}
    />,
  )
}

beforeEach(() => {
  vi.useFakeTimers()
})

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('PinSignInModal — what it says about the mail', () => {
  it('says that the PIN was sent, and reads no state, when the mail was confirmed', async () => {
    const reads = answer([{ ok: true, requestId: 'req-1', sent: true }])
    open()
    await askForPin()
    await pass(10_000)
    expect(said()).toBe(`We sent a 6-digit code to ${PERSON}. The code expires in 10 minutes.`)
    expect(reads).toEqual([])
  })

  it('says that the PIN is still on its way and offers a new one', async () => {
    answer([
      { ok: true, requestId: 'req-1', sent: false },
      { ok: true, requestId: 'req-2', sent: true },
    ])
    open()
    await askForPin()
    expect(said()).toBe(`Your 6-digit code is still on its way to ${PERSON}.`)

    fireEvent.click(screen.getByTestId('pin-modal-new-code'))
    expect((screen.getByTestId('pin-modal-email-input') as HTMLInputElement).value).toBe(PERSON)
    await askForPin()
    expect(said()).toMatch(/^We sent a 6-digit code/)
  })

  it('says so when the mail failed after the dialog was answered', async () => {
    const reads = answer([{ ok: true, requestId: 'req-1', sent: false }], () => true)
    open()
    await askForPin()
    await pass(3_000)
    expect(reads).toHaveLength(1)
    expect(reads[0]).toMatch(/\/v1\/auth\/pin\/issue\/req-1$/)
    expect(screen.getByRole('heading').textContent).toBe('Your code was not sent')
    expect(screen.getByRole('alert').textContent).toBe(`We could not send the code to ${PERSON}.`)
    expect(screen.queryByTestId('pin-modal-email-pill')).toBeNull()

    fireEvent.click(screen.getByTestId('pin-modal-new-code'))
    expect(screen.getByTestId('pin-modal-email-input')).toBeTruthy()
  })

  it('takes the PIN on its way when another one is asked for too soon, and says how long to wait', async () => {
    let failed = false
    const signedIn = vi.fn()
    answer([{ ok: true, requestId: 'req-1', sent: false }, TOO_SOON, { ok: true }], () => failed)
    open(signedIn)
    await askForPin()
    fireEvent.click(screen.getByTestId('pin-modal-new-code'))
    await askForPin()

    expect(posts).toEqual(['pin/issue', 'pin/issue'])
    expect(screen.getByTestId('pin-modal-error').textContent).toBe(WAIT)
    expect(said()).toBe(`Your 6-digit code is still on its way to ${PERSON}.`)

    fireEvent.change(screen.getByTestId('pin-modal-pin-input'), { target: { value: '123456' } })
    await pass(0)
    expect(posts).toEqual(['pin/issue', 'pin/issue', 'pin/verify'])
    expect(signedIn).toHaveBeenCalledWith(PERSON)

    // The mail of the first request is still followed.
    failed = true
    await pass(3_000)
    expect(said()).toBe(`We could not send the code to ${PERSON}.`)
  })

  it('keeps saying that a confirmed PIN was sent when another one is asked for too soon', async () => {
    answer([{ ok: true, requestId: 'req-1', sent: true }, TOO_SOON])
    open()
    await askForPin()
    fireEvent.click(screen.getByTestId('pin-modal-new-code'))
    await askForPin(PERSON.toUpperCase())
    expect(screen.getByTestId('pin-modal-error').textContent).toBe(WAIT)
    expect(said()).toMatch(/^We sent a 6-digit code/)
  })

  it.each([
    ['this dialog asked for none', [TOO_SOON], PERSON],
    [
      'its own was for another address',
      [{ ok: true, requestId: 'req-1', sent: false }, TOO_SOON],
      'other@example.test',
    ],
  ])('claims no mail that it does not know of, when %s', async (_, issued, address) => {
    const reads = answer(issued)
    open()
    if (issued.length > 1) {
      await askForPin()
      fireEvent.click(screen.getByTestId('pin-modal-new-code'))
    }
    await askForPin(address)
    await pass(10_000)
    expect(screen.getByTestId('pin-modal-pin')).toBeTruthy()
    expect(screen.getByTestId('pin-modal-error').textContent).toBe(WAIT)
    expect(said()).toBe(`A code for ${address} was asked for a moment ago. Enter it when it arrives.`)
    expect(reads).toEqual([])
  })
})

const DOWN =
  'Sign-in is not working right now. Try again in a few minutes. If it goes on, tell your administrator.'
const LOST = 'We could not reach the sign-in service. Check your connection and try again.'

describe('PinSignInModal — what it says when a request fails', () => {
  type Reply = [status: number, body: string] | 'lost'

  /** Answers the two routes of the code; any other route does not exist. */
  function serve(issue: Reply, verify: Reply = 'lost') {
    posts = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        const route = url.replace(/.*\/v1\/auth\//, '')
        posts.push(route)
        const reply =
          route === 'pin/issue' ? issue : route === 'pin/verify' ? verify : ([404, ''] as const)
        if (reply === 'lost') throw new TypeError('Failed to fetch')
        return new Response(reply[1], { status: reply[0] })
      }),
    )
  }
  const refusal = (status: number, error: string, more = {}): Reply => [
    status,
    JSON.stringify({ error, detail: 'words for the log', ...more }),
  ]

  it.each<[string, Reply, string]>([
    ['email-invalid', refusal(400, 'email-invalid'), 'Enter a valid email address'],
    [
      'email-rejected',
      refusal(422, 'email-rejected'),
      'We could not send a code to this address. Check the address, or ask your administrator.',
    ],
    [
      'email-send-failed',
      refusal(502, 'email-send-failed'),
      'We could not send the code. Try again in a few minutes.',
    ],
    ['auth-unconfigured', refusal(503, 'auth-unconfigured'), DOWN],
    ['a page of a gateway', [502, '<html>Bad gateway</html>'], DOWN],
    ['an empty JSON answer', [500, 'null'], DOWN],
    ['no answer', 'lost', LOST],
  ])('asking for a code: %s', async (_, reply, text) => {
    serve(reply)
    open()
    await askForPin()
    expect(screen.getByRole('alert').textContent).toBe(text)
  })

  it.each<[string, Reply, string]>([
    [
      'a wrong code',
      refusal(401, 'pin-invalid', { attemptsRemaining: 2 }),
      'Code incorrect. 2 attempts remaining.',
    ],
    ['pin-expired', refusal(410, 'pin-expired'), 'Your sign-in code expired. Request a new one.'],
    [
      'attempts-exceeded',
      refusal(410, 'attempts-exceeded'),
      'Too many wrong attempts. Request a new code.',
    ],
    ['session-signing-failed', refusal(500, 'session-signing-failed'), DOWN],
    ['an empty JSON answer', [500, 'null'], DOWN],
    ['no answer', 'lost', LOST],
  ])('checking the code: %s', async (_, reply, text) => {
    serve([200, JSON.stringify({ ok: true, requestId: 'req-1', sent: true })], reply)
    const signedIn = vi.fn()
    open(signedIn)
    await askForPin()
    fireEvent.change(screen.getByTestId('pin-modal-pin-input'), { target: { value: '123456' } })
    await pass(0)
    expect(screen.getByTestId('pin-modal-error').textContent).toBe(text)
    expect(signedIn).not.toHaveBeenCalled()
  })

  it('refuses a malformed address before it sends, until the address changes', async () => {
    serve('lost')
    open()
    await askForPin('person@example')
    expect(screen.getByRole('alert').textContent).toBe('Enter a valid email address')
    expect(posts).toEqual([])

    fireEvent.change(screen.getByTestId('pin-modal-email-input'), { target: { value: PERSON } })
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('says code, never PIN, like the page and the mail', async () => {
    serve([200, JSON.stringify({ ok: true, requestId: 'req-1', sent: true })])
    open()
    expect(screen.getByRole('dialog').textContent).toContain('Send code')
    expect(screen.getByRole('dialog').textContent).not.toContain('PIN')
    await askForPin()
    expect(screen.getByRole('heading').textContent).toBe('Enter your 6-digit code')
    expect(screen.getByRole('dialog').textContent).not.toContain('PIN')
  })
})
