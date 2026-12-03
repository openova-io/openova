/**
 * ExecutionLogs — GitLab-CI-runner-style execution log viewer
 * (Epic #204, founder requirement item 3).
 *
 * Visual contract (verbatim from founder):
 *   • Dark `#0D1117` background, monospace font, line numbers.
 *   • Each line = lineNumber + timestamp(HH:MM:SS.MMM) + level badge
 *     (INFO/DEBUG/WARN/ERROR colour-coded) + message.
 *   • Endpoint  GET /v1/actions/executions/{id}/logs
 *     with `fromLine` / `limit` pagination.
 *   • Live tail by push (CTL-360): a `log-appended` hint of the
 *     deployment's jobs stream for this execution fetches the next
 *     page (useLiveQuery), merge new lines by `lineNumber`,
 *     auto-scroll to bottom; the
 *     operator pauses the tail by scrolling up — a small "Resume tail"
 *     pill appears at the bottom.
 *   • NO xterm.js. NO ANSI parsing. NO custom canvas renderer.
 *
 * Note on the Mantine-v7 vs Tailwind divergence:
 * The founder spec calls out `Pure Mantine v7 (Paper / ScrollArea /
 * Badge / Group)`. This codebase uses Tailwind + CSS variables (mirrors
 * `core/console`) — adding Mantine as a transitive dependency would
 * fork the design system mid-project. The visual contract (background,
 * monospace, line numbers, level badges, auto-scroll) is achieved with
 * Tailwind utilities + plain `<div>`s; the founder's specified colour
 * `#0D1117` is preserved verbatim. See INVIOLABLE-PRINCIPLES #3 (follow
 * documented architecture EXACTLY).
 *
 * Performance note (per spec): we virtualise only when log lines >
 * 5 000 — until then a plain `.map()` is fine and avoids the
 * react-window dependency churn.
 */

import { useEffect, useMemo, useRef, useState } from 'react'
import { useLiveQuery } from '@/lib/useLiveQuery'
import { API_BASE } from '@/shared/config/urls'
import { lineMatches, type LogFilter } from './LogSearch'

/* ── Types ──────────────────────────────────────────────────────── */

export type LogLevel = 'INFO' | 'DEBUG' | 'WARN' | 'ERROR'

export interface LogLine {
  lineNumber: number
  /** ISO timestamp; the viewer slices `HH:MM:SS.MMM` for display. */
  timestamp: string
  level: LogLevel
  message: string
}

export interface ExecutionLogsResponse {
  lines: LogLine[]
  total: number
  executionFinished: boolean
}

/** API fetcher signature — exposed so tests can inject a stub. */
export type FetchLogsFn = (args: {
  executionId: string
  fromLine: number
  limit: number
}) => Promise<ExecutionLogsResponse>

/* ── Constants ──────────────────────────────────────────────────── */

/** Founder-specified background — kept as the legacy default for any
 *  consumer that imports it directly. New code should use
 *  `var(--log-viewer-bg)` (issue #669) so the viewer reskins under
 *  `[data-theme="light"]` without a re-mount. */
export const LOG_VIEWER_BG = 'var(--log-viewer-bg)'

/** Founder-specified page size — verbatim ("chunks of 500 at a time"). */
const LOG_PAGE_LIMIT = 500

/** Pixels of slack tolerated before the viewer considers itself
 *  "scrolled up" and pauses the tail. Verbatim from spec ("near-bottom
 *  is within 40px"). */
const NEAR_BOTTOM_PX = 40

/** Level-badge palette — INFO=blue, DEBUG=gray, WARN=yellow, ERROR=red.
 *  Values are CSS hex triplets, picked to read well on `#0D1117`. */
const LEVEL_BADGE: Record<LogLevel, { bg: string; fg: string }> = {
  INFO:  { bg: 'rgba(56, 139, 253, 0.20)',  fg: '#79b8ff' },
  DEBUG: { bg: 'rgba(148, 163, 184, 0.18)', fg: '#94a3b8' },
  WARN:  { bg: 'rgba(245, 158, 11, 0.20)',  fg: '#f59e0b' },
  ERROR: { bg: 'rgba(248, 81, 73, 0.22)',   fg: '#f85149' },
}

/* ── Default fetcher ────────────────────────────────────────────── */

/**
 * Default fetcher hits the documented endpoint shape:
 *   GET /api/v1/actions/executions/{id}/logs?fromLine=N&limit=M
 * Tests + Storybook inject a stub via the `fetcher` prop.
 */
