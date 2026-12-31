/**
 * DecommissionPage.test.tsx — sovereign self-decommission UI lock-in.
 *
 * Coverage:
 *   1. Submit button is disabled by default.
 *   2. All four gates (typed FQDN, the required credentials of the
 *      deployment's cloud profile, data-loss acknowledgement, valid backup
 *      destination) must be satisfied before the submit unlocks.
 *   3. Choosing S3 backup reveals four extra inputs and re-locks the
 *      submit until they are filled.
 *   4. Clicking submit fires `POST /api/v1/deployments/{id}/wipe` with
 *      the credentials map + the backup-destination payload; the report
 *      is read from GET /api/v1/deployments/{id} once it is wiped.
 *   5. A non-200 response surfaces an error pre tag without rendering
 *      the success view.
 *   6. CLD-124: the credential inputs are those of the cloud profile the
 *      deployment names; an operator cloud asks for none; a record that
 *      names no cloud offers no wipe.
 *
 * The page is purely presentational; catalyst-api is answered at the
 * global fetch level (routes below). We do NOT exercise the real
 * catalyst-api or the real PDM client here — those are covered by the
 * Go tests.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  RouterProvider,
  createRouter,
  createRootRoute,
  createRoute,
  createMemoryHistory,
  Outlet,
} from '@tanstack/react-router'

import { DecommissionPage } from './DecommissionPage'
import { profileOf, routeKey } from '@/test/fixtures/providers-routes.fixture'

// useDeploymentEvents — stub the hook so the page doesn't try to attach
// an EventSource to a fake catalyst-api. The page needs:
//   • snapshot.sovereignFQDN — the typed-confirmation hint.
//   • state.eventsByTarget   — the unified LogPane log lines (issue
//                              #766). The synthetic events below
//                              mirror the real wipe-handler emissions
//                              (phase="wipe") so the streaming-view
//                              tests assert the LogPane renders them.
//
// `useDeploymentEventsLastOpts` records the most-recent invocation so
// the streaming-view tests can assert that `disableStream: false` was
// passed once the wipe POST landed (i.e. the SSE stream was actually
// attached during decommission, not just left disabled like during the
// pre-submit form view).
const useDeploymentEventsLastOpts: { current: { disableStream?: boolean } } = {
  current: {},
}
vi.mock('./useDeploymentEvents', () => ({
  useDeploymentEvents: (opts: { disableStream?: boolean }) => {
    useDeploymentEventsLastOpts.current = opts
    return {
      state: {
        apps: {},
        infra: { status: 'pending', message: null, lastEventTime: null, seenResources: new Set() },
        clusterBootstrap: { status: 'pending', message: null, lastEventTime: null },
        phase1WatchSkipped: false,
        phase1WatchSkippedReason: null,
        eventsByTarget: {
          // Synthetic wipe events — the catalyst-api emits these with
          // phase="wipe" today; the reducer's fall-through routes them
          // to the cluster-bootstrap bucket. The DecommissionPage
          // flatten collects every bucket so the precise key here
          // doesn't matter for the contract.
          __cluster_bootstrap__: [
            {
              time: '2026-05-04T17:00:00Z',
              phase: 'wipe',
              level: 'info',
              message: 'Wipe initiated for omantel.omani.works (was: failed)',
            },
            {
              time: '2026-05-04T17:00:01Z',
              phase: 'wipe',
              level: 'info',
              message: 'pack-a: Deleting LB lb-omantel-cp… Deleted (200)',
            },
            {
              time: '2026-05-04T17:00:02Z',
              phase: 'wipe',
              level: 'info',
              message:
                'pack-a orphan purge removed 4 resource(s) across kinds: firewalls=1, load_balancers=1, networks=1, servers=1',
            },
          ],
        },
      },
      snapshot: {
        sovereignFQDN: 'omantel.omani.works',
        result: { sovereignFQDN: 'omantel.omani.works' },
      },
      streamStatus: 'completed',
      streamError: null,
      startedAt: null,
      finishedAt: null,
      retry: () => {},
    }
  },
}))

function renderPage(deploymentId: string) {
  const rootRoute = createRootRoute({ component: () => <Outlet /> })
  const decommRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/decommission/$deploymentId',
    component: () => <DecommissionPage />,
  })
  const provisionRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/provision/$deploymentId',
    component: () => <div data-testid="provision-target" />,
  })
  const wizardRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/wizard',
    component: () => <div data-testid="wizard-target" />,
  })
  const tree = rootRoute.addChildren([decommRoute, provisionRoute, wizardRoute])
  const router = createRouter({
    routeTree: tree,
    history: createMemoryHistory({
      initialEntries: [`/decommission/${deploymentId}`],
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

// The cloud profile the deployment names (pack-a at site-1 of the shared
// fixture): api_token is required, project is optional.
const PROFILE_ROUTE = 'GET /v1/providers/pack-a?installation=site-1'
const FAILED_STATE = { id: 'dep-1', status: 'failed', sovereignFQDN: 'omantel.omani.works', provider: 'pack-a', installation: 'site-1' }
const TOKEN = 'a'.repeat(64)

type Route = (init?: RequestInit) => Response | Promise<Response>

function json(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
}

/** A fetch that answers the named routes and refuses every other call. */
function serve(table: Record<string, Route>) {
  return vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
    const key = routeKey(typeof input === 'string' || input instanceof URL ? input : input.url, init)
    const route = table[key]
    if (!route) throw new Error(`no answer for ${key}`)
    return route(init)
  })
}

