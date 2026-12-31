/**
 * OrganizationPageGate.test.tsx (ACC-623): in the console of an Organization
 * the administrators' addresses show one sentence and a way back, by a typed
 * address and by a link inside the console, and their pages are never mounted.
 * An administrator of the installation gets the pages. The layout itself is
 * rendered, so the test also holds the place where the gate is applied.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from '@tanstack/react-router'

vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'catalyst-zero' as const, sovereignFQDN: null },
  detectMode: () => ({ mode: 'catalyst-zero' as const, sovereignFQDN: null }),
}))
vi.mock('@/pages/sovereign/SovereignSidebar', () => ({ SovereignSidebar: () => <div /> }))
vi.mock('@/pages/sovereign/Sidebar', () => ({ Sidebar: () => <div /> }))
vi.mock('@/components/RequiredActionsModal', () => ({ RequiredActionsModal: () => <div /> }))
vi.mock('@/shared/ui/notifications', () => ({ NotificationBell: () => <div /> }))
vi.mock('@/components/ThemeToggle', () => ({ ThemeToggle: () => <div /> }))
vi.mock('@/widgets/auth/ProfileMenu', () => ({ ProfileMenu: () => <div /> }))
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({
  useResolvedDeploymentId: () => ({ deploymentId: null, isLoading: false }),
}))

import { SovereignConsoleLayout } from './SovereignConsoleLayout'

const mounted = vi.fn<() => void>()

function Page() {
  mounted()
  return <div data-testid="page" />
}

function renderAt(path: string, orgScoped: boolean) {
  window.history.pushState({}, '', path)
  vi.stubGlobal(
    'fetch',
    vi.fn(async () =>
      new Response(JSON.stringify({ email: 'owner@example.com', orgScoped, org: orgScoped ? 'acme' : '' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    ),
  )
  const root = createRootRoute({ component: () => <SovereignConsoleLayout /> })
  const router = createRouter({
    routeTree: root.addChildren([createRoute({ getParentRoute: () => root, path: '/$', component: Page })]),
    history: createMemoryHistory({ initialEntries: [path] }),
  })
  render(
    <QueryClientProvider client={new QueryClient()}>
      <RouterProvider router={router as never} />
    </QueryClientProvider>,
  )
  return router
}

const ADMINISTRATORS = [
  '/rbac/grant',
  '/rbac/groups',
  '/rbac/roles',
  '/rbac/matrix',
  '/rbac/audit',
  '/blueprints/publish',
  '/blueprints/curate',
  '/billing',
  '/billing/vouchers',
]

beforeEach(() => mounted.mockClear())

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  window.history.pushState({}, '', '/')
})

describe('the administrators\' addresses in the console of an Organization', () => {
  it.each(ADMINISTRATORS)('%s says whose page it is and mounts nothing', async (path) => {
    renderAt(path, true)
    expect((await screen.findByTestId('administrator-page')).textContent).toContain('managed by its administrators')
    expect(screen.getByTestId('administrator-page-back').getAttribute('href')).toBe('/apps')
    expect(mounted).not.toHaveBeenCalled()
  })

  it('holds a link inside the console as well', async () => {
    const router = renderAt('/apps', true)
    await screen.findByTestId('page')
    mounted.mockClear()
    await act(async () => {
      await router.navigate({ to: '/billing' as never })
    })
    expect(await screen.findByTestId('administrator-page')).toBeTruthy()
    expect(mounted).not.toHaveBeenCalled()
  })

  it.each(['/apps', '/settings', '/org/users', '/org/roles'])('%s opens', async (path) => {
    renderAt(path, true)
    expect(await screen.findByTestId('page')).toBeTruthy()
  })

  it.each(ADMINISTRATORS)('%s opens for an administrator of the installation', async (path) => {
    renderAt(path, false)
    expect(await screen.findByTestId('page')).toBeTruthy()
    expect(screen.queryByTestId('administrator-page')).toBeNull()
  })
})
