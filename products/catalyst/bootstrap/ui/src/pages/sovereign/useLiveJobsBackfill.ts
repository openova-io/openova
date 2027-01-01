/**
 * useLiveJobsBackfill — bridge from the catalyst-api Jobs endpoint into
 * the wizard's reducer-derived JobsTable.
 *
 * WHY (issue #232):
 * The wizard's Jobs view is fed by `deriveJobs(reducerState, applications)`,
 * which folds the SSE event stream into the flat Job[] shape. That works
 * while the SSE channel is healthy, but two situations leave the table
 * frozen on `pending`:
 *
 *   1. helmwatch only fires on TRANSITIONS — its initial-list events are
 *      suppressed in some code paths, so a HelmRelease that's already
 *      Ready=True at watch-attach time emits no event the reducer can
 *      see.
 *   2. The SSE replay buffer carries old events that contradict the
 *      live state. When the reducer folds them in, fresh per-component
 *      installations get masked by stale `state: skipped` markers.
 *
 * Backend (#205) owns the canonical Jobs endpoint:
 *   GET /api/v1/deployments/{depId}/jobs → { jobs: Job[] }
 *
 * CTL-360: the jobs stream of the deployment
 * (GET /api/v1/deployments/{depId}/jobs/stream) pushes a hint on every
 * write of its jobs store, and the hook refetches on it (useLiveQuery);
 * while the stream is disconnected it reads every 60 s. When it returns
 * ≥1 jobs, the JobsPage merges them into the
 * reducer-derived list (dedupe by job.id; live data wins on conflict).
 * When it returns [] or the endpoint is unreachable, the reducer-derived
 * list passes through unchanged.
 *
 * Per docs/INVIOLABLE-PRINCIPLES.md #4 (never hardcode), the URL is
 * built from `API_BASE` (which itself derives from Vite's `BASE_URL`),
 * never inlined. Per #2 (never compromise), this is NOT an MVP shim —
 * it's the same React Query patterns used everywhere else in the UI.
 *
 * Returns:
 *   • liveJobs    — Job[] from the live API. Empty array when the
 *                   endpoint hasn't responded yet or returned no rows.
 *   • isLoading   — true on the first fetch only.
 *   • isError     — true on a fetch failure (4xx/5xx/network).
 *   • error       — that failure, null otherwise. The JobsPage falls back
 *                   to reducer-derived rows; where there is none to show it
 *                   says that the jobs could not be read.
 *   • lastFetched — wall-clock ms of the most recent successful fetch
 *                   (null until a fetch succeeds). Surfaced for the
 *                   "live state stream re-attached" banner.
 */

import { useLiveQuery } from '@/lib/useLiveQuery'
import { API_BASE } from '@/shared/config/urls'
import { ReadError } from '@/shared/lib/refusedRead'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import type { Job } from '@/lib/jobs.types'

/** Wire shape of GET /api/v1/deployments/{id}/jobs. */
interface JobsResponse {
  jobs?: Job[]
}

/** Hook return shape — exposed so JobsPage stays typed. */
export interface UseLiveJobsBackfillResult {
  liveJobs: Job[]
  isLoading: boolean
  isError: boolean
  error: Error | null
  lastFetched: number | null
}

/**
 * Default fetcher — exposed via parameter so tests can inject a stub
 * without monkey-patching `globalThis.fetch`.
 */
async function defaultFetchJobs(
  deploymentId: string,
  fullInventory = false,
): Promise<Job[]> {
  // Single endpoint on both surfaces (mother + chroot). The chroot
  // catalyst-api lazily seeds its per-deployment jobs.Store from the
  // live cluster on first read (see chrootSeedJobsStoreIfEmpty) so
  // the wire shape is byte-identical to the mother's. No more
  // parallel-baby /api/v1/sovereign/jobs path.
  //
  // #4731 — the Dashboard treemap passes fullInventory to read
  // ?inventory=full, which returns the COMPLETE platform inventory
  // (every HelmRelease install / Flux Kustomization / CronJob /
  // reconciler Deployment / cutover step). The Jobs page omits it and
  // keeps the #3996 finite-work list — the two never regress each other.
  const query = fullInventory ? '?inventory=full' : ''
  const res = await fetch(
    `${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}/jobs${query}`,
    {
      credentials: 'include',
      headers: { Accept: 'application/json' },
    },
  )
  if (!res.ok) {
    throw new ReadError(res.status, `Failed to fetch jobs: ${res.status}`)
  }
  const body = (await res.json()) as JobsResponse
  return Array.isArray(body.jobs) ? body.jobs : []
}

export interface UseLiveJobsBackfillOptions {
  /** Stable deployment id from the URL parameter. */
  deploymentId: string
  /**
   * No live updates: neither the jobs stream nor the fallback poll (a test
   * seam, and the callers once the deployment is in a terminal state).
   */
  disablePolling?: boolean
  /** Test seam — inject a stub fetcher. */
  fetcher?: (deploymentId: string) => Promise<Job[]>
  /**
   * If true, the hook does NOT mount its query — used when the
   * deployment has reached a terminal state and further reads are
   * wasteful. Caller passes `streamStatus !== 'completed' && streamStatus !== 'failed'`.
   */
  enabled?: boolean
  /**
   * #4731 — request the FULL platform inventory (?inventory=full) instead
   * of the default finite-work list. The Dashboard treemap sets this so a
   * converged Sovereign shows every component; the Jobs page leaves it
   * false to keep the #3996 finite view. Threaded into the query key so the
   * two consumers cache independently.
   */
  fullInventory?: boolean
}

