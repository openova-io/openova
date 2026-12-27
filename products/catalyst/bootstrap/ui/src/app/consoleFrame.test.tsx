/**
 * Every address of the signed-in console shows the left menu, the header and
 * the sign-out control.
 *
 * The test walks the REAL route table, so a page added tomorrow is covered
 * without a line here. A route placed outside the console layout has no frame:
 * it fails until it is named below, with its reason.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { RouterProvider } from '@tanstack/react-router'

vi.mock('@/shared/lib/detectMode', async (importOriginal) => {
  const mode = { mode: 'sovereign' as const, sovereignFQDN: 'sov.example' }
  return {
    ...(await importOriginal<typeof import('@/shared/lib/detectMode')>()),
    DETECTED_MODE: mode,
    detectMode: () => mode,
  }
})

import { clearAuthed, markAuthed } from './auth-gate'
import { router } from './router'

const LAYOUT = '/_sovereign_console'

/** The routes that have no console frame on purpose. */
const FRAMELESS: Record<string, string> = {
  '/': 'only decides where to go',
  '/login': 'nobody is signed in yet',
  '/login/verify': 'nobody is signed in yet',
  '/auth/callback': 'the sign-in is being completed',
  '/signup': 'nobody is signed in yet',
  '/forgot': 'nobody is signed in yet',
  '/auth/handover': 'the sign-in is being completed',
  '/auth/handover-error': 'the sign-in failed',
  '/wizard': 'full-screen wizard of the provisioning side',
  '/success': 'closing page of that wizard',
  '/deployments': 'provisioning side, before there is a Sovereign',
  '/decommission/$deploymentId': 'provisioning side, full-screen wizard',
  '/designs': 'design showcase',
  '/designs/jobs-deps-viz': 'design showcase',
  '/sovereignty/preview': 'design showcase',
  '/admin/compliance/sre': 'old address, redirects to the posture page',
  '/admin/compliance/policy/$policyName': 'old address, redirects to the posture page',
}

/** Pages of the provisioning side: they draw their own frame per deployment. */
const PROVISIONING_SIDE = /^\/(provision|app)(\/|$)/

interface TableRoute {
  id: string
  fullPath: string
  children?: unknown
}
const table = Object.values(router.routesById) as unknown as TableRoute[]
const isLeaf = (r: TableRoute) => !r.children || Object.keys(r.children as object).length === 0
const consolePages = table.filter((r) => r.id.startsWith(`${LAYOUT}/`) && isLeaf(r))
const outside = table.filter((r) => isLeaf(r) && r.id !== '__root__' && !r.id.startsWith(LAYOUT))

/** A concrete address of a route: each parameter gets a value. */
const addressOf = (fullPath: string) =>
  fullPath.replace(/\$[A-Za-z]+/g, 'sample').replace(/\/\$$/, '/sample')

const reply = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })

let signedIn = true

class SilentEventSource {
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSED = 2
  readyState = 0
  onopen = null
  onmessage = null
  onerror = null
  addEventListener() {}
  removeEventListener() {}
  close() {}
}

async function open(address: string) {
  // A fresh document each time: a frame left over from the page before would
  // prove nothing.
  window.history.replaceState(null, '', address)
  router.history.replace(address)
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  await act(async () => {
    await router.load()
  })
  await waitFor(() => expect(router.state.status).toBe('idle'))
}

async function expectFrame() {
  await screen.findByTestId('sov-console-nav', {}, { timeout: 10_000 })
  expect(screen.getAllByTestId('sov-portal-shell')).toHaveLength(1)
  expect(screen.getAllByTestId('sov-console-sidebar')).toHaveLength(1)
  expect(screen.getAllByTestId('portal-header')).toHaveLength(1)
  if (!screen.queryByTestId('sov-console-user-signout')) {
    fireEvent.click(screen.getByTestId('sov-console-user-trigger'))
  }
  expect(screen.getByTestId('sov-console-user-signout')).toBeTruthy()
}

beforeEach(() => {
  signedIn = true
  sessionStorage.clear()
  markAuthed()
  vi.stubGlobal('EventSource', SilentEventSource)
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = input instanceof Request ? input.url : String(input)
      if (url.includes('/whoami')) {
        return signedIn
          ? reply(200, { email: 'admin@sov.example', sub: 'u1', verified: true })
          : reply(401, { error: 'unauthenticated' })
      }
      return reply(404, { error: 'not found' })
    }),
  )
})
afterEach(() => {
  cleanup()
  clearAuthed()
  vi.unstubAllGlobals()
})

describe('the console frame', () => {
  it('covers the pages that once had none', () => {
    const paths = consolePages.map((r) => r.fullPath.replace(/\/$/, ''))
    for (const path of [
      '/posture',
      '/access',
      '/machine-operations',
      '/migration/sources',
      '/ops',
      '/install',
      '/blueprints/publish',
      '/blueprints/curate',
      '/org/users',
      '/org/roles',
      '/organizations/new',
      '/billing/orders',
      '/billing/revenue',
    ]) {
      expect(paths.some((p) => p === path || p.startsWith(`${path}/`)), path).toBe(true)
    }
  })

  it('is missing only where a route is named as frameless', () => {
    const unnamed = outside
      .map((r) => r.fullPath.replace(/(.)\/$/, '$1'))
      .filter((path) => !(path in FRAMELESS) && !PROVISIONING_SIDE.test(path))
    expect(unnamed).toEqual([])
  })

  it.each(consolePages.map((r) => [r.fullPath]))(
    'is on %s',
    async (fullPath) => {
      await open(addressOf(fullPath))
      await expectFrame()
      expect(screen.queryByTestId('not-found-page')).toBeNull()
    },
    30_000,
  )
})

describe('an address that does not exist', () => {
  it.each(['/no-such-page', '/jobs/a/b/c/no-such-page'])(
    'keeps the menu and offers the way back: %s',
    async (address) => {
      await open(address)
      await expectFrame()
      expect(screen.getByRole('heading', { name: 'This page does not exist' })).toBeTruthy()
      expect(screen.getByTestId('not-found-home-link').getAttribute('href')).toBe('/dashboard')
    },
    30_000,
  )

  it('shows no console page without a session', async () => {
    signedIn = false
    clearAuthed()
    // The one silent attempt has been made: the next step is the sign-in page.
    sessionStorage.setItem('catalyst:silent-sso-attempted', '1')
    await open('/no-such-page')
    expect(screen.queryByTestId('sov-console-nav')).toBeNull()
    expect(screen.queryByTestId('not-found-home-link')).toBeNull()
  }, 30_000)
})
