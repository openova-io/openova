/**
 * ReleaseHoldPanel: the hold before the parent lets go (ADR-0061). The
 * Sovereign stands complete and the engine rests until a recorded hour, so the
 * panel says so and offers no act: nothing ends the hold earlier.
 */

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
  return (
    /* The region stays in the page, so that a screen reader hears a new hold. */
    <div role="status" data-testid="cutover-release-hold-status">
      {hold ? (
        <div
          data-testid="cutover-release-hold"
          className="mb-3 rounded-md border border-[oklch(60%_0.18_140)] bg-[var(--color-bg)] p-3 text-xs text-[var(--color-text)]"
        >
          <h4 className="text-sm font-semibold text-[var(--color-text-strong)]">This Sovereign stands complete</h4>
          <p className="mt-1">
            Its parent lets go on <time dateTime={hold.until}>{whenOf(hold.until)}</time>. Until then the parent keeps
            its access, as the request that created this Sovereign asked. The cutover then goes on by itself; you do
            not need to do anything.
          </p>
        </div>
      ) : null}
    </div>
  )
}
