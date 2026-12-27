/**
 * The address a person asked for without a session survives the sign-in: the
 * silent attempt that fails hands it to the sign-in page as `next`, the one
 * that succeeds opens it.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, waitFor } from '@testing-library/react'

vi.mock('@/shared/lib/detectMode', () => {
  const mode = { mode: 'sovereign' as const, sovereignFQDN: 'sov.example' }
  return { DETECTED_MODE: mode, detectMode: () => mode }
})
vi.mock('@/shared/lib/resolveSovereignFQDN', () => ({
  resolveSovereignFQDN: vi.fn().mockResolvedValue('sov.example'),
  resetSovereignFQDNCache: vi.fn(),
}))

const oidc = vi.hoisted(() => ({
  silentError: null as string | null,
  handleCallback: vi.fn(),
  initiateLogin: vi.fn(),
}))
vi.mock('@/shared/lib/oidc', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/shared/lib/oidc')>()),
  handleCallback: oidc.handleCallback,
  parseSilentAuthError: () => oidc.silentError,
  initiateLogin: oidc.initiateLogin,
}))

const nav = vi.hoisted(() => ({ replace: vi.fn(), navigate: vi.fn() }))
vi.mock('@tanstack/react-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@tanstack/react-router')>()),
  useRouter: () => ({ navigate: nav.navigate, history: { replace: nav.replace } }),
  useNavigate: () => nav.navigate,
}))

import { WANTED_PATH_KEY, rememberWantedPath } from '@/app/auth-gate'
import { attemptSilentSovereignSSO } from '@/app/router'
import { AuthCallbackPage } from './AuthCallbackPage'

const leave = vi.fn<(url: string) => void>()
const realLocation = window.location

function at(pathname: string, search = '') {
  Object.defineProperty(window, 'location', {
    configurable: true,
    writable: true,
    value: {
      pathname,
      search,
      hash: '',
      origin: 'https://console.sov.example',
      hostname: 'console.sov.example',
      href: `https://console.sov.example${pathname}${search}`,
      replace: leave,
      assign: vi.fn(),
    },
  })
}

beforeEach(() => {
  sessionStorage.clear()
  leave.mockReset()
  nav.replace.mockReset()
  nav.navigate.mockReset()
  oidc.silentError = null
  oidc.handleCallback.mockReset().mockResolvedValue({ accessToken: 'a' })
  oidc.initiateLogin.mockReset().mockResolvedValue(undefined)
})
afterEach(() => {
  cleanup()
  Object.defineProperty(window, 'location', {
    configurable: true,
    writable: true,
    value: realLocation,
  })
})

describe('the silent sign-in attempt', () => {
  it('remembers the address it leaves', async () => {
    at('/jobs', '?x=1')
    expect(await attemptSilentSovereignSSO()).toBe(true)
    expect(sessionStorage.getItem(WANTED_PATH_KEY)).toBe('/jobs?x=1')
  })
})

describe('AuthCallbackPage', () => {
  it('gives the wanted address to the sign-in page when there is no session', async () => {
    rememberWantedPath('/jobs?x=1')
    oidc.silentError = 'login_required'
    at('/auth/callback', '?error=login_required')
    render(<AuthCallbackPage />)
    await waitFor(() => expect(leave).toHaveBeenCalled())
    expect(leave).toHaveBeenCalledWith('/login?next=%2Fjobs%3Fx%3D1')
  })

  it('opens the wanted address after a silent success', async () => {
    rememberWantedPath('/jobs?x=1')
    at('/auth/callback', '?code=c&state=s')
    render(<AuthCallbackPage />)
    await waitFor(() => expect(nav.replace).toHaveBeenCalledWith('/jobs?x=1'))
    expect(nav.navigate).not.toHaveBeenCalled()
  })

  it.each(['https://evil.example/x', '//evil.example', '/\\evil.example', 'javascript:alert(1)'])(
    'drops the hostile address %j on both ways',
    async (hostile) => {
      sessionStorage.setItem(WANTED_PATH_KEY, hostile)
      at('/auth/callback', '?code=c&state=s')
      const first = render(<AuthCallbackPage />)
      await waitFor(() => expect(nav.navigate).toHaveBeenCalled())
      expect(nav.navigate.mock.calls[0][0]).toMatchObject({ to: '/dashboard' })
      expect(nav.replace).not.toHaveBeenCalled()
      first.unmount()

      sessionStorage.setItem(WANTED_PATH_KEY, hostile)
      oidc.silentError = 'login_required'
      render(<AuthCallbackPage />)
      await waitFor(() => expect(leave).toHaveBeenCalledWith('/login'))
    },
  )
})
