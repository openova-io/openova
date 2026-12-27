/**
 * AppsPage.handover.test.tsx — issues #764 + #768 lock-in.
 *
 * Ground truth:
 *   • When catalyst-api auto-fires the handover JWT mint after Phase-1
 *     reaches OutcomeReady, the wizard's provision page MUST render the
 *     "Open your Sovereign console →" affordance immediately and start
 *     a 5-second auto-redirect timer.
 *   • The signal arrives one of two ways: a typed SSE
 *     `handover-ready` event (live), OR the record's
 *     `handoverFiredAt` (replay). Both paths exercise the same UI
 *     surface, and neither carries a link the page may use: the link
 *     lives five minutes, so it is read from the record at the moment
 *     of the click or of the redirect.
 *
 * What this file proves:
 *
 *   1. GET-replay path: a /deployments/{id}/events response with
 *      `state.handoverFiredAt` set renders the green banner + the CTA.
 *   2. The CTA opens the link the record answers at the click, never
 *      the one that came with the history.
 *   3. The auto-redirect timer fires after 5 seconds (faked via
 *      Vitest fake timers).
 *   4. The document title flips to "✓ Sovereign ready — <fqdn>" while
 *      the handover-ready state is active.
 *
 * The live-SSE path (typed `handover-ready` event) is exercised by a
 * direct unit test on the hook; AppsPage gets the signal through the
 * same `handoverReady` state regardless of which source set it.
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
import { AppsPage } from './AppsPage'
import { useWizardStore } from '@/entities/deployment/store'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'
import { NotificationProvider } from '@/shared/ui/notifications'

const HANDOVER_URL = 'https://console.otech.example.com/auth/handover?token=FRESH'
/** What a parent before this change replays: the link of the fire time, long dead. */
const DEAD_URL = 'https://console.otech.example.com/auth/handover?token=DEAD'

/**
 * Answers the history with a DEAD link and the record itself with `record`.
 * Only the read of the record may decide where the owner goes.
 */
function stubFetch(state: Record<string, unknown>, record: () => { status: number; body: unknown }) {
  globalThis.fetch = ((input: RequestInfo | URL) => {
    const isRecord = /\/v1\/deployments\/[^/?]+$/.test(String(input))
    const answer = isRecord
      ? record()
      : { status: 200, body: { events: [], state, done: true } }
    return Promise.resolve({
      ok: answer.status < 400,
      status: answer.status,
      json: () => Promise.resolve(answer.body),
    } as unknown as Response)
  }) as typeof fetch
}

async function withAssignSpy(run: (assign: ReturnType<typeof vi.fn>) => Promise<void>) {
  const original = window.location
  const assign = vi.fn()
  delete (window as { location?: Location }).location
  ;(window as unknown as { location: Partial<Location> }).location = {
    ...original,
    assign: assign as unknown as Location['assign'],
  } as Location
  try {
    await run(assign)
  } finally {
    ;(window as unknown as { location: Location }).location = original
  }
}

function renderProvisionWithReadyHandover(deploymentId: string) {
  const rootRoute = createRootRoute({
    component: () => (
      <NotificationProvider>
        <Outlet />
      </NotificationProvider>
    ),
  })
  const provisionRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId',
    component: () => <AppsPage disableStream />,
  })
  const detailRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId/app/$componentId',
    component: () => <div data-testid="app-detail-target" />,
  })
  const jobsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId/jobs',
    component: () => <div data-testid="jobs-target" />,
  })
  const wizardRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/wizard',
    component: () => <div data-testid="wizard-target" />,
  })
  const tree = rootRoute.addChildren([provisionRoute, detailRoute, jobsRoute, wizardRoute])
  const router = createRouter({
    routeTree: tree,
    history: createMemoryHistory({ initialEntries: [`/provision/${deploymentId}`] }),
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
  // Stub fetch so useDeploymentEvents' history-replay path returns a
  // ready-with-handover snapshot, as an older parent still answers it:
  // with the dead link of the fire time inside.
  const state = {
    id: 'dep-handover-1',
    status: 'ready',
    sovereignFQDN: 'otech.example.com',
    handoverURL: DEAD_URL,
    handoverFiredAt: '2026-05-04T15:00:00Z',
    phase1Outcome: 'ready',
  }
  stubFetch(state, () => ({ status: 200, body: { ...state, handoverURL: HANDOVER_URL } }))
})

afterEach(() => {
  cleanup()
  vi.useRealTimers()
})