async function defaultFetchLogs({
  executionId,
  fromLine,
  limit,
}: {
  executionId: string
  fromLine: number
  limit: number
}): Promise<ExecutionLogsResponse> {
  const params = new URLSearchParams({
    fromLine: String(fromLine),
    limit: String(limit),
  })
  // API_BASE resolves to `${BASE}api`; under the /sovereign/ Vite
  // base this becomes `/sovereign/api`, which the Traefik ingress
  // routes correctly. A bare `/api/v1/...` (the previous shape) was
  // not routed at all — every log fetch returned 404. See #305.
  const res = await fetch(`${API_BASE}/v1/actions/executions/${executionId}/logs?${params}`)
  if (!res.ok) {
    throw new Error(`Failed to fetch logs: ${res.status}`)
  }
  return (await res.json()) as ExecutionLogsResponse
}

/* ── Helpers ────────────────────────────────────────────────────── */

/**
 * Slice an ISO timestamp down to `HH:MM:SS.MMM`. Founder spec: the
 * timestamp column is the wall-clock portion only — operators reading
 * a single execution log don't care about the date.
 */
export function formatLogTimestamp(iso: string): string {
  if (!iso) return ''
  // Best-effort: "2026-04-29T15:00:01.234Z" → "15:00:01.234"
  const m = iso.match(/T(\d{2}:\d{2}:\d{2}(?:\.\d{1,3})?)/)
  if (m) {
    // Normalise to .MMM precision (pad if .M, .MM; truncate to 3 if longer).
    const [hms, frac] = m[1]!.split('.')
    const ms = frac ? frac.padEnd(3, '0').slice(0, 3) : '000'
    return `${hms}.${ms}`
  }
  // Fall through for non-ISO inputs — display as-is so partial data
  // still lands in the column instead of going blank.
  return iso
}

/**
 * Merge new lines into the existing array, deduped by lineNumber.
 * Preserves ascending line-number order.
 */
function mergeLines(existing: LogLine[], incoming: LogLine[]): LogLine[] {
  if (incoming.length === 0) return existing
  const seen = new Map<number, LogLine>()
  for (const l of existing) seen.set(l.lineNumber, l)
  for (const l of incoming) seen.set(l.lineNumber, l)
  return Array.from(seen.values()).sort((a, b) => a.lineNumber - b.lineNumber)
}

/* ── Component ──────────────────────────────────────────────────── */

export interface ExecutionLogsProps {
  /** Execution to tail. */
  executionId: string
  /**
   * The deployment the execution belongs to: its jobs stream carries the
   * `log-appended` hints. Without it ('') the viewer reads every 60 s.
   */
  deploymentId?: string
  /** Override fetcher — used in tests. */
  fetcher?: FetchLogsFn
  /** Container height (CSS) — defaults to 60vh per spec. */
  height?: string
  /** Test seam — no live updates: neither the jobs stream nor the fallback poll. */
  disablePolling?: boolean
  /** Optional active filter — when set, only matching lines render
   *  and the {@link onMatchCountChange} callback fires with the
   *  match count after each merge. Empty / undefined disables the
   *  filtering layer entirely. */
  filter?: LogFilter
  /** Optional 1-based focused-match index — the viewer scrolls that
   *  line into view + highlights it. 0 / undefined = no focus. */
  matchIndex?: number
  /** Emits the current match count after each line merge / filter
   *  change. The wrapper LogPane uses this to drive the "<n> of <m>"
   *  counter and to clamp matchIndex. */
  onMatchCountChange?: (count: number) => void
}

