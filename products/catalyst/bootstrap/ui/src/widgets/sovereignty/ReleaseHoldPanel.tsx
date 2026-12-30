/**
 * ReleaseHoldPanel: the hold before the parent lets go (ADR-0061). The
 * Sovereign stands complete and the engine rests until a recorded hour, so the
 * panel says so and offers no act: nothing ends the hold earlier.
 */

import { useEffect, useState } from 'react'

import { releaseHoldStands, type CutoverStatus } from '@/shared/types/cutover'

/** Date and hour in the time zone of the person who looks, with the zone's name. */
function whenOf(iso: string): string {
  const t = Date.parse(iso)
  if (Number.isNaN(t)) return iso
  return new Date(t).toLocaleString(undefined, {
    weekday: 'long',
    day: 'numeric',
    month: 'long',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    timeZoneName: 'short',
  })
}

export function ReleaseHoldPanel({ status }: { status: CutoverStatus }) {
  const hold = releaseHoldStands(status) ? status.releaseHold : undefined
  const until = hold?.until
  // The hour passes while the page stands open and the status stays the same:
  // one timer for that hour, and a look at the clock when the page is shown
  // again, because a sleeping machine stops its timers.
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const end = until === undefined ? NaN : Date.parse(until)
    if (Number.isNaN(end)) return
    const look = () => setNow(Date.now())
    const timer = setTimeout(look, Math.max(0, end - Date.now()) + 1_000)
    document.addEventListener('visibilitychange', look)
    return () => {
      clearTimeout(timer)
      document.removeEventListener('visibilitychange', look)
    }
  }, [until])
  const due = until !== undefined && Date.parse(until) <= now
  return (
    /* The region stays in the page, so that a screen reader hears a new hold. */
    <div role="status" data-testid="cutover-release-hold-status">
      {hold ? (
        <div
          data-testid="cutover-release-hold"
          className="mb-3 rounded-md border border-[oklch(60%_0.18_140)] bg-[var(--color-bg)] p-3 text-xs text-[var(--color-text)]"
        >
          <h4 className="text-sm font-semibold text-[var(--color-text-strong)]">This Sovereign stands complete</h4>
          {due ? (
            <p className="mt-1">
              Its parent was to let go on <time dateTime={hold.until}>{whenOf(hold.until)}</time>. The release is due and
              has not begun: the parent still has its access. The engine starts it by itself within a few minutes. If this
              text stays longer, the engine does not run.
            </p>
          ) : (
            <p className="mt-1">
              Its parent lets go on <time dateTime={hold.until}>{whenOf(hold.until)}</time>. Until then the parent keeps
              its access, as the request that created this Sovereign asked. The cutover then goes on by itself; you do
              not need to do anything.
            </p>
          )}
        </div>
      ) : null}
    </div>
  )
}
