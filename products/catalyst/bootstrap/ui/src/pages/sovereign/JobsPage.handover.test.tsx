/**
 * JobsPage.handover.test.tsx — post-#3646 lock-in.
 *
 * Gap C (the `applyHandoverStageOverride` client-side coercion) is GONE:
 * after the #3646 de-merge the JobsPage renders ONE backend list and no
 * longer ingests the openova-flow snapshot's synthetic Apps/Handover/
 * Cutover phantom groups as a list source — so there is nothing to coerce.
 * The honest replacement assertion lives in
 * `JobsPage — #3646 honest list (no phantom lifecycle rows)`: a backend
 * `/jobs` payload that carries NO Apps/Handover phantom rows produces a
 * table with NO Apps/Handover rows (the client never fabricates them).
 *
 * Gap D — the handover redirect banner — is UNCHANGED and still covered:
 * once handover fires (status=ready / handoverFiredAt non-null) the
 * operator sees a 3-2-1 countdown banner with an "Open your Sovereign
 * console →" CTA + a Cancel button; the timer auto-fires
 * window.location.assign(handoverURL) once when the countdown reaches 0.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'
import {
  RouterProvider,
  createRouter,
  createRootRoute,
  createRoute,
  createMemoryHistory,
  Outlet,
} from '@tanstack/react-router'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'

// eslint-disable-next-line import/first
import { JobsPage } from './JobsPage'

const DEP_ID = 'f9472ed4d2b9cc2d'
const HANDOVER_URL =
  'https://console.t120.omani.works/auth/handover?token=eyJ.AAA.BBB'

function renderJobs(opts: { disableHandoverAutoRedirect?: boolean; disableJobsBackfill?: boolean } = {}) {
  const rootRoute = createRootRoute({ component: () => <Outlet /> })
  const jobsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId/jobs',
    component: () => (
      <JobsPage
        disableStream
        disableJobsBackfill={opts.disableJobsBackfill ?? true}
        disableHandoverAutoRedirect={opts.disableHandoverAutoRedirect ?? true}
      />
    ),
  })
  const homeRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId',
    component: () => <div data-testid="apps-target" />,
  })
  const jobDetailRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId/jobs/$jobId',
    component: () => <div data-testid="job-detail-target" />,
  })
  const flowRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId/flow',
    component: () => <div data-testid="flow-target" />,
  })
  const wizardRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/wizard',
    component: () => <div data-testid="wizard-target" />,
  })
  const dashboardRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/dashboard',
    component: () => <div data-testid="dashboard-target" />,
  })
  const tree = rootRoute.addChildren([
    jobsRoute,
    homeRoute,
    jobDetailRoute,
    flowRoute,
    wizardRoute,
    dashboardRoute,
  ])
  const router = createRouter({
    routeTree: tree,
    history: createMemoryHistory({
      initialEntries: [`/provision/${DEP_ID}/jobs`],
    }),
  })
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false, gcTime: 0 } },
  })
  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  useWizardStore.setState({ ...INITIAL_WIZARD_STATE })

  // Stub the deployment events fetch — returns a 'ready' snapshot with
  // handoverFiredAt populated, as an older parent still answers it.
  const state = {
    id: DEP_ID,
    status: 'ready',
    sovereignFQDN: 't120.omani.works',
    handoverURL: DEAD_URL,
    handoverFiredAt: '2026-05-16T09:55:06Z',
    phase1Outcome: 'ready',
  }
  globalThis.fetch = ((input: RequestInfo | URL) => {
    // The history holds the dead link of the fire time; only the record
    // itself answers one that still opens the Sovereign.
    const isRecord = /\/v1\/deployments\/[^/?]+$/.test(String(input))
    const body = isRecord
      ? { ...state, handoverURL: HANDOVER_URL }
      : { events: [], state, done: true }
    return Promise.resolve({
      ok: true,
      status: 200,
      json: () => Promise.resolve(body),
    } as unknown as Response)
  }) as typeof fetch
})

afterEach(() => {
  cleanup()
  vi.useRealTimers()
})

/** What a parent before this change replays: the link of the fire time, long dead. */
const DEAD_URL = `${HANDOVER_URL}-DEAD`

