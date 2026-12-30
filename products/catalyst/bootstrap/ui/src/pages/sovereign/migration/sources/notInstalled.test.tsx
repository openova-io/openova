/**
 * notInstalled.test.tsx — /migration on a Sovereign without bp-vm-migration:
 * the k8s list answers its plain-text 404 for a kind that is not served, and
 * every tab and detail page says that migration is not installed. A 404 of
 * another cause keeps its own sentence.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { RouterProvider, createMemoryHistory, createRootRoute, createRouter } from '@tanstack/react-router'
import { MigrationLayout } from './MigrationLayout'
import type { MigrationTab } from './model'

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({ useResolvedDeploymentId: () => ({ deploymentId: 'd1', isLoading: false }) }))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))
vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'x.example' },
  detectMode: async () => ({ mode: 'sovereign', sovereignFQDN: 'x.example' }),
}))

const SENTENCE = 'Migration is not installed on this Sovereign.'
const notServed = (kind: string) => new Response(`k8scache: kind "${kind}" not registered\n`, { status: 404, headers: { 'Content-Type': 'text/plain; charset=utf-8' } })

let answer: (kind: string) => Response
let reads: string[]

beforeEach(() => {
  answer = notServed
  reads = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const kind = new URL(String(input), 'http://h').pathname.match(/\/sovereigns\/d1\/k8s\/([a-z]+)$/)?.[1]
      if (!kind) return new Response(JSON.stringify({ email: 'ana@example.org', tier: 'admin' }), { status: 200 })
      reads.push(kind)
      return answer(kind)
    }),
  )
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function show(props: { tab: MigrationTab; plan?: string; migration?: string }) {
  const router = createRouter({ routeTree: createRootRoute({ component: () => <MigrationLayout {...props} /> }), history: createMemoryHistory({ initialEntries: ['/'] }) })
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

describe('/migration without bp-vm-migration', () => {
  it.each([
    ['the Sources tab', { tab: 'sources' }],
    ['the Plans tab', { tab: 'plans' }],
    ['the Migrations tab', { tab: 'migrations' }],
    ['the page of a plan', { tab: 'plans', plan: 'p1' }],
    ['the page of a migration', { tab: 'migrations', migration: 'm1' }],
  ] as const)('%s says that migration is not installed', async (_name, props) => {
    show(props)
    const state = await screen.findByTestId('migration-not-installed')
    expect([...state.querySelectorAll('p')].map((p) => p.textContent)).toEqual([
      SENTENCE,
      'Install the Blueprint bp-vm-migration to move virtual machines from a source onto this Sovereign.',
    ])
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.queryByText(/The server answered/)).toBeNull()
    // The tab strip stays, and the list of the tab is read once.
    expect(screen.getByTestId(`migration-tab-${props.tab}`).getAttribute('aria-selected')).toBe('true')
    const own = { sources: 'sourceprovider', plans: 'migrationplan', migrations: 'migration' }[props.tab]
    expect(reads.filter((k) => k === own)).toHaveLength(1)
  })

  it('shows the page once the Blueprint is installed and the list is read again', async () => {
    show({ tab: 'sources' })
    await screen.findByTestId('migration-not-installed')
    answer = () => new Response(JSON.stringify({ items: [] }), { status: 200 })
    fireEvent.click(screen.getByText('Read again'))
    await screen.findByTestId('migration-sources-empty')
    expect(screen.queryByTestId('migration-not-installed')).toBeNull()
  })

  it.each([
    ['a cluster the cache does not know', 404, 'k8scache: cluster "d1" not registered\n'],
    ['a 404 without a text', 404, ''],
    ['another status with the same text', 503, 'k8scache: kind "sourceprovider" not registered\n'],
  ])('keeps the error of the list for %s', async (_name, status, text) => {
    answer = () => new Response(text, { status })
    show({ tab: 'sources' })
    expect((await screen.findByTestId('migration-sources-error')).querySelector('p')?.textContent).toBe(`The list could not be read: The server answered ${status}.`)
    expect(screen.queryByTestId('migration-not-installed')).toBeNull()
  })
})
