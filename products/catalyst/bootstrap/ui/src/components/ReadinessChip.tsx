/**
 * ReadinessChip — the Convergence-Monitor top-bar readiness chip (#3925
 * surface D). Rendered in the PortalShell header on EVERY operator page.
 *
 * A single status pill that answers the operator's "is my Sovereign
 * ready, converging, degraded, or running an operation?" question at a
 * glance, backed by the deployment-status API:
 *
 *   READY                 ⇔ status=="ready" AND no in-flight operation
 *   CONVERGING            ⇔ status in the in-flight provision enum
 *   DEGRADED              ⇔ secondaryDegraded==true on a ready env
 *   OPERATION-IN-PROGRESS ⇔ operationInProgress==true (a finite cutover /
 *                           DR-switchover Job group is non-terminal —
 *                           distinct from initial provisioning)
 *
 * Precedence (ticket §2 surface-D + §5): an in-flight OPERATION wins over
 * READY/DEGRADED because a stuck cutover must never read as "still
 * provisioning" nor as a plain "ready". CONVERGING (initial provision)
 * wins over everything because the env isn't usable yet.
 *
 * Click → Dashboard (the wizard/treemap surface). When an operation is in
 * progress the chip also renders a thin banner under the header with a
 * "view progress" link to the Dashboard, so the operator is unmistakably
 * told an operation is running (DECISION: banner + toggle, never an
 * auto-flip-back — founder-agreed).
 *
 * Self-contained data: the chip reads GET /api/v1/deployments/{id}
 * (independent of the SSE machinery in useDeploymentEvents, which closes
 * once status flips ready) and reads it again on a hint of a job that
 * changed and on a HelmRelease event (and once more after the server's
 * 30-second census window), so it stays fresh THROUGH a post-ready
 * cutover without a clock (CTL-376, src/lib/liveCloud.ts reduceReadiness,
 * censusFollowUpMs and isReadinessHint). While the deployment provisions
 * the hook reads it every 60 seconds as well. Per
 * docs/INVIOLABLE-PRINCIPLES.md #4 the URL is built from API_BASE, never
 * inlined.
 */

import { useEffect, useRef } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { API_BASE } from '@/shared/config/urls'
import { useLiveQuery, type K8sStreamEvent } from '@/lib/useLiveQuery'
import { READINESS_KINDS, censusFollowUpMs, isReadinessHint, reduceReadiness } from '@/lib/liveCloud'

/** The four chip states, in render-precedence order (see deriveChipState). */
export type ChipState = 'converging' | 'operation' | 'degraded' | 'ready'

/** In-flight provision statuses — mirror of useDeploymentEvents.ts
 *  IN_FLIGHT_STATUSES + api/internal/handler/deployments.go isInFlightStatus(). */
const IN_FLIGHT_STATUSES: ReadonlySet<string> = new Set([
  'pending',
  'provisioning',
  'tofu-applying',
  'flux-bootstrapping',
  'phase1-watching',
])

/** Minimal projection of GET /deployments/{id} the chip consumes. */
export interface ReadinessSnapshot {
  status?: string
  secondaryDegraded?: boolean
  operationInProgress?: boolean
  /** Where the server took the census of secondaryDegraded from (live-watchers, live-list, phase1-snapshot). */
  regionCensusSource?: string
}

/**
 * deriveChipState resolves the single chip state from the deployment
 * status projection. Precedence (highest first):
 *   1. CONVERGING  — the initial provision is still running; the env is
 *      not usable yet, so this dominates everything.
 *   2. OPERATION   — a finite cutover/DR operation is in flight on an
 *      already-provisioned env; must read distinctly from both READY and
 *      "still provisioning".
 *   3. DEGRADED    — a secondary region lags on a ready env.
 *   4. READY       — converged, idle, no operation.
 */
export function deriveChipState(snap: ReadinessSnapshot | null | undefined): ChipState {
  const status = (snap?.status ?? '').trim().toLowerCase()
  if (IN_FLIGHT_STATUSES.has(status)) return 'converging'
  if (snap?.operationInProgress === true) return 'operation'
  if (snap?.secondaryDegraded === true) return 'degraded'
  if (status === 'ready') return 'ready'
  // Unknown / failed / partial — treat a non-ready, non-in-flight status
  // as converging so the chip never falsely claims READY. (A terminal
  // `failed` env still wants attention, not a green chip.)
  if (status === 'failed' || status === 'partial-failure') return 'degraded'
  return 'converging'
}