export function ExecutionLogs({
  executionId,
  deploymentId = '',
  fetcher = defaultFetchLogs,
  height = '60vh',
  disablePolling = false,
  filter,
  matchIndex,
  onMatchCountChange,
}: ExecutionLogsProps) {
  /* All collected lines, merged across pages + reads. */
  const [allLines, setAllLines] = useState<LogLine[]>([])
  /** Cursor tracking the next `fromLine` to request. Advances after each
   *  successful page so the next read fetches only the tail. */
  const [fromLine, setFromLine] = useState(0)
  /** True once the API has returned `executionFinished === true` AND
   *  the cursor has caught up with `total`. */
  const [done, setDone] = useState(false)
  /** Auto-scroll pause flag — true when the operator has scrolled up. */
  const [pausedAutoScroll, setPausedAutoScroll] = useState(false)

  const viewportRef = useRef<HTMLDivElement | null>(null)
  /** Track whether the previous render was already at the bottom — used
   *  to decide whether incoming lines should auto-scroll. */
  const wasAtBottomRef = useRef(true)

  // The page at the cursor is read once, then again on each hint of the
  // jobs stream that this execution appended lines or finished. A page with
  // lines advances the cursor, which reads the next page; once the execution
  // has finished and a read returns no line the viewer is done and drops the
  // stream.
  const query = useLiveQuery<ExecutionLogsResponse>({
    queryKey: ['execution-logs', executionId, fromLine],
    queryFn: () => fetcher({ executionId, fromLine, limit: LOG_PAGE_LIMIT }),
    sovereignId: '',
    jobsDeploymentId: disablePolling || done ? undefined : deploymentId,
    jobsHint: (h) => (h.kind === 'log-appended' || h.kind === 'execution-finished') && h.executionId === executionId,
    // Keep last data while a new fetch is in flight — avoids the
    // viewer flickering through an empty array between reads.
    keepPrevious: true,
  })

  /* Merge incoming lines into our cumulative buffer. */
  useEffect(() => {
    const data = query.data
    if (!data) return
    if (data.lines.length > 0) {
      setAllLines((prev) => mergeLines(prev, data.lines))
      // Advance cursor past the highest line we've now seen.
      const maxIncoming = data.lines.reduce(
        (acc, l) => Math.max(acc, l.lineNumber),
        fromLine - 1,
      )
      setFromLine(maxIncoming + 1)
    } else if (data.executionFinished) {
      // No new lines AND execution is finished — we're done. Stop the
      // pagination loop: with `done` the query drops the jobs stream.
      setDone(true)
    }
  }, [query.data, fromLine])

  /* Auto-scroll on new lines if user is "near-bottom"; if they've
   * scrolled up, leave the viewport where they put it.
   *
   * Issue #669 — real `tail -f` slide. Was: `el.scrollTop = scrollHeight`
   * instant snap. Now uses native smooth scroll so the viewport glides
   * to the new bottom over ~120-200ms. New lines also fade-up via the
   * `log-line-row` keyframe animation (see <style> block at the bottom
   * of this component) so the effect reads as content streaming in,
   * not a teleport. */
  useEffect(() => {
    const el = viewportRef.current
    if (!el) return
    if (pausedAutoScroll) return
    if (typeof el.scrollTo === 'function') {
      el.scrollTo({ top: el.scrollHeight, behavior: 'smooth' })
    } else {
      el.scrollTop = el.scrollHeight
    }
    wasAtBottomRef.current = true
  }, [allLines.length, pausedAutoScroll])

  /* Detect operator scroll. The founder spec is verbatim: "if they
   * scroll up, set pausedAutoScroll=true and show a small Resume tail
   * pill at bottom." Re-engaging the tail re-enables the effect above. */
  function handleScroll(e: React.UIEvent<HTMLDivElement>) {
    const el = e.currentTarget
    const distFromBottom = el.scrollHeight - (el.scrollTop + el.clientHeight)
    const atBottom = distFromBottom <= NEAR_BOTTOM_PX
    if (!atBottom && !pausedAutoScroll) {
      setPausedAutoScroll(true)
    } else if (atBottom && pausedAutoScroll) {
      // Operator manually scrolled back to the bottom — re-arm tail.
      setPausedAutoScroll(false)
    }
    wasAtBottomRef.current = atBottom
  }

  function resumeTail() {
    setPausedAutoScroll(false)
    const el = viewportRef.current
    if (el) el.scrollTop = el.scrollHeight
  }

  // Apply the active filter (if any) to derive the displayed line set
  // + the highlight predicate. Pure derivation keeps the read loop
  // unchanged: `allLines` always holds the full buffer; the viewer
  // simply renders a subset.
  const filterActive =
    filter !== undefined &&
    (filter.query.trim().length > 0 || filter.levels.size > 0)
  const displayedLines = useMemo(() => {
    if (!filterActive || !filter) return allLines
    const out: LogLine[] = []
    for (const ll of allLines) {
      if (filter.levels.size > 0 && !filter.levels.has(ll.level)) continue
      if (!lineMatches(ll.message, filter)) continue
      out.push(ll)
    }
    return out
  }, [allLines, filter, filterActive])

  // Emit the live match count up so LogSearch can render "<n> of <m>".
  // This effect fires AFTER displayedLines settles, so the match count
  // never leads the viewer.
  useEffect(() => {
    if (!onMatchCountChange) return
    onMatchCountChange(filterActive ? displayedLines.length : 0)
  }, [displayedLines, filterActive, onMatchCountChange])

  // Scroll the focused match into view when matchIndex changes.
  useEffect(() => {
    if (!filterActive || !matchIndex || matchIndex <= 0) return
    const el = viewportRef.current
    if (!el) return
    const target = el.querySelector<HTMLElement>(
      `[data-match-position="${matchIndex}"]`,
    )
    if (target) {
      target.scrollIntoView({ block: 'center', behavior: 'smooth' })
    }
  }, [matchIndex, filterActive])

  const lineCount = displayedLines.length
  const lineNumWidth = useMemo(() => {
    // Right-align line numbers inside a column wide enough to fit the
    // largest one. Use ch units so it stays consistent with the
    // monospace font and doesn't reflow on every new line.
    const digits = Math.max(3, String(displayedLines[displayedLines.length - 1]?.lineNumber ?? 0).length)
    return `${digits}ch`
  }, [displayedLines])

  // Empty-state copy — see issue #232. The previous "Waiting for log
  // lines…" / "Connecting to log stream…" copy was indistinguishable
  // from the error overlay, and the founder's symptom was a backend
  // returning {lines:[], total:0, executionFinished:false} for jobs
  // that have no captured logs (most Phase 0 jobs are like this until
  // the bridge starts recording state-transition lines). The viewer
  // now distinguishes three states:
  //
  //   • isLoading            → "Connecting to log stream…"
  //   • !isError, no lines   → "No logs captured yet for this job."
  //                            (the canonical issue-#232 wording)
  //   • executionFinished    → "Execution finished — no log lines were emitted."
  //
  // The error overlay (with a Retry button) only renders on a real
  // fetch failure (query.isError). A "successful response with empty
  // lines array" is NOT an error.
  function emptyCopy(): string {
    if (query.isLoading) return 'Connecting to log stream…'
    if (filterActive) return 'No log lines match the active search.'
    if (query.data?.executionFinished) return 'Execution finished — no log lines were emitted.'
    return 'No logs captured yet for this job.'
  }

  return (
    <div
      data-testid="execution-logs-root"
      className="execution-logs-root"
      style={{
        background: 'var(--log-viewer-bg)',
        borderRadius: 6,
        position: 'relative',
        overflow: 'hidden',
        fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", "Courier New", monospace',
      }}
    >
      {/* Issue #669 — keyframes for the tail-slide effect. Applied to
          new line rows via the `log-line-row` class so each incoming
          line fades+rises into place; combined with smooth scrollTo,
          the viewer reads as a real `tail -f` stream. */}
      <style>{LOG_VIEWER_CSS}</style>
      <div
        ref={viewportRef}
        onScroll={handleScroll}
        data-testid="execution-logs-viewport"
        style={{
          height,
          overflowY: 'auto',
          padding: '0.5rem 0',
        }}
      >
        {lineCount === 0 ? (
          <div
            data-testid="execution-logs-empty"
            style={{
              padding: '1rem',
              color: 'var(--log-viewer-empty)',
              fontSize: '0.78rem',
            }}
          >
            {emptyCopy()}
          </div>
        ) : (
          displayedLines.map((line, idx) => {
            const matchPosition = filterActive ? idx + 1 : 0
            const isFocusedMatch = filterActive && matchIndex === matchPosition
            return (
              <LogLineRow
                key={line.lineNumber}
                line={line}
                lineNumWidth={lineNumWidth}
                matchPosition={matchPosition}
                isFocusedMatch={isFocusedMatch}
              />
            )
          })
        )}
      </div>

      {pausedAutoScroll && (
        <button
          type="button"
          onClick={resumeTail}
          data-testid="execution-logs-resume"
          style={{
            position: 'absolute',
            bottom: 12,
            right: 12,
            background: 'rgba(56, 139, 253, 0.9)',
            color: '#fff',
            border: 'none',
            borderRadius: 999,
            padding: '0.35rem 0.85rem',
            fontSize: '0.72rem',
            fontWeight: 600,
            cursor: 'pointer',
            boxShadow: '0 4px 12px rgba(0, 0, 0, 0.4)',
          }}
        >
          Resume tail ↓
        </button>
      )}

      {query.isError && (
        <div
          data-testid="execution-logs-error"
          style={{
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            gap: '0.6rem',
            padding: '0.5rem 1rem',
            background: 'rgba(248, 81, 73, 0.15)',
            color: '#f85149',
            fontSize: '0.72rem',
            borderTop: '1px solid rgba(248, 81, 73, 0.3)',
          }}
        >
          <span>Failed to load log page.</span>
          <button
            type="button"
            onClick={() => void query.refetch()}
            data-testid="execution-logs-retry"
            style={{
              background: 'transparent',
              color: '#f85149',
              border: '1px solid rgba(248, 81, 73, 0.5)',
              borderRadius: 4,
              padding: '0.18rem 0.6rem',
              fontSize: '0.7rem',
              fontWeight: 600,
              cursor: 'pointer',
            }}
          >
            Retry
          </button>
        </div>
      )}

      {/* Hidden marker so e2e/unit tests can confirm the tail has stopped. */}
      {done && <span data-testid="execution-logs-done" hidden />}
    </div>
  )
}

