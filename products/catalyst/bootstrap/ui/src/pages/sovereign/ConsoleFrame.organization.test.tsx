/**
 * ConsoleFrame.organization.test.tsx — the frame around every console page
 * asks for the state of the installation only for a sovereign-admin. The
 * server refuses that read to a member of an Organization, so a member's
 * console must not send it. The real hooks run; only the network answers are
 * given.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRouter,
} from '@tanstack/react-router'

const mode = vi.hoisted(() => ({ current: 'sovereign' }))
vi.mock('@/shared/lib/detectMode', async (importOriginal) => ({
  ...((await importOriginal()) as object),
  get DETECTED_MODE() {
    return { mode: mode.current, sovereignFQDN: 'example.test' }
  },
}))
vi.mock('./SovereignSidebar', () => ({ SovereignSidebar: () => null }))
vi.mock('./Sidebar', () => ({ Sidebar: () => null }))
vi.mock('@/shared/ui/notifications', () => ({ NotificationBell: () => null }))
vi.mock('@/widgets/auth/ProfileMenu', () => ({ ProfileMenu: () => null }))

import { ConsoleFrameChrome } from './ConsoleFrame'

const asked: string[] = []
let whoami: () => Promise<Response>

function json(status: number, body: unknown) {
  return new Response(JSON.stringify(body), { status })
}

function open() {
  const root = createRootRoute({
    component: () => <ConsoleFrameChrome deploymentId="dep-1">page</ConsoleFrameChrome>,
  })
  const router = createRouter({
    routeTree: root,
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <RouterProvider router={router as never} />
    </QueryClientProvider>,
  )
}

const deploymentReads = () => asked.filter((u) => u.includes('/v1/deployments/dep-1'))
const settle = () => new Promise((r) => setTimeout(r, 50))

beforeEach(() => {
  mode.current = 'sovereign'
  asked.length = 0
  vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
    const url = String(input)
    asked.push(url)
    if (url.endsWith('/v1/whoami')) return whoami()
    return json(200, { status: 'ready' })
  })
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('the frame of the console and the state of the installation', () => {
  it('a member of an Organization does not ask for it and sees no chip', async () => {
    whoami = async () => json(200, { orgScoped: true, org: 'acme' })
    open()
    await screen.findByText('page')
    await waitFor(() => expect(asked.some((u) => u.endsWith('/v1/whoami'))).toBe(true))
    await settle()
    expect(deploymentReads()).toEqual([])
    expect(screen.queryByTestId('readiness-chip')).toBeNull()
  })

  it('nobody asks for it while the kind of the session is not known', async () => {
    whoami = () => new Promise(() => {})
    open()
    await screen.findByText('page')
    await settle()
    expect(deploymentReads()).toEqual([])
  })

  it('a sovereign-admin asks for it and sees the chip', async () => {
    whoami = async () => json(200, { orgScoped: false })
    open()
    await screen.findByTestId('readiness-chip')
    await waitFor(() => expect(deploymentReads().length).toBeGreaterThan(0))
  })

  it('the parent platform has no Organization consoles and does not wait', async () => {
    mode.current = 'catalyst-zero'
    whoami = () => new Promise(() => {})
    open()
    await screen.findByTestId('readiness-chip')
  })
})