interface ChipTone {
  label: string
  dot: string
  bg: string
  border: string
  fg: string
  pulse: boolean
}

const CHIP_TONE: Record<ChipState, ChipTone> = {
  ready: {
    label: 'Ready',
    dot: '#4ADE80',
    bg: 'rgba(74,222,128,0.10)',
    border: 'rgba(74,222,128,0.35)',
    fg: '#4ADE80',
    pulse: false,
  },
  converging: {
    label: 'Converging',
    dot: 'var(--color-info)',
    bg: 'color-mix(in srgb, var(--color-info) 10%, transparent)',
    border: 'color-mix(in srgb, var(--color-info) 35%, transparent)',
    fg: 'var(--color-info)',
    pulse: true,
  },
  degraded: {
    label: 'Degraded',
    dot: '#FBBF24',
    bg: 'rgba(251,191,36,0.10)',
    border: 'rgba(251,191,36,0.35)',
    fg: '#FBBF24',
    pulse: false,
  },
  operation: {
    label: 'Operation in progress',
    dot: '#818CF8',
    bg: 'rgba(129,140,248,0.10)',
    border: 'rgba(129,140,248,0.35)',
    fg: '#818CF8',
    pulse: true,
  },
}

export interface ReadinessChipProps {
  /** Resolved deployment id — drives both the read and the Dashboard link. */
  deploymentId: string
  /** Test seam — synthetic snapshot bypassing the live read. */
  snapshotOverride?: ReadinessSnapshot | null
  /** Test seam — disable the network read (jsdom). */
  disablePoll?: boolean
}

/**
 * useReadinessSnapshot reads GET /deployments/{id} and returns the
 * status projection the chip reads. Kept tiny + independent of
 * useDeploymentEvents so the chip stays live after the SSE stream closes.
 */
function useReadinessSnapshot(
  deploymentId: string,
  enabled: boolean,
): ReadinessSnapshot | null {
  const queryKey = ['readiness-chip', deploymentId]
  const qc = useQueryClient()
  // The state stream is opened once the chip holds an answer of a
  // deployment that is not provisioning. While it provisions (or before the
  // first answer, or after a refused read) the status decides the chip and
  // no event announces the end of Phase 1: no state stream, so the hook
  // reads it every 60 seconds besides on the jobs hints.
  const held = qc.getQueryData<ReadinessSnapshot | null>(queryKey)
  const streamed = held != null && !IN_FLIGHT_STATUSES.has((held.status ?? '').trim().toLowerCase())
  // A read that a HelmRelease event started may be answered with a census
  // the server held from before the event (liveCloud.ts censusFollowUpMs):
  // its answer reads once more after the server's census window, and the
  // read of a newer event moves that read later.
  const eventRead = useRef(false)
  const followUp = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const reduce = (current: ReadinessSnapshot | null | undefined, ev: K8sStreamEvent) => {
    const next = reduceReadiness(current, ev)
    if (next === undefined) eventRead.current = true
    return next
  }
  const q = useLiveQuery<ReadinessSnapshot | null>({
    queryKey,
    queryFn: async () => {
      const res = await fetch(
        `${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}`,
        { headers: { Accept: 'application/json' }, credentials: 'include' },
      )
      if (!res.ok) return null
      return (await res.json()) as ReadinessSnapshot
    },
    enabled: enabled && !!deploymentId,
    sovereignId: streamed ? deploymentId : '',
    kinds: READINESS_KINDS,
    reduce,
    jobsDeploymentId: deploymentId,
    jobsHint: isReadinessHint,
    keepPrevious: true,
  })
  const { isFetching, dataUpdatedAt, errorUpdatedAt, data } = q
  useEffect(() => {
    if (isFetching || !eventRead.current) return
    eventRead.current = false
    clearTimeout(followUp.current)
    const ms = censusFollowUpMs(data)
    followUp.current =
      ms > 0 ? setTimeout(() => void qc.invalidateQueries({ queryKey: ['readiness-chip', deploymentId], exact: true }), ms) : undefined
  }, [isFetching, dataUpdatedAt, errorUpdatedAt, data, qc, deploymentId])
  useEffect(() => () => clearTimeout(followUp.current), [])
  return q.data ?? null
}

