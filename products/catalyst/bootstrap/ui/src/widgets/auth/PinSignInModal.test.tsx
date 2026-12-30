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
const WAIT = 'Please wait 42 seconds before you ask for another PIN.'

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
    expect(said()).toBe(`We sent a 6-digit PIN to ${PERSON}. The PIN expires in 10 minutes.`)
    expect(reads).toEqual([])
  })

  it('says that the PIN is still on its way and offers a new one', async () => {
    answer([
      { ok: true, requestId: 'req-1', sent: false },
      { ok: true, requestId: 'req-2', sent: true },
    ])
    open()
    await askForPin()
    expect(said()).toBe(`Your 6-digit PIN is still on its way to ${PERSON}.`)

    fireEvent.click(screen.getByTestId('pin-modal-new-code'))
    expect((screen.getByTestId('pin-modal-email-input') as HTMLInputElement).value).toBe(PERSON)
    await askForPin()
    expect(said()).toMatch(/^We sent a 6-digit PIN/)
  })

  it('says so when the mail failed after the dialog was answered', async () => {
    const reads = answer([{ ok: true, requestId: 'req-1', sent: false }], () => true)
    open()
    await askForPin()
    await pass(3_000)
    expect(reads).toHaveLength(1)
    expect(reads[0]).toMatch(/\/v1\/auth\/pin\/issue\/req-1$/)
    expect(screen.getByRole('heading').textContent).toBe('Your PIN was not sent')
    expect(screen.getByRole('alert').textContent).toBe(`We could not send the PIN to ${PERSON}.`)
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
    expect(said()).toBe(`Your 6-digit PIN is still on its way to ${PERSON}.`)

    fireEvent.change(screen.getByTestId('pin-modal-pin-input'), { target: { value: '123456' } })
    await pass(0)
    expect(posts).toEqual(['pin/issue', 'pin/issue', 'pin/verify'])
    expect(signedIn).toHaveBeenCalledWith(PERSON)

    // The mail of the first request is still followed.
    failed = true
    await pass(3_000)
    expect(said()).toBe(`We could not send the PIN to ${PERSON}.`)
  })

  it('keeps saying that a confirmed PIN was sent when another one is asked for too soon', async () => {
    answer([{ ok: true, requestId: 'req-1', sent: true }, TOO_SOON])
    open()
    await askForPin()
    fireEvent.click(screen.getByTestId('pin-modal-new-code'))
    await askForPin(PERSON.toUpperCase())
    expect(screen.getByTestId('pin-modal-error').textContent).toBe(WAIT)
    expect(said()).toMatch(/^We sent a 6-digit PIN/)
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
    expect(said()).toBe(`A PIN for ${address} was asked for a moment ago. Enter it when it arrives.`)
    expect(reads).toEqual([])
  })
})