describe('AppsPage — handover-ready (#764, #768)', () => {
  it('renders the green "Open your Sovereign console →" banner when the hand-over has fired', async () => {
    renderProvisionWithReadyHandover('dep-handover-1')

    const banner = await screen.findByTestId('sov-handover-ready-banner')
    expect(banner).toBeTruthy()

    const cta = await screen.findByTestId('sov-handover-ready-cta')
    expect(cta).toBeTruthy()
    // No link is rendered: one that lies in the page would grow old there.
    expect(cta.tagName).toBe('BUTTON')
    expect(document.body.innerHTML).not.toContain('token=')
    expect(cta.textContent).toContain('Open your Sovereign console')
  })

  it('renders the FQDN inside the banner title', async () => {
    renderProvisionWithReadyHandover('dep-handover-2')
    const banner = await screen.findByTestId('sov-handover-ready-banner')
    expect(banner.textContent).toContain('Sovereign is ready')
    expect(banner.textContent).toContain('otech.example.com')
  })

  it('goes to a freshly read link after the 5-second auto-redirect timer', async () => {
    // Stub window.location.assign — the production code performs a real
    // top-level navigation, which jsdom can't follow. We replace
    // window.location with a copy whose assign is a spy. We use real timers + a short window.setTimeout poll because
    // mixing vi.useFakeTimers() with @testing-library waitFor (which
    // needs the microtask queue + real timeouts) caused the test to
    // hang on the post-banner-render flush.
    const original = window.location
    const hrefSpy = vi.fn()
    delete (window as { location?: Location }).location
    ;(window as unknown as { location: Partial<Location> }).location = {
      ...original,
      assign: hrefSpy as unknown as Location['assign'],
    } as Location

    try {
      renderProvisionWithReadyHandover('dep-handover-3')

      // The banner is rendered — that proves handoverReady is set,
      // which in turn proves the 5-second timer has been scheduled
      // (the timer-arming effect runs in the same render cycle as
      // the banner).
      const cta = await screen.findByTestId('sov-handover-ready-cta')
      expect(cta).toBeTruthy()

      // Wait up to 6 seconds (with a small buffer) for the timer to
      // read the record and open the link it answers.
      await waitFor(
        () => {
          expect(hrefSpy).toHaveBeenCalledWith(HANDOVER_URL)
        },
        { timeout: 6000, interval: 200 },
      )
      expect(hrefSpy).toHaveBeenCalledTimes(1)
    } finally {
      // Restore window.location.
      ;(window as unknown as { location: Location }).location = original
    }
  }, 10000)

  it('flips document.title to "✓ Sovereign ready — <fqdn>" while handover is active', async () => {
    renderProvisionWithReadyHandover('dep-handover-4')
    await waitFor(() => {
      expect(document.title).toContain('Sovereign ready')
      expect(document.title).toContain('otech.example.com')
    })
  })
})

describe('AppsPage — the owner never lands on a dead link', () => {
  const STATE = {
    id: 'dep-handover-5',
    status: 'ready',
    sovereignFQDN: 'otech.example.com',
    handoverURL: DEAD_URL,
    handoverFiredAt: '2026-05-04T15:00:00Z',
    phase1Outcome: 'ready',
  }

  it('the click opens the link the record answers, not the replayed one', async () => {
    await withAssignSpy(async (assign) => {
      renderProvisionWithReadyHandover('dep-handover-5')
      fireEvent.click(await screen.findByTestId('sov-handover-ready-cta'))
      await waitFor(() => expect(assign).toHaveBeenCalledTimes(1))
      expect(assign).toHaveBeenCalledWith(HANDOVER_URL)
    })
  })

  it('no fresh link: says so in words, stays on the page, and "Try again" asks once more', async () => {
    let link: string | undefined
    stubFetch(STATE, () => ({ status: 200, body: { ...STATE, handoverURL: link } }))
    await withAssignSpy(async (assign) => {
      renderProvisionWithReadyHandover('dep-handover-6')
      fireEvent.click(await screen.findByTestId('sov-handover-ready-cta'))
      const again = await screen.findByRole('button', { name: /try again/i })
      expect(screen.getByTestId('sov-handover-ready-sub').textContent).toMatch(/link/i)
      expect(assign).not.toHaveBeenCalled()

      link = HANDOVER_URL
      fireEvent.click(again)
      await waitFor(() => expect(assign).toHaveBeenCalledWith(HANDOVER_URL))
      expect(assign).toHaveBeenCalledTimes(1)
    })
  })
})

describe('AppsPage — a fired hand-over is not "ready" while a region is short (#7902)', () => {
  // The record of 15 November 2026: status ready, the hand-over fired, and
  // the follower region still installing or failed.
  beforeEach(() => {
    const state = {
      id: 'dep-two-regions',
      status: 'ready',
      sovereignFQDN: 'otech.example.com',
      handoverURL: DEAD_URL,
      handoverFiredAt: '2026-11-15T06:15:24Z',
      phase1Outcome: 'ready',
      secondaryDegraded: true,
      regions: [
        { region: 'region-a', primary: true, hrReady: 67, hrTotal: 67, degraded: false },
        { region: 'region-b', primary: false, hrReady: 55, hrTotal: 63, degraded: true },
      ],
    }
    stubFetch(state, () => ({ status: 200, body: { ...state, handoverURL: HANDOVER_URL } }))
  })

  it('names the region instead of saying ready, keeps the way in, and does not redirect', async () => {
    const original = window.location
    const hrefSpy = vi.fn()
    delete (window as { location?: Location }).location
    ;(window as unknown as { location: Partial<Location> }).location = {
      ...original,
      assign: hrefSpy as unknown as Location['assign'],
    } as Location
    const titleBefore = document.title

    try {
      renderProvisionWithReadyHandover('dep-two-regions')

      const notice = await screen.findByTestId('sov-handover-not-ready-banner')
      expect(notice.textContent).toContain('Not every region is installed yet')
      expect(notice.textContent).toContain('Region region-b: 55 of 63 releases installed')
      expect(notice.textContent).not.toContain('Sovereign is ready')
      expect(screen.getByTestId('sov-handover-not-ready-cta').tagName).toBe('BUTTON')

      // No ready banner, no ready toast action, no title flip.
      expect(screen.queryByTestId('sov-handover-ready-banner')).toBeNull()
      expect(screen.queryByTestId('sov-handover-open-now')).toBeNull()
      expect(document.title).toBe(titleBefore)

      // The 5-second redirect of the ready path must not be armed.
      await new Promise((resolve) => setTimeout(resolve, 5600))
      expect(hrefSpy).not.toHaveBeenCalled()

      // The owner may still go in by hand, over a link read at the click.
      fireEvent.click(screen.getByTestId('sov-handover-not-ready-cta'))
      await waitFor(() => expect(hrefSpy).toHaveBeenCalledWith(HANDOVER_URL))
    } finally {
      ;(window as unknown as { location: Location }).location = original
    }
  }, 10000)
})