describe('JobsPage — #3646 honest list (no phantom lifecycle rows)', () => {
  it('renders no Apps/Handover rows when the backend list carries none — the client never fabricates them', async () => {
    renderJobs()
    // The banner proves the page mounted + handover snapshot loaded.
    await screen.findByTestId('sov-jobs-handover-redirect-banner')
    // With the de-merge the client no longer synthesizes the openova-flow
    // Apps/Handover phantom groups; the backend list (empty here) is the
    // sole source, so NO phantom lifecycle rows appear.
    expect(screen.queryByTestId(`jobs-table-row-${DEP_ID}:apps`)).toBeNull()
    expect(screen.queryByTestId(`jobs-table-row-${DEP_ID}:handover`)).toBeNull()
  })
})

describe('JobsPage — no ready banner above rows or regions that are not ready (#7902)', () => {
  const READY_STATE = {
    id: DEP_ID,
    status: 'ready',
    sovereignFQDN: 't120.omani.works',
    handoverURL: HANDOVER_URL,
    handoverFiredAt: '2026-11-15T06:15:24Z',
    phase1Outcome: 'ready',
  }

  function stubFetch(state: Record<string, unknown>, jobs: unknown[]) {
    globalThis.fetch = ((input: RequestInfo | URL) => {
      const url = String(input)
      const body = /\/jobs(\?|$)/.test(url)
        ? { jobs }
        : { events: [], state, done: true }
      return Promise.resolve({
        ok: true,
        status: 200,
        json: () => Promise.resolve(body),
      } as unknown as Response)
    }) as typeof fetch
  }

  function installRow(name: string, status: string) {
    return {
      id: `${DEP_ID}:${name}`,
      jobName: name,
      displayName: name,
      type: 'install',
      kind: 'install',
      appId: name.replace(/^install-/, ''),
      parentId: '',
      dependsOn: [],
      childIds: [],
      status,
      startedAt: '2026-11-15T05:00:00Z',
      finishedAt: status === 'succeeded' ? '2026-11-15T05:10:00Z' : null,
      durationMs: 0,
    }
  }

  it('a region short of its releases: the notice names it, there is no countdown and no redirect', async () => {
    stubFetch(
      {
        ...READY_STATE,
        secondaryDegraded: true,
        regions: [
          { region: 'region-a', primary: true, hrReady: 67, hrTotal: 67, degraded: false },
          { region: 'region-b', primary: false, hrReady: 55, hrTotal: 63, degraded: true },
        ],
      },
      [],
    )
    const original = window.location
    const assignSpy = vi.fn()
    delete (window as { location?: Location }).location
    ;(window as unknown as { location: Partial<Location> }).location = {
      ...original,
      assign: assignSpy as unknown as Location['assign'],
    } as Location
    try {
      // The redirect is ENABLED: only the ready claim may stop it.
      renderJobs({ disableHandoverAutoRedirect: false })
      const notice = await screen.findByTestId('sov-jobs-handover-not-ready')
      expect(notice.textContent).toContain('Not every region is installed yet')
      expect(notice.textContent).toContain('Region region-b: 55 of 63 releases installed')
      expect(notice.textContent).not.toContain('Sovereign is ready')
      expect(screen.getByTestId('sov-jobs-handover-not-ready-cta').tagName).toBe('BUTTON')
      expect(screen.queryByTestId('sov-jobs-handover-redirect-banner')).toBeNull()
      expect(screen.queryByTestId('sov-jobs-handover-redirect-countdown')).toBeNull()
      await new Promise((resolve) => setTimeout(resolve, 4200))
      expect(assignSpy).not.toHaveBeenCalled()
    } finally {
      ;(window as unknown as { location: Location }).location = original
    }
  }, 10000)

  it('its own install rows still Running: no ready banner above them', async () => {
    stubFetch(READY_STATE, [
      installRow('install-cilium', 'succeeded'),
      installRow('install-region-b:keycloak', 'running'),
      installRow('install-region-b:harbor', 'failed'),
    ])
    renderJobs({ disableHandoverAutoRedirect: true, disableJobsBackfill: false })
    const notice = await screen.findByTestId('sov-jobs-handover-not-ready')
    expect(notice.textContent).toContain('Release installs: 1 still installing, 1 failed')
    expect(screen.queryByTestId('sov-jobs-handover-redirect-banner')).toBeNull()
  })

  it('every install row succeeded and no region short: the ready banner shows', async () => {
    stubFetch(
      {
        ...READY_STATE,
        regions: [
          { region: 'region-a', primary: true, hrReady: 67, hrTotal: 67, degraded: false },
          { region: 'region-b', primary: false, hrReady: 63, hrTotal: 63, degraded: false },
        ],
      },
      [installRow('install-cilium', 'succeeded'), installRow('install-region-b:keycloak', 'succeeded')],
    )
    renderJobs({ disableHandoverAutoRedirect: true, disableJobsBackfill: false })
    const banner = await screen.findByTestId('sov-jobs-handover-redirect-banner')
    expect(banner.textContent).toContain('Sovereign is ready')
    expect(screen.queryByTestId('sov-jobs-handover-not-ready')).toBeNull()
  })
})