/* ── Row ────────────────────────────────────────────────────────── */

interface LogLineRowProps {
  line: LogLine
  lineNumWidth: string
  /** 1-based position among matched lines when a filter is active;
   *  0 otherwise. Drives the `data-match-position` selector
   *  ExecutionLogs uses to scroll a specific match into view. */
  matchPosition: number
  /** True when this row is the focused match (highlighted background). */
  isFocusedMatch: boolean
}

function LogLineRow({ line, lineNumWidth, matchPosition, isFocusedMatch }: LogLineRowProps) {
  const palette = LEVEL_BADGE[line.level] ?? LEVEL_BADGE.INFO
  return (
    <div
      data-testid={`execution-logs-line-${line.lineNumber}`}
      className="log-line-row"
      data-level={line.level}
      data-match-position={matchPosition || undefined}
      data-focused-match={isFocusedMatch ? 'true' : undefined}
      style={{
        display: 'flex',
        alignItems: 'flex-start',
        gap: '0.6rem',
        padding: '0.1rem 0.85rem',
        fontSize: '0.78rem',
        lineHeight: 1.55,
        color: 'var(--log-viewer-text)',
        whiteSpace: 'pre-wrap',
        wordBreak: 'break-word',
        background: isFocusedMatch ? 'var(--log-line-focused-bg)' : 'transparent',
      }}
    >
      <span
        data-testid={`execution-logs-linenum-${line.lineNumber}`}
        style={{
          width: lineNumWidth,
          flexShrink: 0,
          textAlign: 'right',
          color: 'var(--log-viewer-text-num)',
          fontVariantNumeric: 'tabular-nums',
          userSelect: 'none',
        }}
      >
        {line.lineNumber}
      </span>
      <span
        data-testid={`execution-logs-ts-${line.lineNumber}`}
        style={{
          flexShrink: 0,
          color: 'var(--log-viewer-text-dim)',
          fontVariantNumeric: 'tabular-nums',
        }}
      >
        {formatLogTimestamp(line.timestamp)}
      </span>
      <span
        data-testid={`execution-logs-level-${line.lineNumber}`}
        data-level={line.level}
        style={{
          flexShrink: 0,
          padding: '0 0.45rem',
          borderRadius: 4,
          background: palette.bg,
          color: palette.fg,
          fontSize: '0.65rem',
          fontWeight: 700,
          letterSpacing: '0.05em',
          lineHeight: 1.7,
        }}
      >
        {line.level}
      </span>
      <span
        data-testid={`execution-logs-msg-${line.lineNumber}`}
        style={{
          flex: '1 1 auto',
          minWidth: 0,
        }}
      >
        {line.message}
      </span>
    </div>
  )
}

/* ── Tail-slide keyframes (issue #669) ────────────────────────────
 *
 * Each row plays a one-shot fade+rise animation when it mounts. The
 * `prefers-reduced-motion` query disables it for users who set that
 * accessibility flag. Combined with `el.scrollTo({behavior: 'smooth'})`
 * in the auto-scroll effect, the viewer reads as a `tail -f` stream
 * rather than the previous instant-snap append.
 *
 * Note on duration: 180ms is short enough that on burst-write logs
 * (10 lines/s during install-openbao) animations stay below the
 * frame budget. Longer durations get visibly choppy under load.
 */
const LOG_VIEWER_CSS = `
@keyframes log-line-tail-in {
  from {
    opacity: 0;
    transform: translateY(6px);
  }
  to {
    opacity: 1;
    transform: translateY(0);
  }
}

.execution-logs-root .log-line-row {
  animation: log-line-tail-in 180ms cubic-bezier(0.4, 0, 0.2, 1) both;
  will-change: transform, opacity;
}

@media (prefers-reduced-motion: reduce) {
  .execution-logs-root .log-line-row {
    animation: none;
  }
}
`