export function ReadinessChip({
  deploymentId,
  snapshotOverride,
  disablePoll = false,
}: ReadinessChipProps) {
  const polled = useReadinessSnapshot(deploymentId, !disablePoll && snapshotOverride === undefined)
  const snapshot = snapshotOverride !== undefined ? snapshotOverride : polled
  const state = deriveChipState(snapshot)
  const tone = CHIP_TONE[state]

  // The Dashboard link target differs by surface: on the mothership the
  // wizard tracks /provision/$id/dashboard; on the chroot Sovereign
  // Console the clean /dashboard route renders the same component. We
  // always link to `/dashboard` — TanStack resolves it against the active
  // basepath, and the chroot redirect map handles the prefix — mirroring
  // StatusStrip's breadcrumb which links to `/dashboard` too.
  return (
    <Link
      to={'/dashboard' as never}
      data-testid="readiness-chip"
      data-state={state}
      className="inline-flex items-center gap-2 rounded-full border px-3 py-1 text-xs font-bold uppercase tracking-wide no-underline transition-colors"
      style={{ background: tone.bg, borderColor: tone.border, color: tone.fg }}
      title={`Sovereign status: ${tone.label}`}
      aria-label={`Sovereign status: ${tone.label}. Open the Dashboard.`}
    >
      <span
        data-testid="readiness-chip-dot"
        className={tone.pulse ? 'readiness-chip-dot-pulse' : undefined}
        style={{
          width: 7,
          height: 7,
          borderRadius: '50%',
          flexShrink: 0,
          background: tone.dot,
        }}
        aria-hidden
      />
      <span data-testid="readiness-chip-label">{tone.label}</span>
      <style>{READINESS_CHIP_CSS}</style>
    </Link>
  )
}

/**
 * OperationBanner — the thin under-header banner shown ONLY while an
 * operation is in progress (#3925 surface D, DECISION: banner + toggle,
 * not auto-flip-back). Carries a "view progress" link to the Dashboard.
 * Renders null in every other state so the header band stays clean.
 */
export function OperationBanner({
  deploymentId,
  snapshotOverride,
  disablePoll = false,
}: ReadinessChipProps) {
  const polled = useReadinessSnapshot(deploymentId, !disablePoll && snapshotOverride === undefined)
  const snapshot = snapshotOverride !== undefined ? snapshotOverride : polled
  const state = deriveChipState(snapshot)
  if (state !== 'operation') return null
  return (
    <div
      data-testid="operation-banner"
      role="status"
      className="flex items-center gap-3 border-b border-[color:rgba(129,140,248,0.30)] bg-[color:rgba(129,140,248,0.08)] px-4 py-2 text-xs text-[var(--color-text)]"
    >
      <span
        className="readiness-chip-dot-pulse"
        style={{ width: 7, height: 7, borderRadius: '50%', background: '#818CF8', flexShrink: 0 }}
        aria-hidden
      />
      <span className="font-medium">
        An operation is in progress — the Sovereign is running a finite
        cutover / switchover. Convergence is unaffected.
      </span>
      <Link
        to={'/dashboard' as never}
        data-testid="operation-banner-link"
        className="ml-auto rounded-md border border-[color:rgba(129,140,248,0.40)] px-2 py-0.5 font-semibold text-[#818CF8] no-underline hover:bg-[color:rgba(129,140,248,0.15)]"
      >
        View progress →
      </Link>
      <style>{READINESS_CHIP_CSS}</style>
    </div>
  )
}

const READINESS_CHIP_CSS = `
.readiness-chip-dot-pulse {
  animation: readiness-chip-pulse 2s ease-in-out infinite;
}
@keyframes readiness-chip-pulse {
  0%, 100% { opacity: 1; transform: scale(1); }
  50%      { opacity: 0.4; transform: scale(0.65); }
}
`