describe('JobsPage — Gap D: handover redirect banner', () => {
  it('renders the 3-2-1 countdown banner when handover has fired', async () => {
    renderJobs({ disableHandoverAutoRedirect: true })

    const banner = await screen.findByTestId('sov-jobs-handover-redirect-banner')
    expect(banner).toBeTruthy()
    expect(banner.textContent).toContain('Sovereign is ready')
    expect(banner.textContent).toContain('t120.omani.works')

    const cta = await screen.findByTestId('sov-jobs-handover-redirect-cta')
    expect(cta.tagName).toBe('BUTTON')
    expect(document.body.innerHTML).not.toContain('token=')
    expect(cta.textContent).toContain('Open your Sovereign console')

    // Initial countdown value is rendered (3 seconds).
    const countdown = await screen.findByTestId(
      'sov-jobs-handover-redirect-countdown',
    )
    expect(countdown.textContent).toBe('3')
  })

  it('Cancel button suppresses the banner for the rest of the page lifetime', async () => {
    renderJobs({ disableHandoverAutoRedirect: true })

    const cancel = await screen.findByTestId('sov-jobs-handover-redirect-cancel')
    fireEvent.click(cancel)

    // Banner is removed from the DOM after cancel.
    await waitFor(() => {
      expect(
        screen.queryByTestId('sov-jobs-handover-redirect-banner'),
      ).toBeNull()
    })
  })

  it('auto-redirect opens a freshly read link once when the countdown reaches 0', async () => {
    // Stub window.location.assign — production code performs a real
    // top-level navigation, which jsdom can't follow. Replace
    // window.location with a writeable proxy whose `assign` is a spy.
    const original = window.location
    const assignSpy = vi.fn()
    delete (window as { location?: Location }).location
    ;(window as unknown as { location: Partial<Location> }).location = {
      ...original,
      assign: assignSpy as unknown as Location['assign'],
    } as Location

    try {
      // Render with the auto-redirect ENABLED so the interval timer
      // ticks down to 0. The countdown is 3 seconds; with the 1s
      // setInterval that's a 3-4 second real-time wait.
      renderJobs({ disableHandoverAutoRedirect: false })

      const banner = await screen.findByTestId(
        'sov-jobs-handover-redirect-banner',
      )
      expect(banner).toBeTruthy()

      await waitFor(
        () => {
          expect(assignSpy).toHaveBeenCalledWith(HANDOVER_URL)
        },
        { timeout: 6000, interval: 200 },
      )
      // The redirect MUST fire exactly once across the countdown lifecycle.
      expect(assignSpy).toHaveBeenCalledTimes(1)
    } finally {
      ;(window as unknown as { location: Location }).location = original
    }
  }, 10000)
})
