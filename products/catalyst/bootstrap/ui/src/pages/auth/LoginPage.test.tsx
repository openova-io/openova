/**
 * LoginPage.test.tsx — coverage for the URL-driven error banner and
 * deep-link `next` propagation (issue #1089 cluster).
 *
 * The matrix asserts the operator sees a literal banner copy whenever
 * they land on /login with a known error code:
 *   - ?error=pin-expired       → "code expired"
 *   - ?error=attempts-exceeded → "wrong attempts"
 *   - ?error=flow_changed      → "flow has changed"
 *
 * The banner must be visible REGARDLESS of input state (the form
 * starts in 'idle' on a fresh mount). Previously the banner was wired
 * into the Input's inline error which only renders when state ===
 * 'error', so the URL-driven copy never surfaced (TC-R-033, TC-R-061).
 *
 * Also asserts that the `next` search param is preserved end-to-end so
 * deep-linked entries (#1089) round-trip through PIN verify back to the
 * original page.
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

import { LoginPage } from './LoginPage'

beforeEach(() => {
  navigateSpy.mockClear()
  searchState.current = {}
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

describe('LoginPage — URL-driven error banner', () => {
  it('renders the "code expired" banner on ?error=pin-expired (#1089 / TC-R-061)', () => {
    searchState.current = { error: 'pin-expired' }
    render(<LoginPage />)
    const banner = screen.getByTestId('login-error-banner')
    expect(banner.textContent).toMatch(/code expired/i)
  })

  it('renders the "wrong attempts" banner on ?error=attempts-exceeded (TC-R-060)', () => {
    searchState.current = { error: 'attempts-exceeded' }
    render(<LoginPage />)
    const banner = screen.getByTestId('login-error-banner')
    expect(banner.textContent).toMatch(/wrong attempts/i)
  })

  it('renders the "flow has changed" banner on ?error=flow_changed (TC-R-033)', () => {
    searchState.current = { error: 'flow_changed' }
    render(<LoginPage />)
    const banner = screen.getByTestId('login-error-banner')
    expect(banner.textContent).toMatch(/flow has changed/i)
  })

  it('does not render the banner when ?error is absent', () => {
    render(<LoginPage />)
    expect(screen.queryByTestId('login-error-banner')).toBeNull()
    expect(screen.queryByTestId('login-session-ended')).toBeNull()
  })

  it('says why, when the session of the open page ended', () => {
    sessionStorage.setItem('catalyst:session-ended', JSON.stringify({ why: 'renewed', at: Date.now() }))
    render(<LoginPage />)
    sessionStorage.removeItem('catalyst:session-ended')
    expect(screen.getByTestId('login-session-ended').textContent).toBe(
      'The console has a new signing key, so your session ended. Sign in again to continue.',
    )
  })
})

describe('LoginPage — the return address is never shown', () => {
  // The shape an identity broker sends: the platform's own authorize
  // route on the console host, with the whole query of the request.
  const OIDC_NEXT =
    'https://console.env.example.test/oidc/auth?scope=openid+email+profile' +
    `&state=${'s'.repeat(180)}.tab.client&response_type=code&client_id=made-up-client` +
    `&redirect_uri=${encodeURIComponent('https://auth.env.example.test/realms/r/broker/b/endpoint')}` +
    '&nonce=made-up-nonce'

  const realLocation = window.location

  beforeEach(() => {
    // sanitizeNextParam trusts the absolute address only on this host family.
    Object.defineProperty(window, 'location', {
      configurable: true,
      writable: true,
      value: {
        ...realLocation,
        host: 'console.env.example.test',
        hostname: 'console.env.example.test',
        href: 'https://console.env.example.test/login',
      },
    })
  })

  afterEach(() => {
    Object.defineProperty(window, 'location', {
      configurable: true,
      writable: true,
      value: realLocation,
    })
  })

  const FROM_APPLICATION = 'After you sign in, you continue to the application you opened.'

  it.each([
    ['a long authorize address', OIDC_NEXT],
    ['another query', 'https://console.env.example.test/oidc/auth?client_id=call+this+number'],
    ['a path of the console', '/oidc/auth?client_id=call+this+number'],
  ])('says with one fixed sentence that an application sent the visitor, for %s', (_name, next) => {
    const plain = render(<LoginPage />)
    const plainText = plain.container.textContent!
    plain.unmount()

    searchState.current = { next }
    const { container } = render(<LoginPage />)
    expect(screen.getByTestId('login-from-application').textContent).toBe(FROM_APPLICATION)
    // Nothing else on the page differs.
    expect(container.textContent!.replace(FROM_APPLICATION, '')).toBe(plainText)
    const markup = container.innerHTML.replaceAll('xmlns="http://www.w3.org/2000/svg"', '')
    for (const leaked of ['http', '?', 'client_id', 'state=', 'nonce', 'call', '/oidc/auth']) {
      expect(markup).not.toContain(leaked)
    }
  })

  it.each([
    ['a path of the console with a query', '/jobs/timeline?client_id=made-up-client'],
    ['an address of a foreign host', 'https://foreign.example.test/phish?client_id=x'],
    ['the same route on a foreign host', 'https://foreign.example.test/oidc/auth?client_id=x'],
    ['the route name inside a query', '/jobs/timeline?x=/oidc/auth'],
  ])('renders the same page as without a return address for %s', (_name, next) => {
    const plain = render(<LoginPage />)
    const plainText = plain.container.textContent
    plain.unmount()

    searchState.current = { next }
    const { container } = render(<LoginPage />)
    // Text and attributes (title, aria-label) alike; only the namespace
    // that an inline SVG states about itself is left out.
    const markup = container.innerHTML.replaceAll('xmlns="http://www.w3.org/2000/svg"', '')
    for (const leaked of ['http', '?', 'client_id=', 'state=', 'nonce', '/jobs/timeline']) {
      expect(markup).not.toContain(leaked)
    }
    expect(container.textContent).toBe(plainText)
    expect(screen.getByTestId('login-email')).toBeTruthy()
  })

  it('still forwards the return address unchanged to the code page', async () => {
    searchState.current = { next: OIDC_NEXT }
    vi.spyOn(global, 'fetch').mockImplementation(async () =>
      Response.json({ ok: true, requestId: 'req-abc' }),
    )
    render(<LoginPage />)
    const email = screen.getByTestId('login-email') as HTMLInputElement
    fireEvent.change(email, { target: { value: 'person@example.test' } })
    fireEvent.submit(email.closest('form')!)

    await waitFor(() => {
      expect(navigateSpy).toHaveBeenCalled()
    })
    const navArg = navigateSpy.mock.calls[0]![0] as { search: Record<string, string> }
    expect(navArg.search.next).toBe(OIDC_NEXT)
  })

  it('names the application the server knows, and asks with the state alone', async () => {
    searchState.current = { next: OIDC_NEXT }
    const fetchSpy = vi
      .spyOn(global, 'fetch')
      .mockImplementation(async () => Response.json({ name: 'Agenity' }))
    render(<LoginPage />)
    await waitFor(() => {
      expect(screen.getByTestId('login-from-application').textContent).toBe(
        'After you sign in, you continue to Agenity.',
      )
    })
    expect(fetchSpy).toHaveBeenCalledTimes(1)
    const asked = new URL(String(fetchSpy.mock.calls[0]![0]), 'https://console.env.example.test')
    expect(asked.pathname).toMatch(/\/api\/v1\/auth\/application$/)
    expect([...asked.searchParams]).toEqual([['state', `${'s'.repeat(180)}.tab.client`]])
  })

  it.each([
    ['knows no name', async () => Response.json({ name: '' })],
    ['answers something else', async () => Response.json({ name: { text: 'Agenity' } })],
    ['refuses', async () => Response.json({ name: 'Agenity' }, { status: 502 })],
    ['answers with a page', async () => new Response('<html>')],
    ['is out of reach', async () => Promise.reject(new TypeError('Failed to fetch'))],
  ])('names nothing when the server %s', async (_name, answer: () => Promise<Response>) => {
    searchState.current = { next: OIDC_NEXT }
    const fetchSpy = vi.spyOn(global, 'fetch').mockImplementation(answer)
    render(<LoginPage />)
    expect(fetchSpy).toHaveBeenCalledTimes(1)
    await act(() => new Promise((done) => setTimeout(done, 20)))
    expect(screen.getByTestId('login-from-application').textContent).toBe(FROM_APPLICATION)
  })

  async function renderAnswered(body: unknown, next = OIDC_NEXT) {
    searchState.current = { next }
    vi.spyOn(global, 'fetch').mockImplementation(async () => Response.json(body))
    const page = render(<LoginPage />)
    await act(() => new Promise((done) => setTimeout(done, 20)))
    return page
  }

  it.each([
    ['with its name', { name: 'Agenity', address: 'https://app.example.test/' }, 'Back to Agenity (app.example.test)'],
    ['without a name', { name: '', address: 'https://app.example.test/' }, 'Back to the application (app.example.test)'],
    ['with a port', { name: 'Agenity', address: 'https://app.example.test:8443/' }, 'Back to Agenity (app.example.test:8443)'],
    ['on a page below the start page', { name: 'Agenity', address: 'https://app.example.test/about/the-app' }, 'Back to Agenity (app.example.test)'],
    ['on a page with a version', { name: 'Harbor', address: 'https://app.example.test/devcenter-api-2.0' }, 'Back to Harbor (app.example.test)'],
    ['whose name is another host', { name: 'console.example.test', address: 'https://app.example.test/' }, 'Back to console.example.test (app.example.test)'],
  ])('leads back to the registered page of the application, %s', async (_name, body, text) => {
    await renderAnswered(body)
    const links = screen.getAllByRole('link')
    expect(links).toHaveLength(1)
    expect(links[0]!.textContent).toBe(text)
    expect(links[0]!.getAttribute('href')).toBe(body.address)
    // The address of this page holds the state of the sign-in.
    expect(links[0]!.getAttribute('referrerpolicy')).toBe('no-referrer')
  })

  it.each([
    ['none', ''],
    ['a missing one', undefined],
    ['no text', { href: 'https://app.example.test/' }],
    ['a list', ['https://app.example.test/']],
    ['a script', 'javascript:alert(1)'],
    ['data', 'data:text/html,hello'],
    ['no TLS', 'http://app.example.test/'],
    ['a path', '/oidc/auth'],
    ['a host without a scheme', '//foreign.example.test/'],
    ['a user part', 'https://app.example.test@foreign.example.test/'],
    ['a backslash', 'https:\\\\foreign.example.test/'],
    ['a backslash in the host', 'https://foreign.example.test\\.example.test/'],
    ['an encoded letter', 'https://%66oreign.example.test/'],
    ['a wildcard', 'https://*'],
    ['a host without a path', 'https://app.example.test'],
    ['a page with a query', 'https://app.example.test/about?to=x'],
    ['a page with a mark', 'https://app.example.test/about#x'],
    ['a step upwards', 'https://app.example.test/about/../login'],
    ['a hidden file', 'https://app.example.test/.well-known/x'],
    ['two dots in a word', 'https://app.example.test/a..b'],
    ['a dot at the end', 'https://app.example.test/about.'],
    ['an encoded step upwards', 'https://app.example.test/%2e%2e/login'],
    ['an encoded letter in the path', 'https://app.example.test/%6cogin'],
    ['two slashes in the path', 'https://app.example.test//foreign.example.test/'],
    ['a line break', 'https://app.example.test\n/'],
  ])('shows no way back when the address of the server is %s', async (_name, address) => {
    await renderAnswered({ name: 'Agenity', address })
    expect(screen.getByTestId('login-from-application').textContent).toContain('Agenity')
    expect(screen.queryByRole('link')).toBeNull()
  })

  it('takes the way back never from the address of the page', async () => {
    const next = `/oidc/auth?state=a.b.c&address=${encodeURIComponent('https://foreign.example.test/')}&redirect_uri=${encodeURIComponent('https://foreign.example.test/')}`
    const none = await renderAnswered({ name: 'Agenity', address: '' }, next)
    expect(none.container.innerHTML).not.toContain('foreign')
    expect(screen.queryByRole('link')).toBeNull()
    none.unmount()
    const one = await renderAnswered({ name: 'Agenity', address: 'https://app.example.test/' }, next)
    expect(one.container.innerHTML).not.toContain('foreign')
    expect(screen.getByRole('link').getAttribute('href')).toBe('https://app.example.test/')
  })

  it.each([undefined, '/jobs/timeline?state=a.b.c', '/oidc/auth?client_id=x'])(
    'does not ask the server when no application can be known: %s',
    (next) => {
      searchState.current = { next }
      const fetchSpy = vi.spyOn(global, 'fetch')
      render(<LoginPage />)
      expect(fetchSpy).not.toHaveBeenCalled()
    },
  )
})

describe('LoginPage — a malformed address is not sent', () => {
  function submitAddress(value: string) {
    const email = screen.getByTestId('login-email') as HTMLInputElement
    fireEvent.change(email, { target: { value } })
    fireEvent.submit(email.closest('form')!)
    return email
  }

  it.each(['abc', 'person@', '@example.test', 'person@example', 'one@example.test, two@example.test'])(
    'keeps %s on the page and announces what is wrong',
    async (value) => {
      const fetchSpy = vi.spyOn(global, 'fetch')
      render(<LoginPage />)
      const email = submitAddress(value)

      const alert = await screen.findByRole('alert')
      expect(alert.textContent).toBe('Enter a valid email address')
      expect(email.getAttribute('aria-invalid')).toBe('true')
      expect(email.getAttribute('aria-describedby')).toBe(alert.id)
      expect(fetchSpy).not.toHaveBeenCalled()
      expect(navigateSpy).not.toHaveBeenCalled()
    },
  )

  it('says the same when the server refuses the address', async () => {
    vi.spyOn(global, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ error: 'email-invalid', detail: 'server words' }), {
        status: 400,
        headers: { 'Content-Type': 'application/json' },
      }),
    )
    render(<LoginPage />)
    submitAddress('person@example.test')
    expect((await screen.findByRole('alert')).textContent).toBe('Enter a valid email address')
  })

  it('sends a good address without the spaces around it', async () => {
    const fetchSpy = vi.spyOn(global, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ ok: true, requestId: 'req-abc' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    )
    render(<LoginPage />)
    submitAddress('  first.last+tag@example.test ')
    await waitFor(() => {
      expect(navigateSpy).toHaveBeenCalled()
    })
    const sent = JSON.parse(String(fetchSpy.mock.calls[0]![1]!.body)) as { email: string }
    expect(sent.email).toBe('first.last+tag@example.test')
  })
})

describe('LoginPage — a failed request is told in the words of the page', () => {
  async function failWith(reply: () => Promise<Response>) {
    vi.spyOn(global, 'fetch').mockImplementation(reply)
    render(<LoginPage />)
    const email = screen.getByTestId('login-email') as HTMLInputElement
    fireEvent.change(email, { target: { value: 'person@example.test' } })
    fireEvent.submit(email.closest('form')!)
    return (await screen.findByRole('alert')).textContent
  }
  const answer = (status: number, body: string) => async () => new Response(body, { status })

  const DOWN =
    'Sign-in is not working right now. Try again in a few minutes. If it goes on, tell your administrator.'

  it('when the service is not reached', async () => {
    expect(await failWith(() => Promise.reject(new TypeError('Failed to fetch')))).toBe(
      'We could not reach the sign-in service. Check your connection and try again.',
    )
  })

  it.each([
    [
      'the address is refused by the mail server',
      422,
      '{"error":"email-rejected","detail":"550 5.1.1 mailbox unavailable"}',
      'We could not send a code to this address. Check the address, or ask your administrator.',
    ],
    [
      'the mail is not sent',
      502,
      '{"error":"email-send-failed","detail":"dial tcp: refused"}',
      'We could not send the code. Try again in a few minutes.',
    ],
    ['the server has a fault', 500, '{"error":"pin-generation-failed","detail":"rand"}', DOWN],
    ['sign-in is not set up', 503, '{"error":"auth-unconfigured"}', DOWN],
    ['a gateway answers with a page', 504, '<html>upstream timed out</html>', DOWN],
    ['the answer is empty JSON', 200, 'null', DOWN],
    ['a name of the language comes as the code', 500, '{"error":"constructor"}', DOWN],
    [
      'the limit is reached',
      429,
      '{"error":"pin-rate-limited","retryAfterSec":42}',
      'Please wait 42s before requesting another code.',
    ],
  ])('when %s', async (_name, status, body, text) => {
    expect(await failWith(answer(status, body))).toBe(text)
    expect(navigateSpy).not.toHaveBeenCalled()
  })

  it('takes the text away when the address is changed', async () => {
    await failWith(answer(500, '{}'))
    fireEvent.change(screen.getByTestId('login-email'), { target: { value: 'other@example.test' } })
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.queryByTestId('login-error-banner')).toBeNull()
  })
})

describe('LoginPage — what the page says before anything is typed', () => {
  it('names the console and calls the code a code', () => {
    const { container } = render(<LoginPage />)
    expect(screen.getByRole('heading', { level: 1 }).textContent).toBe(
      'Sign in to the Catalyst console',
    )
    expect(container.textContent).toContain('6-digit code')
    expect(container.textContent).not.toMatch(/\bPIN\b/)
  })

  it('says why the button is off, for the eye and for a screen reader', () => {
    render(<LoginPage />)
    const button = screen.getByTestId('login-submit') as HTMLButtonElement
    const reason = () => document.getElementById(button.getAttribute('aria-describedby')!)!.textContent
    expect(button.disabled).toBe(true)
    expect(reason()).toBe('Type your email address to turn on the button.')

    fireEvent.change(screen.getByTestId('login-email'), { target: { value: 'person@example.test' } })
    expect(button.disabled).toBe(false)
    expect(reason()).toBe('We send the code to this address.')
  })
})

describe('LoginPage — canonical hostname display (TC-010 anti-phishing, qa-loop iter-1 Fix #94)', () => {
  it('renders window.location.host so operator can verify the canonical Sovereign hostname', () => {
    // jsdom's default window.location.host is 'localhost:3000' (or
    // similar). Override on the running window so we can assert the
    // node renders whatever the browser reports — the production
    // contract is "show the host string, no transformation".
    const originalHref = window.location.href
    Object.defineProperty(window, 'location', {
      configurable: true,
      writable: true,
      value: {
        ...window.location,
        host: 'console.omantel.biz',
        hostname: 'console.omantel.biz',
        href: 'https://console.omantel.biz/login',
      },
    })
    render(<LoginPage />)
    const host = screen.getByTestId('login-canonical-host')
    expect(host.textContent).toBe('console.omantel.biz')
    // Restore for downstream tests.
    Object.defineProperty(window, 'location', {
      configurable: true,
      writable: true,
      value: { ...window.location, href: originalHref },
    })
  })
})

describe('LoginPage — deep-link `next` propagation (#1089)', () => {
  it('forwards a deep-linked `next` param into /login/verify after PIN issue', async () => {
    searchState.current = { next: '/jobs/timeline' }
    const fetchSpy = vi.spyOn(global, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ ok: true, requestId: 'req-abc' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    )

    render(<LoginPage />)

    const email = screen.getByTestId('login-email') as HTMLInputElement
    fireEvent.change(email, { target: { value: 'sarah@omantel.om' } })

    // The form's onSubmit handler does the work; clicking the submit
    // button issues a 'submit' event on the surrounding <form>.
    const form = email.closest('form')!
    fireEvent.submit(form)

    await waitFor(() => {
      expect(navigateSpy).toHaveBeenCalled()
    })

    const navArg = navigateSpy.mock.calls[0]![0] as { to: string; search: Record<string, string> }
    expect(navArg.to).toBe('/login/verify')
    expect(navArg.search.email).toBe('sarah@omantel.om')
    expect(navArg.search.requestId).toBe('req-abc')
    expect(navArg.search.next).toBe('/jobs/timeline')

    expect(fetchSpy).toHaveBeenCalled()
  })
})

describe('LoginPage — what the code page is told about the mail', () => {
  async function searchAfter(answer: object): Promise<Record<string, string>> {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(new Response(JSON.stringify(answer), { status: 200 })),
    )
    render(<LoginPage />)
    const email = screen.getByTestId('login-email')
    fireEvent.change(email, { target: { value: 'person@example.test' } })
    fireEvent.submit(email.closest('form')!)
    await waitFor(() => expect(navigateSpy).toHaveBeenCalled())
    return (navigateSpy.mock.calls[0]![0] as { search: Record<string, string> }).search
  }

  it('passes on that the mail has no outcome yet', async () => {
    const search = await searchAfter({ ok: true, requestId: 'req-1', sent: false })
    expect(search.mail).toBe('pending')
  })

  it.each([{ ok: true, requestId: 'req-1', sent: true }, { ok: true, requestId: 'req-1' }])(
    'says nothing about the mail on %j',
    async (answer) => {
      expect(await searchAfter(answer)).not.toHaveProperty('mail')
    },
  )
})
