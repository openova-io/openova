/**
 * VerifyPinPage.test.tsx — coverage for the post-PIN-verify redirect
 * destination, especially the Sovereign-mode default (BUG-015 / D23).
 *
 * On chroot Sovereign Console (DETECTED_MODE.mode === 'sovereign'),
 * a PIN-verify that returns {ok:true} with no `next=` param MUST land
 * the operator on `/dashboard` (the per-Sovereign landing page), NOT
 * on `/wizard` (the mothership new-prov wizard). Sending an operator
 * who just completed handover to the wizard re-prompts for org details
 * on an already-converged Sovereign — directly contradicting D0.
 *
 * Caught live on t129.omani.works (2026-05-16, BUG-015).
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { act, render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'

const navigateSpy = vi.fn<(opts: unknown) => void>()
const searchState: { current: Record<string, string | undefined> } = { current: {} }

vi.mock('@tanstack/react-router', async (importOriginal) => {
  const actual = (await importOriginal()) as object
  return {
    ...actual,
    useNavigate: () => navigateSpy,
    useSearch: () => searchState.current,
  }
})

vi.mock('@/app/layouts/AuthLayout', () => ({
  AuthShell: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
}))

// Mode mock — overridden per test via `mockMode`. The module-level
// `DETECTED_MODE` export is read via a getter so each test sees the
// current value without needing module-cache shenanigans.
let mockMode: 'sovereign' | 'catalyst-zero' = 'sovereign'
vi.mock('@/shared/lib/detectMode', () => ({
  get DETECTED_MODE() {
    return { mode: mockMode, sovereignFQDN: 't129.omani.works' }
  },
}))

// PinInput6 is heavy + has hooks we don't need for this test — replace
// with a minimal seam that exposes onComplete via a hidden button so
// the test can fire it deterministically.
vi.mock('@/components/PinInput6', () => ({
  PinInput6: (props: {
    onChange?: (v: string) => void
    onComplete?: (v: string) => void
    disabled?: boolean
    testId?: string
  }) => (
    <button
      type="button"
      data-testid="pin-complete-stub"
      onClick={() => {
        props.onChange?.('123456')
        props.onComplete?.('123456')
      }}
    >
      stub-complete
    </button>
  ),
}))

import { VerifyPinPage } from './VerifyPinPage'

let replaceSpy: ReturnType<typeof vi.fn>

beforeEach(() => {
  navigateSpy.mockClear()
  searchState.current = { email: 'emrah.baysal@openova.io', requestId: 'req-1' }
  replaceSpy = vi.fn()
  Object.defineProperty(window, 'location', {
    configurable: true,
    writable: true,
    value: {
      ...window.location,
      host: 'console.t42.omani.works',
      hostname: 'console.t42.omani.works',
      pathname: '/',
      href: 'http://test/login/verify',
      replace: replaceSpy,
    },
  })
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

describe('VerifyPinPage — post-PIN-verify default landing (BUG-015 / D23)', () => {
  it('redirects to /dashboard on Sovereign mode when no next= is given', async () => {
    mockMode = 'sovereign'
    const fetchSpy = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => ({ ok: true }),
    })
    vi.stubGlobal('fetch', fetchSpy)

    const { getByTestId } = render(<VerifyPinPage />)
    fireEvent.click(getByTestId('pin-complete-stub'))

    await waitFor(() => {
      expect(replaceSpy).toHaveBeenCalledTimes(1)
    })
    expect(replaceSpy).toHaveBeenCalledWith('/dashboard')
  })

  it('redirects to /wizard on Catalyst-Zero mode when no next= is given', async () => {
    mockMode = 'catalyst-zero'
    const fetchSpy = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => ({ ok: true }),
    })
    vi.stubGlobal('fetch', fetchSpy)

    const { getByTestId } = render(<VerifyPinPage />)
    fireEvent.click(getByTestId('pin-complete-stub'))

    await waitFor(() => {
      expect(replaceSpy).toHaveBeenCalledTimes(1)
    })
    expect(replaceSpy).toHaveBeenCalledWith('/wizard')
  })

  it('honours the explicit next= param over the mode-default (Sovereign)', async () => {
    mockMode = 'sovereign'
    searchState.current = {
      email: 'emrah.baysal@openova.io',
      requestId: 'req-1',
      next: '/apps',
    }
    const fetchSpy = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => ({ ok: true }),
    })
    vi.stubGlobal('fetch', fetchSpy)

    const { getByTestId } = render(<VerifyPinPage />)
    fireEvent.click(getByTestId('pin-complete-stub'))

    await waitFor(() => {
      expect(replaceSpy).toHaveBeenCalledTimes(1)
    })
    expect(replaceSpy).toHaveBeenCalledWith('/apps')
  })

  it('navigates verbatim to a same-Sovereign absolute OAuth next (#3271 walk)', async () => {
    // KC's identity-broker bounce after PIN-verify carries the OAuth
    // continuation as an absolute cross-host URL on api.<fqdn>. The page
    // must hard-navigate there verbatim — NOT drop the user on
    // /dashboard (the original #3271 bug) and NOT mangle the URL with
    // the relative-path basepath rewrite.
    mockMode = 'sovereign'
    const oauthNext =
      'https://api.t42.omani.works/oidc/auth?client_id=catalyst-pin' +
      '&redirect_uri=https://auth.t42.omani.works/realms/sovereign/broker/catalyst-pin/endpoint' +
      '&state=xyz&response_type=code'
    searchState.current = {
      email: 'emrah.baysal@openova.io',
      requestId: 'req-1',
      next: oauthNext,
    }
    const fetchSpy = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => ({ ok: true }),
    })
    vi.stubGlobal('fetch', fetchSpy)

    const { getByTestId } = render(<VerifyPinPage />)
    fireEvent.click(getByTestId('pin-complete-stub'))

    await waitFor(() => {
      expect(replaceSpy).toHaveBeenCalledTimes(1)
    })
    expect(replaceSpy).toHaveBeenCalledWith(oauthNext)
  })

  it('rejects an off-Sovereign absolute next and falls back to /dashboard', async () => {
    // Open-redirect defense: an attacker-supplied https://evil.com next
    // must be dropped — the operator lands on the Sovereign default.
    mockMode = 'sovereign'
    searchState.current = {
      email: 'emrah.baysal@openova.io',
      requestId: 'req-1',
      next: 'https://evil.com/phish',
    }
    const fetchSpy = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => ({ ok: true }),
    })
    vi.stubGlobal('fetch', fetchSpy)

    const { getByTestId } = render(<VerifyPinPage />)
    fireEvent.click(getByTestId('pin-complete-stub'))

    await waitFor(() => {
      expect(replaceSpy).toHaveBeenCalledTimes(1)
    })
    expect(replaceSpy).toHaveBeenCalledWith('/dashboard')
  })
})

describe('VerifyPinPage — what it says about the mail', () => {
  const said = () => screen.getByTestId('verify-mail-state').textContent

  beforeEach(() => {
    vi.useFakeTimers()
    searchState.current = {
      email: 'person@example.test',
      requestId: 'req-1',
      next: '/jobs',
      mail: 'pending',
    }
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  function answerState(reply: () => Promise<Response>) {
    const read = vi.fn(reply)
    vi.stubGlobal('fetch', read)
    return read
  }

  const pass = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms))

  it('says that the code was sent, and reads no state, when the mail was confirmed', async () => {
    delete searchState.current.mail
    const read = answerState(async () => new Response('{"failed":true}'))
    render(<VerifyPinPage />)
    await pass(10_000)
    expect(said()).toBe('A 6-digit code was sent to')
    expect(read).not.toHaveBeenCalled()
  })

  it('says that the code is still on its way and offers a new one', () => {
    answerState(async () => new Response('{"failed":false}'))
    render(<VerifyPinPage />)
    expect(said()).toBe('Your 6-digit code is still on its way to')
    expect(screen.getByTestId('pin-complete-stub')).toBeTruthy()
    fireEvent.click(screen.getByTestId('verify-back'))
    expect(navigateSpy).toHaveBeenCalledWith({ to: '/login', search: { next: '/jobs' } })
  })

  it('says so when the mail failed after the page was answered', async () => {
    let failed = false
    const read = answerState(async () => new Response(JSON.stringify({ failed })))
    render(<VerifyPinPage />)
    await pass(3_000)
    expect(String((read.mock.calls as unknown[][])[0]![0])).toMatch(
      /\/v1\/auth\/pin\/issue\/req-1$/,
    )
    expect(said()).toBe('Your 6-digit code is still on its way to')

    failed = true
    await pass(3_000)
    expect(screen.getByRole('heading').textContent).toBe('Your code was not sent')
    expect(screen.getByRole('alert').textContent).toBe('We could not send the code to')
    expect(screen.queryByTestId('pin-complete-stub')).toBeNull()

    fireEvent.click(screen.getByTestId('verify-new-code'))
    expect(navigateSpy).toHaveBeenCalledWith({ to: '/login', search: { next: '/jobs' } })
    const reads = read.mock.calls.length
    await pass(30_000)
    expect(read).toHaveBeenCalledTimes(reads)
  })

  it.each<[string, () => Promise<Response>]>([
    ['an API without the route', async () => new Response('404 page not found', { status: 404 })],
    ['a lost connection', async () => Promise.reject(new TypeError('Failed to fetch'))],
  ])('keeps the code form on %s, and stops asking after three minutes', async (_name, reply) => {
    const read = answerState(reply)
    render(<VerifyPinPage />)
    await pass(150_000)
    const early = read.mock.calls.length
    await pass(40_000)
    expect(said()).toBe('Your 6-digit code is still on its way to')
    expect(screen.getByTestId('pin-complete-stub')).toBeTruthy()
    const reads = read.mock.calls.length
    expect(reads).toBeGreaterThan(early)
    expect(reads).toBeLessThanOrEqual(61)
    await pass(60_000)
    expect(read).toHaveBeenCalledTimes(reads)
  })
})

describe('VerifyPinPage — what it says when the code is not taken', () => {
  const DOWN =
    'Sign-in is not working right now. Try again in a few minutes. If it goes on, tell your administrator.'
  const refusal = (error: string, more = {}) =>
    JSON.stringify({ error, detail: 'words for the log', ...more })

  it.each<[string, number, string, string]>([
    [
      'a wrong code',
      401,
      refusal('pin-invalid', { attemptsRemaining: 1 }),
      'Code incorrect. 1 attempt remaining.',
    ],
    [
      'org-membership-required',
      403,
      refusal('org-membership-required'),
      'This address does not belong to this Organization. Use another address, or ask an owner of the Organization to add you.',
    ],
    [
      'invitation-ended',
      403,
      refusal('invitation-ended'),
      'Your invitation to this Organization has ended. Ask an owner or an administrator of the Organization to invite you again.',
    ],
    [
      'org-membership-unavailable',
      503,
      refusal('org-membership-unavailable'),
      'We could not check your access to this Organization. Wait a moment, then request a new code.',
    ],
    ['auth-unconfigured', 503, refusal('auth-unconfigured'), DOWN],
    ['user-provisioning-failed', 502, refusal('user-provisioning-failed'), DOWN],
    ['session-signing-failed', 500, refusal('session-signing-failed'), DOWN],
    ['a page of a gateway', 502, '<html>Bad gateway</html>', DOWN],
    ['an empty JSON answer', 500, 'null', DOWN],
  ])('%s', async (_, status, body, text) => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(body, { status })))
    render(<VerifyPinPage />)
    fireEvent.click(screen.getByTestId('pin-complete-stub'))
    expect((await screen.findByTestId('verify-error')).textContent).toBe(text)
  })

  it('no answer', async () => {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')))
    render(<VerifyPinPage />)
    fireEvent.click(screen.getByTestId('pin-complete-stub'))
    expect((await screen.findByTestId('verify-error')).textContent).toBe(
      'We could not reach the sign-in service. Check your connection and try again.',
    )
  })
})
