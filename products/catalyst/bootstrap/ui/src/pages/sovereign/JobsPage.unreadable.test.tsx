/**
 * JobsPage.unreadable.test.tsx — on the Sovereign's own console a read of the
 * jobs that failed is told in words. Before, the page showed every component
 * as pending, or "No jobs match".
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import {
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'otech.example' },
  detectMode: () => ({ mode: 'sovereign', sovereignFQDN: 'otech.example' }),
}))
vi.mock('./PortalShell', () => ({
  PortalShell: ({ children }: { children?: React.ReactNode }) => <div>{children}</div>,
}))

import { JobsPage } from './JobsPage'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'

function renderJobs(jobsStatus: number, jobsBody: unknown) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) =>
      String(input).includes('/jobs')
        ? new Response(JSON.stringify(jobsBody), { status: jobsStatus })
        : new Response(JSON.stringify({ events: [], done: false }), { status: 200 }),
    ),
  )
  const root = createRootRoute()
  const jobs = createRoute({
    getParentRoute: () => root,
    path: '/provision/$deploymentId/jobs',
    component: () => <JobsPage disableStream />,
  })
  const router = createRouter({
    routeTree: root.addChildren([jobs]),
    history: createMemoryHistory({
      initialEntries: ['/provision/0123456789abcdef/jobs?view=list&kind=lifecycle'],
    }),
  })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  useWizardStore.setState({ ...INITIAL_WIZARD_STATE })
  vi.stubGlobal('EventSource', FakeEventSource)
})

afterEach(() => {
  cleanup()
  resetLiveStreams()
  vi.unstubAllGlobals()
})

describe('JobsPage without a readable list', () => {
  it('says that the role may not see the jobs, and shows no table', async () => {
    renderJobs(403, { error: 'forbidden' })
    expect((await screen.findByTestId('jobs-unreadable')).textContent).toBe(
      'Your role may not see the jobs.',
    )
    expect(screen.queryByTestId('jobs-table')).toBeNull()
  })

  it('does not call a list the server answered empty unreadable', async () => {
    renderJobs(200, { jobs: [] })
    expect(await screen.findByTestId('jobs-table')).toBeTruthy()
    expect(screen.queryByTestId('jobs-unreadable')).toBeNull()
  })
})
