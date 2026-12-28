/**
 * AppConsoleRoute.organization.test.tsx — AIP-618.
 *
 * The menu entry of an application that lives at an Organization's address
 * (Agenity), opened on an installation where no Organization was named. The
 * page used to say "is installed but has no front door yet"; it has to say
 * that an Organization is missing and lead to making one. Rendered with the
 * real API clients; only the network answers are given.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { cleanup, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router'

const authedFetch = vi.fn()
vi.mock('@/shared/lib/authedFetch', () => ({ authedFetch: (...a: unknown[]) => authedFetch(...a) }))
vi.mock('./PortalShell', () => ({ PortalShell: (p: { children: ReactNode }) => <>{p.children}</> }))
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({
  useResolvedDeploymentId: () => ({ deploymentId: 'dep-1' }),
}))
vi.mock('@/lib/liveApps', () => ({
  useSovereignApps: () => ({
    data: { apps: [{ id: 'bp-agenity', status: 'available' }] },
    isLoading: false,
    isError: false,
  }),
}))

import { AppConsoleRoute } from './AppConsoleRoute'

function answer(status: number, body: unknown) {
  return { ok: status < 300, status, json: async () => body }
}

const PLATFORM = { name: 'platform', platform: true }
const ACME = { name: 'acme', platform: false }

function serve(launchCode: string, organizations: ReturnType<typeof answer>) {
  authedFetch.mockImplementation(async (url: string) => {
    if (url.endsWith('/v1/apps/agenity/launch-url')) return answer(409, { code: launchCode })
    if (url.endsWith('/v1/refs/organizations')) return organizations
    throw new Error(`unexpected request ${url}`)
  })
}

function open() {
  const root = createRootRoute({ component: () => <Outlet /> })
  const page = createRoute({
    getParentRoute: () => root,
    path: '/apps/$appId/dashboard',
    component: AppConsoleRoute,
  })
  const router = createRouter({
    routeTree: root.addChildren([page]),
    history: createMemoryHistory({ initialEntries: ['/apps/bp-agenity/dashboard'] }),
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <RouterProvider router={router as never} />
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  authedFetch.mockReset()
})
afterEach(cleanup)

describe('the menu entry of an application that belongs to an Organization', () => {
  it('without an Organization says that one is missing and leads to making it', async () => {
    serve('organization-required', answer(200, { organizations: [PLATFORM] }))
    open()
    const text = (await screen.findByTestId('app-console-needs-organization')).textContent
    expect(text).toContain('Agenity belongs to an Organization')
    expect(text).toContain('There is no Organization here yet.')
    expect(screen.getByTestId('app-console-new-organization-link').getAttribute('href')).toBe('/organizations/new')
    expect(screen.queryByText(/front door/)).toBeNull()
    expect(screen.queryByText(/is installed/)).toBeNull()
  })

  it('with an Organization leads to the application in it, not to making another', async () => {
    serve('organization-required', answer(200, { organizations: [PLATFORM, ACME] }))
    open()
    const link = await screen.findByTestId('app-console-instances-link')
    expect(link.getAttribute('href')).toBe('/catalog/bp-agenity')
    expect(screen.queryByText(/no Organization here yet/)).toBeNull()
    expect(screen.queryByTestId('app-console-new-organization-link')).toBeNull()
  })

  it('does not claim that there is none when the list could not be read', async () => {
    serve('organization-required', answer(503, { message: 'unavailable' }))
    open()
    const text = (await screen.findByTestId('app-console-needs-organization')).textContent
    expect(text).toContain('could not be read')
    expect(text).not.toContain('no Organization here yet')
    expect(screen.getByTestId('app-console-organizations-link').getAttribute('href')).toBe('/organizations')
  })

  it('any other refusal keeps its words and asks for no Organizations', async () => {
    serve('sso-not-enabled', answer(200, { organizations: [] }))
    open()
    expect((await screen.findByTestId('app-console-installing')).textContent).toContain('no front door yet')
    expect(authedFetch).toHaveBeenCalledTimes(1)
  })
})