export function useLiveJobsBackfill(
  opts: UseLiveJobsBackfillOptions,
): UseLiveJobsBackfillResult {
  const {
    deploymentId,
    disablePolling = false,
    fetcher,
    enabled = true,
    fullInventory = false,
  } = opts
  // Bind fullInventory into the default fetcher; a test-injected fetcher
  // takes precedence and owns its own URL.
  const effectiveFetcher =
    fetcher ?? ((id: string) => defaultFetchJobs(id, fullInventory))

  // The query MUST be keyed by the actual deploymentId (not a static
  // 'sovereign' constant) — otherwise on the chroot Sovereign Console,
  // where useResolvedDeploymentId resolves the id asynchronously from
  // /api/v1/sovereign/self, the first render fires the fetch with
  // deploymentId="" → /api/v1/deployments//jobs → 400 → React Query
  // caches the failure under the constant key and never refetches when
  // the real id arrives. Result: JobDetail renders "Job not found"
  // forever because liveJobs stays empty. Caught on omantel.biz
  // 2026-05-07. Fix: gate the query on `!!deploymentId` and key by
  // the resolved id.
  const isSovereignMode = DETECTED_MODE.mode === 'sovereign'
  const query = useLiveQuery<Job[]>({
    queryKey: [
      'live-jobs-backfill',
      isSovereignMode ? 'sovereign' : 'mother',
      deploymentId,
      fullInventory ? 'full' : 'finite',
    ],
    queryFn: () => effectiveFetcher(deploymentId),
    sovereignId: '',
    // Every hint but log-appended changes a row; a log line changes none.
    jobsDeploymentId: disablePolling ? undefined : deploymentId,
    jobsHint: (h) => h.kind !== 'log-appended',
    enabled: enabled && !!deploymentId,
    // Keep last data while a new fetch is in flight — avoids the
    // table flickering through an empty array between reads.
    keepPrevious: true,
    // No retry storm; the next hint reads again.
    retry: false,
  })

  const liveJobs = Array.isArray(query.data) ? query.data : []
  const lastFetched =
    query.dataUpdatedAt > 0 ? query.dataUpdatedAt : null

  return {
    liveJobs,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    lastFetched,
  }
}

/**
 * #3656 (founder #6) — a reducer-derived row's status is non-terminal AND
 * unconfirmed by the live source. The reducer folds the SSE replay buffer,
 * which can carry a stale `pending`/`running` for a job that actually
 * finished long ago; until the live /jobs fetch lands and corrects it, the
 * status is a guess, not ground truth.
 */
function isNonTerminal(status: Job['status']): boolean {
  return status === 'pending' || status === 'running'
}

/**
 * Pure helper — merges reducer-derived jobs with live-API jobs.
 * Live data wins on conflict (same job.id). Reducer-derived rows that
 * don't appear in the live list pass through — but a reducer-derived
 * non-terminal row is marked PROVISIONAL until the live source confirms
 * it (#3656), so the table never asserts a definitive "Pending"/"Running"
 * it then retracts to a terminal status.
 *
 * Stable: re-running on identical inputs produces identical output.
 * No randomness, no cached state. Exported so unit tests can lock in
 * the contract.
 */
export function mergeJobs(
  reducerJobs: readonly Job[],
  liveJobs: readonly Job[],
): Job[] {
  // Backend is authoritative once it has any data. Reducer-derived
  // jobs use catalog ids ("bp-cilium") that don't match the backend's
  // "<deploymentId>:install-cilium" canonical id, so dedup-by-id
  // produces duplicates. Reducer-derived rows are also missing the
  // appId/parentId shape the backend uses, and clicking them
  // navigates to a route the backend can't resolve (→ 404 → "Failed
  // to load log page"). Switch to backend-only the moment it returns
  // ≥1 row; reducer-derived stays as the empty-state fallback.
  //
  // #3656 (founder #6) — live rows are ground truth: they are NEVER
  // provisional (clear any stale flag defensively). Their status IS the
  // confirmed status.
  if (liveJobs.length > 0) {
    return liveJobs.map((j) => (j.provisional ? { ...j, provisional: false } : j))
  }

  // No live data yet (cold open, before the first /jobs fetch). Every
  // reducer-derived row whose status is non-terminal is UNCONFIRMED —
  // mark it provisional so the badge renders "Confirming…" rather than a
  // definitive Pending/Running that a later live fetch may flip to
  // succeeded/failed. Terminal reducer statuses (succeeded / failed) are
  // a settled outcome the operator can trust, so they pass through as-is.
  return reducerJobs.map((j) =>
    isNonTerminal(j.status) && !j.provisional ? { ...j, provisional: true } : { ...j },
  )
}