/** The deployment and its cloud profile; over adds or replaces routes. */
function cloudOfDeployment(over: Record<string, Route> = {}): Record<string, Route> {
  return {
    'GET /v1/deployments/dep-1': () => json(200, FAILED_STATE),
    [PROFILE_ROUTE]: () => json(200, profileOf()),
    ...over,
  }
}

/** A report of a finished wipe, as lastWipeReport carries it. */
function wipedState(providerPurge: Record<string, string[]>) {
  return {
    ...FAILED_STATE,
    status: 'wiped',
    lastWipeReport: {
      deploymentId: 'dep-1',
      sovereignFQDN: 'omantel.omani.works',
      provider: 'pack-a',
      tofuDestroyed: true,
      providerPurge,
      pdmReleased: true,
      localCleaned: true,
      errors: [],
      wipedAt: '2026-05-04T17:05:00Z',
    },
  }
}

/** The wipe answers 202; from then on the deployment reads as wiped with the report. */
function wipeRoutes(providerPurge: Record<string, string[]>): Record<string, Route> {
  let posted = false
  return cloudOfDeployment({
    'POST /v1/deployments/dep-1/wipe': () => {
      posted = true
      return json(202, { deploymentId: 'dep-1', status: 'wiping' })
    },
    'GET /v1/deployments/dep-1': () => json(200, posted ? wipedState(providerPurge) : FAILED_STATE),
  })
}

/** Types the FQDN, the required token and the acknowledgement. */
async function fillGates() {
  fireEvent.change(await screen.findByTestId('decommission-confirm-text'), {
    target: { value: 'omantel.omani.works' },
  })
  fireEvent.change(await screen.findByTestId('decommission-credential-api_token'), {
    target: { value: TOKEN },
  })
  fireEvent.click(screen.getByTestId('decommission-acknowledge'))
}

