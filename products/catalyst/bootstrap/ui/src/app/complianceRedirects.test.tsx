/**
 * complianceRedirects.test.tsx — every address of the deleted compliance
 * pages (CMP-053) lands on its tab of the posture hub. The routes under test
 * are the ones router.tsx mounts (complianceRedirectRoutes), under stand-ins
 * of the root, the console layout and /app; the hub's two tabs are stubs.
 */
import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, render, waitFor } from '@testing-library/react'
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router'
import { readState } from '@/pages/sovereign/posture/state'
import { complianceRedirectRoutes } from './complianceRedirects'

function buildRouter(initialPath: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const layout = createRoute({ getParentRoute: () => root, id: '_console', component: () => <Outlet /> })
  const app = createRoute({ getParentRoute: () => root, path: '/app', component: () => <Outlet /> })
  const tabs = ['/posture', '/posture/policies'].map((path) =>
    createRoute({ getParentRoute: () => layout, path, component: () => <div data-testid="tab">{path}</div> }),
  )
  const tree = root.addChildren([
    ...complianceRedirectRoutes('root', () => root),
    layout.addChildren([...tabs, ...complianceRedirectRoutes('console', () => layout)]),
    app.addChildren(complianceRedirectRoutes('app', () => app)),
  ])
  return createRouter({ routeTree: tree, history: createMemoryHistory({ initialEntries: [initialPath] }) })
}

afterEach(() => cleanup())

describe('the addresses of the deleted compliance pages open the posture hub', () => {
  for (const [from, pathname, open] of [
    ['/sre/compliance', '/posture', ''],
    ['/app/sre/compliance', '/posture', ''],
    ['/admin/compliance/sre', '/posture', ''],
    ['/compliance/policy/probes-present', '/posture/policies', 'probes-present'],
    ['/admin/compliance/policy/multi-replica-drainability', '/posture/policies', 'multi-replica-drainability'],
  ] as const) {
    it(`${from} → ${pathname}${open ? `?open=${open}` : ''}`, async () => {
      const router = buildRouter(from)
      const view = render(<RouterProvider router={router} />)
      await waitFor(() => expect(view.getByTestId('tab').textContent).toBe(pathname))
      expect(router.state.location.pathname).toBe(pathname)
      expect(router.state.location.search).toEqual(open ? { open } : {})
      expect(readState(router.state.location.search).open).toBe(open)
    })
  }
})
