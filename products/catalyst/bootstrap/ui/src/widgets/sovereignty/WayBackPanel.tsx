/**
 * WayBackPanel — the owner's one action that takes a running cutover back:
 * every region follows its parent again. The API decides whether that is
 * still possible and says why when it is not; the panel is gone once the
 * release from the parent has begun. A way back that did not succeed says why
 * and offers both directions: try it again, or go on with the cutover.
 */

import { useState } from 'react'
import { Button } from '@/shared/ui/button'
import { API_BASE } from '@/shared/config/urls'
import type { CutoverStatus } from '@/shared/types/cutover'

/** The step from which on there is no way back. */
const RELEASE_STEP = 'parent-release'

/** Asks for the way back; answers null, or the reason of a refusal. */
async function askWayBack(): Promise<string | null> {
  try {
    const resp = await fetch(`${API_BASE}/v1/sovereign/cutover/way-back`, {
      method: 'POST',
      headers: { Accept: 'application/json' },
    })
    if (resp.ok) return null
    const body = (await resp.json().catch(() => null)) as { detail?: unknown } | null
    return typeof body?.detail === 'string' && body.detail !== ''
      ? body.detail
      : `The cutover is not taken back (HTTP ${resp.status}).`
  } catch {
    return 'The platform did not answer. Check your connection and try again.'
  }
}

interface WayBackPanelProps {
  status: CutoverStatus
  /** Starts the cutover again, which withdraws a way back that did not succeed. */
  onForward?: () => void
  forwarding?: boolean
  forwardError?: string | null
}

export function WayBackPanel({ status, onForward, forwarding, forwardError }: WayBackPanelProps) {
  const [confirming, setConfirming] = useState(false)
  const [sending, setSending] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const failure = status.wayBack === 'requested' ? status.wayBackError : undefined
  if (status.wayBack === 'requested' && failure === undefined) {
    return (
      <p role="status" data-testid="cutover-way-back-requested" className="mt-4 text-xs text-[var(--color-text)]">
        The cutover is being taken back. A step that runs now ends first; then every region follows its parent again.
      </p>
    )
  }
  const released = status.steps.some((s) => s.step === RELEASE_STEP && s.status !== 'pending')
  const begun = status.failedStep !== undefined || status.steps.some((s) => s.status !== 'pending')
  if (status.cutoverComplete || released || !(begun || failure)) return null

  async function send() {
    setSending(true)
    setError(null)
    const refusal = await askWayBack()
    setSending(false)
    setError(refusal)
    if (refusal === null) setConfirming(false)
  }

  return (
    <div data-testid="cutover-way-back" className="mt-4 rounded-md border border-[var(--color-border)] p-3 text-xs text-[var(--color-text)]">
      {failure ? (
        <p role="alert" data-testid="cutover-way-back-failed" className="mb-2 text-red-300">
          The cutover was not taken back: {failure} You can try again, or continue the cutover.
        </p>
      ) : null}
      {confirming ? (
        <>
          <p>
            Every region goes back to the registry and the Git source of its parent. The cutover then stays off until
            you start it again. If this Sovereign has already taken over its own infrastructure, it keeps it: that step
            is not undone.
          </p>
          <div className="mt-2 flex gap-2">
            <Button size="sm" data-testid="cutover-way-back-confirm" loading={sending} onClick={() => void send()}>
              Take the cutover back
            </Button>
            <Button size="sm" variant="ghost" disabled={sending} onClick={() => setConfirming(false)}>
              Keep it running
            </Button>
          </div>
        </>
      ) : (
        <div className="flex gap-2">
          <Button size="sm" variant="ghost" data-testid="cutover-way-back-button" onClick={() => setConfirming(true)}>
            Take the cutover back…
          </Button>
          {failure && onForward ? (
            <Button size="sm" data-testid="cutover-way-back-forward" loading={forwarding} onClick={onForward}>
              Continue the cutover
            </Button>
          ) : null}
        </div>
      )}
      {failure && forwardError ? <p className="mt-2 text-red-300">{forwardError}</p> : null}
      {error ? (
        <p role="alert" data-testid="cutover-way-back-error" className="mt-2 text-red-300">
          {error}
        </p>
      ) : null}
    </div>
  )
}
