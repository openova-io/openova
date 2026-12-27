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

/** Answers each code request with the next of `issued`, and the state reads with `failed()`. */
function answer(issued: object[], failed: () => boolean = () => false) {
  const reads: string[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === 'POST') return new Response(JSON.stringify(issued.shift()))
      reads.push(url)
      return new Response(JSON.stringify({ failed: failed() }))
    }),
  )
  return reads
}

async function askForPin() {
  fireEvent.click(screen.getByTestId('pin-modal-submit-email'))
  await pass(0)
}

function open() {
  render(
    <PinSignInModal open onClose={() => {}} onAuthenticated={() => {}} initialEmail={PERSON} />,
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
})