describe('DecommissionPage', () => {
  beforeEach(() => {
    serve(cloudOfDeployment())
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('disables submit by default', async () => {
    renderPage('dep-1')
    const submit = await screen.findByTestId('decommission-submit')
    expect((submit as HTMLButtonElement).disabled).toBe(true)
  })

  it('renders the credential inputs of the cloud profile the deployment names', async () => {
    renderPage('dep-1')
    const token = (await screen.findByTestId('decommission-credential-api_token')) as HTMLInputElement
    const project = screen.getByTestId('decommission-credential-project') as HTMLInputElement
    expect(token.type).toBe('password')
    expect(project.type).toBe('text')
    expect(token.closest('label')?.textContent).toContain('Pack A at Site 1 · API token (required')
    expect(project.closest('label')?.textContent).toContain('Project (optional')
  })

  it('unlocks submit once all four gates pass, and not before the required credential is typed', async () => {
    renderPage('dep-1')
    const submit = await screen.findByTestId('decommission-submit')
    fireEvent.change(screen.getByTestId('decommission-confirm-text'), {
      target: { value: 'omantel.omani.works' },
    })
    fireEvent.click(screen.getByTestId('decommission-acknowledge'))
    fireEvent.change(await screen.findByTestId('decommission-credential-project'), {
      target: { value: 'proj-1' },
    })
    expect((submit as HTMLButtonElement).disabled).toBe(true)
    fireEvent.change(screen.getByTestId('decommission-credential-api_token'), {
      target: { value: TOKEN },
    })
    expect((submit as HTMLButtonElement).disabled).toBe(false)
  })

  it("asks for no credential when the cloud is wiped with the operator's", async () => {
    vi.restoreAllMocks()
    const operator = profileOf({ credentials: { source: 'operator', fields: profileOf().credentials.fields } })
    serve(cloudOfDeployment({ [PROFILE_ROUTE]: () => json(200, operator) }))
    renderPage('dep-1')
    expect((await screen.findByTestId('decommission-credentials-operator')).textContent).toContain(
      "Pack A at Site 1 is wiped with the operator's credentials",
    )
    expect(screen.queryByTestId('decommission-credential-api_token')).toBeNull()
    fireEvent.change(screen.getByTestId('decommission-confirm-text'), {
      target: { value: 'omantel.omani.works' },
    })
    fireEvent.click(screen.getByTestId('decommission-acknowledge'))
    expect((screen.getByTestId('decommission-submit') as HTMLButtonElement).disabled).toBe(false)
  })

  it('offers no wipe when the deployment record names no cloud', async () => {
    vi.restoreAllMocks()
    const fetchSpy = serve({ 'GET /v1/deployments/dep-1': () => json(200, { ...FAILED_STATE, provider: undefined, installation: undefined }) })
    renderPage('dep-1')
    expect((await screen.findByTestId('decommission-credentials-error')).textContent).toContain('Cloud: unknown')
    fireEvent.change(screen.getByTestId('decommission-confirm-text'), {
      target: { value: 'omantel.omani.works' },
    })
    fireEvent.click(screen.getByTestId('decommission-acknowledge'))
    expect((screen.getByTestId('decommission-submit') as HTMLButtonElement).disabled).toBe(true)
    // No profile is asked for: the console never infers a cloud.
    expect(fetchSpy.mock.calls.map(([u]) => String(u)).filter((u) => u.includes('/v1/providers'))).toEqual([])
  })

  it('re-locks the submit when S3 backup is chosen but inputs are empty', async () => {
    renderPage('dep-1')
    const submit = await screen.findByTestId('decommission-submit')
    await fillGates()
    expect((submit as HTMLButtonElement).disabled).toBe(false)

    // Switch to S3 — submit should re-lock until endpoint/bucket/keys
    // are populated.
    fireEvent.click(screen.getByTestId('decommission-backup-s3'))
    expect((submit as HTMLButtonElement).disabled).toBe(true)

    fireEvent.change(screen.getByTestId('decommission-backup-s3-endpoint'), {
      target: { value: 'https://objects.example.test' },
    })
    fireEvent.change(screen.getByTestId('decommission-backup-s3-bucket'), {
      target: { value: 'omantel-backup' },
    })
    fireEvent.change(screen.getByTestId('decommission-backup-s3-access'), {
      target: { value: 'AKIA-FAKE-KEY' },
    })
    fireEvent.change(screen.getByTestId('decommission-backup-s3-secret'), {
      target: { value: 'super-secret-fake-1234' },
    })
    expect((submit as HTMLButtonElement).disabled).toBe(false)
  })

  it('ends with the error of a wipe that ended failed, and the wipe can be asked again', async () => {
    vi.restoreAllMocks()
    let posted = false
    const error = 'wipe not complete: a disk is left: ask for the wipe again'
    serve(cloudOfDeployment({
      'POST /v1/deployments/dep-1/wipe': () => {
        posted = true
        return json(202, { deploymentId: 'dep-1', status: 'wiping' })
      },
      'GET /v1/deployments/dep-1': () => json(200, posted ? { ...FAILED_STATE, error } : FAILED_STATE),
    }))
    renderPage('dep-1')
    await fillGates()
    fireEvent.click(screen.getByTestId('decommission-submit'))
    await waitFor(() => expect(screen.getByTestId('decommission-error').textContent).toContain('a disk is left'))
    expect(screen.queryByTestId('decommission-success')).toBeNull()
    expect((screen.getByTestId('decommission-submit') as HTMLButtonElement).disabled).toBe(false)
  })

  it('POSTs the credentials map with the backup payload and renders the report by resource kind', async () => {
    vi.restoreAllMocks()
    const fetchSpy = serve(wipeRoutes({ servers: ['s1'], load_balancers: ['lb1', 'lb2'], networks: [] }))

    renderPage('dep-1')
    await fillGates()
    fireEvent.click(screen.getByTestId('decommission-submit'))

    await waitFor(() => screen.getByTestId('decommission-success'))
    const posts = fetchSpy.mock.calls.filter(([, init]) => init?.method === 'POST')
    expect(posts).toHaveLength(1)
    expect(String(posts[0]![0])).toContain('/v1/deployments/dep-1/wipe')
    const body = JSON.parse(posts[0]![1]?.body as string)
    expect(body).toEqual({ credentials: { api_token: TOKEN }, backup: { kind: 'none' } })
    const summary = screen.getByTestId('decommission-streaming-summary').textContent ?? ''
    expect(summary).toContain('Orphan purge complete for omantel.omani.works:')
    expect(summary).toContain('  load_balancers: 2 removed — lb1, lb2')
    expect(summary).toContain('  networks: 0 removed')
    expect(summary).toContain('  servers: 1 removed — s1')
  })

  it('surfaces a non-200 response as an inline error', async () => {
    vi.restoreAllMocks()
    serve(cloudOfDeployment({
      'POST /v1/deployments/dep-1/wipe': () => new Response('required (API token)', { status: 400 }),
    }))
    renderPage('dep-1')
    await fillGates()
    fireEvent.click(screen.getByTestId('decommission-submit'))

    const errPre = await screen.findByTestId('decommission-error')
    expect(errPre.textContent).toContain('HTTP 400')
    expect(screen.queryByTestId('decommission-success')).toBeNull()
  })
})

/* ── #766 — verbose live exec-log view during the wipe ──────────────
 *
 * Lock-in for the streaming view that replaces the static
 * "Decommissioning…" banner. The wipe handler in api/internal/handler/
 * wipe.go ALREADY emits a per-resource SSE stream — the page now
 * subscribes to it via useDeploymentEvents and pipes the events
 * through the unified LogPane (the same component /provision/<id>
 * uses for per-job logs). Assertions:
 *
 *   1. While the wipe POST is in flight, the streaming layout (LogPane
 *      + STREAMING chip + per-event log lines) is rendered, NOT the
 *      pre-submit form.
 *   2. The SSE stream is actually attached: the page passes
 *      `disableStream: false` to useDeploymentEvents during streaming.
 *   3. Once the wipe report arrives, the layout flips to the COMPLETE
 *      chip + green checkmark + purge summary + countdown row.
 *      The historical log is preserved (operator can scroll back).
 *   4. The summary surfaces every resource kind the report names with
 *      the removed count — the founder-verbatim "0 of every kind" DoD.
 */
describe('DecommissionPage — #766 streaming exec-log view', () => {
  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  it('renders the unified LogPane streaming layout while the wipe POST is in flight', async () => {
    // Pending POST — the wipe hangs forever for this test so we can
    // observe the in-flight UI state without a race against the
    // success handler.
    serve(cloudOfDeployment({
      'POST /v1/deployments/dep-1/wipe': () => new Promise<Response>(() => {}),
    }))
    renderPage('dep-1')
    await fillGates()
    fireEvent.click(screen.getByTestId('decommission-submit'))

    // Streaming layout appears, the form is gone.
    await waitFor(() => screen.getByTestId('decommission-page-streaming'))
    expect(screen.queryByTestId('decommission-page')).toBeNull()
    expect(screen.getByTestId('decommission-streaming-spinner')).toBeTruthy()
    expect(screen.getByTestId('decommission-log-host')).toBeTruthy()
    expect(screen.getByTestId('log-pane')).toBeTruthy()

    // Synthetic wipe events from the useDeploymentEvents mock are
    // surfaced as LogPane fallback lines.
    expect(screen.getByTestId('fallback-log-line-1')).toBeTruthy()
    expect(screen.getByTestId('fallback-log-line-2')).toBeTruthy()
    expect(screen.getByTestId('fallback-log-line-3')).toBeTruthy()
    // Founder-verbatim phrasing — every resource deletion is visible.
    expect(screen.getByText(/Deleting LB lb-omantel-cp/)).toBeTruthy()

    // SSE stream is attached during streaming (NOT disabled).
    expect(useDeploymentEventsLastOpts.current.disableStream).toBe(false)
  })

  it('flips to the COMPLETE chip + purge summary + countdown when the wipe report arrives', async () => {
    serve(wipeRoutes({ servers: [], load_balancers: [], networks: [], firewalls: [], ssh_keys: [], s3_buckets: [] }))

    renderPage('dep-1')
    await fillGates()
    fireEvent.click(screen.getByTestId('decommission-submit'))

    // Final state: COMPLETE chip + full sweep summary visible.
    await waitFor(() => screen.getByTestId('decommission-streaming-checkmark'))
    expect(screen.getByTestId('decommission-streaming-title').textContent).toContain(
      'decommissioned',
    )
    const summary = screen.getByTestId('decommission-streaming-summary').textContent ?? ''
    // Founder DoD — "0 of every kind" the report names is visible, by kind name.
    expect(summary.split('\n').slice(1, 7)).toEqual([
      '  firewalls: 0 removed',
      '  load_balancers: 0 removed',
      '  networks: 0 removed',
      '  s3_buckets: 0 removed',
      '  servers: 0 removed',
      '  ssh_keys: 0 removed',
    ])

    // Countdown row surfaces an explicit "Returning to wizard" hint so
    // operators know the auto-redirect is coming.
    expect(screen.getByTestId('decommission-countdown').textContent).toMatch(
      /Returning to wizard in \d+s/,
    )

    // Historical scrollback preserved — every wipe event is still in
    // the LogPane after the report lands.
    expect(screen.getByTestId('fallback-log-line-1')).toBeTruthy()

    // The hidden marker for backwards compatibility.
    expect(screen.getByTestId('decommission-success')).toBeTruthy()
  })
})
