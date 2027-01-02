/**
 * AppDetail.orgscope.test.tsx (ACC-623): the tabs of an application in the
 * console of an Organization. The administrators' tabs (Resources, Logs,
 * Members) are not offered; their address shows one sentence and a way back
 * and reads nothing of the cluster. Compliance reads the Organization's own
 * posture, never the Sovereign's.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'

const DEP = 'd0123456789abcde'

const scope = vi.hoisted(() => ({
  orgScoped: true,
  loading: false,
  applications: undefined as { all: boolean; environments: string[] } | undefined,
}))
const asked = vi.hoisted(() => ({ urls: [] as string[], posture: [] as string[] }))

vi.mock('@/shared/lib/useConsoleScope', async (original) => ({
  ...(await original<typeof import('@/shared/lib/useConsoleScope')>()),
  useConsoleScope: () => ({ ...scope, org: scope.orgScoped ? 'acme' : null }),
}))
vi.mock('./PortalShell', () => ({ PortalShell: ({ children }: { children: React.ReactNode }) => <div>{children}</div> }))
vi.mock('@/widgets/topology/PlacementEditor', () => ({ PlacementEditor: () => <div /> }))
vi.mock('@/shared/lib/oidc', () => ({ loadTokens: async () => ({ accessToken: 'tok' }) }))
vi.mock('./AppDetail/ComplianceTab', () => ({
  ComplianceTab: ({ sovereignId }: { sovereignId: string }) => {
    asked.posture.push(sovereignId)
    return <div data-testid="compliance" />
  },
}))

const APP = { name: 'blog', namespace: 'acme', uid: 'uid-blog', blueprint: 'bp-wordpress', targetNamespace: 'acme', environmentRef: 'acme-dev', phase: 'Ready', conditions: [] }

vi.mock('@/shared/lib/authedFetch', () => ({
  authedFetch: async (input: RequestInfo | URL) => {
    const url = String(input)
    asked.urls.push(url)
    const body = /\/applications\/blog(\?|$)/.test(url) ? APP : { items: [], targets: [], events: [], conditions: [] }
    return new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } })
  },
}))

import { AppDetail } from './AppDetail'

function renderAt(tab: string) {
  const root = createRootRoute({ component: () => <Outlet /> })
  const at = (path: string) =>
    createRoute({ getParentRoute: () => root, path, component: () => <AppDetail disableStream /> })
  const router = createRouter({
    routeTree: root.addChildren([
      at('/provision/$deploymentId/app/$componentId'),
      at('/provision/$deploymentId/app/$componentId/$tab'),
    ]),
    history: createMemoryHistory({ initialEntries: [`/provision/${DEP}/app/blog${tab && `/${tab}`}`] }),
  })
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <RouterProvider router={router as never} />
    </QueryClientProvider>,
  )
}

const tabNames = () => screen.getAllByRole('tab').map((t) => (t.textContent ?? '').trim())
const clusterReads = () => asked.urls.filter((u) => /\/k8s\/|\/rbac\//.test(u))

beforeEach(() => {
  asked.urls = []
  asked.posture = []
  useWizardStore.setState({ ...INITIAL_WIZARD_STATE })
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      asked.urls.push(String(input))
      return new Response(JSON.stringify({ events: [], done: false }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    }),
  )
})

afterEach(() => {
  cleanup()
  scope.orgScoped = true
  scope.loading = false
  scope.applications = undefined
  vi.unstubAllGlobals()
})

describe('the tabs of an application in the console of an Organization', () => {
  it('offers Endpoints and Compliance, not Resources, Logs or Members', async () => {
    renderAt('')
    await screen.findAllByRole('tab')
    const names = tabNames().join(' | ')
    expect(names).toMatch(/Endpoints/)
    expect(names).toMatch(/Compliance/)
    expect(names).not.toMatch(/Resources|Logs|Members/)
  })

  it.each(['resources', 'logs', 'members'])('the address of %s says whose view it is, reads nothing and leads back', async (tab) => {
    renderAt(tab)
    expect((await screen.findByTestId('app-tab-administrator-panel')).textContent).toContain('administrators of the installation')
    expect(clusterReads()).toEqual([])
    fireEvent.click(screen.getByTestId('app-tab-administrator-back'))
    expect(screen.queryByTestId('app-tab-administrator-panel')).toBeNull()
  })

  it('reads the posture of the Organization', async () => {
    renderAt('compliance')
    await screen.findByTestId('compliance')
    expect(new Set(asked.posture)).toEqual(new Set(['@organization']))
  })

  it('offers nothing of the administrators and reads nothing until the session is known', async () => {
    scope.orgScoped = false
    scope.loading = true
    renderAt('resources')
    expect((await screen.findByTestId('app-tab-administrator-panel')).textContent).toBe('Loading…')
    expect(tabNames().join(' | ')).not.toMatch(/Resources|Logs|Members/)
    expect(clusterReads()).toEqual([])
  })

  it('keeps every tab for an administrator of the installation', async () => {
    scope.orgScoped = false
    renderAt('compliance')
    await screen.findByTestId('compliance')
    const names = tabNames().join(' | ')
    for (const name of ['Resources', 'Logs', 'Endpoints', 'Members', 'Compliance']) expect(names).toContain(name)
    expect(new Set(asked.posture)).toEqual(new Set([DEP]))
  })
})

describe('the buttons that change an application (ACC-671)', () => {
  const BUTTONS = {
    settings: ['settings-tab-upgrade-btn', 'settings-tab-uninstall-btn'],
    topology: ['topology-tab-edit-placement'],
  }
  const PANEL = { settings: 'app-tab-settings-panel-content', topology: 'topology-tab-placement-panel' }

  it.each([
    ['a reader', { all: false, environments: [] }, false],
    ['a developer of another Environment', { all: false, environments: ['acme-prod'] }, false],
    ['a developer of this Environment', { all: false, environments: ['acme-dev'] }, true],
    ['an owner', { all: true, environments: [] }, true],
  ])('%s', async (_, applications, offered) => {
    scope.applications = applications
    for (const tab of ['settings', 'topology'] as const) {
      renderAt(tab)
      await screen.findByTestId(PANEL[tab])
      for (const button of BUTTONS[tab]) {
        if (offered) expect(await screen.findByTestId(button)).toBeTruthy()
        else expect(screen.queryByTestId(button)).toBeNull()
      }
      if (!offered) {
        // The application itself is there: its version, or its placement.
        await vi.waitFor(() => expect(asked.urls.some((u) => /\/applications\/blog(\?|$)/.test(u))).toBe(true))
        expect(screen.queryByTestId('install-form-submit-btn')).toBeNull()
        expect(screen.queryByText(/uninstall|edit placement|^save$/i)).toBeNull()
      }
      cleanup()
    }
  })
})
