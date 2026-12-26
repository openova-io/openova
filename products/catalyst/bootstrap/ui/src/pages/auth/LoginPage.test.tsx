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
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'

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

  it.each([
    ['a long OIDC authorize address', OIDC_NEXT],
    ['a path of the console with a query', '/jobs/timeline?client_id=made-up-client'],
    ['an address of a foreign host', 'https://foreign.example.test/phish?client_id=x'],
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
    vi.spyOn(global, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ ok: true, requestId: 'req-abc' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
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
