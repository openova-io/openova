/**
 * OwnerPanel — the two acts of the cutover that only the owner of the
 * Sovereign can do at his cloud: give the platform a key of his own, and
 * delete the key the Sovereign was created with. The engine waits for them;
 * a wait is a state of the chain, not a failure.
 */

import { Button } from '@/shared/ui/button'
import { cutoverStepDef, waitingStep, type CutoverOwnerWait, type CutoverStatus, type CutoverStepID } from '@/shared/types/cutover'
import { OwnCloudKeyForm } from './OwnCloudKeyForm'

/** The step that reads the own key. */
const KEY_STEP = 'ownership-pivot'

function timeOf(iso: string): string {
  const t = Date.parse(iso)
  return Number.isNaN(t) ? iso : new Date(t).toLocaleString(undefined, { hour12: false })
}

function WaitText({ wait }: { wait: CutoverOwnerWait }) {
  const cloud = wait.provider || 'your cloud'
  switch (wait.reason) {
    case 'own-key-required':
      return (
        <p>
          Create a new access key in your account at {cloud} and enter it below. This Sovereign manages its
          infrastructure with that key from then on, not with the key it was created with.
        </p>
      )
    case 'own-key-refused':
      return (
        <p>
          {cloud} does not accept the key that was entered. Check that it is active and complete, or create another
          one, and enter it below.
        </p>
      )
    case 'bootstrap-key-in-use':
      return (
        <p>
          The own key and the key this Sovereign was created with are the same key. They must be two different keys.
          Do not delete this key at {cloud}: the Sovereign still works with it.
        </p>
      )
    case 'bootstrap-key-still-valid':
      return (
        <p>
          Delete the key this Sovereign was created with (the bootstrap key) in your account at {cloud}. Only that key:
          the own key you entered here stays, and so do the keys of your other clouds.
        </p>
      )
    default:
      return <p>The step “{cutoverStepDef(wait.step as CutoverStepID).label}” needs an act of the owner at {cloud}.</p>
  }
}

export interface OwnerPanelProps {
  status: CutoverStatus
  /** Look at once instead of at the engine's next pass (POST /cutover/start). */
  onCheckNow?: () => void
  checking?: boolean
  checkError?: string | null
  onKeyStored?: () => void
}

export function OwnerPanel({ status, onCheckNow, checking, checkError, onKeyStored }: OwnerPanelProps) {
  const step = waitingStep(status)
  const wait = step === undefined ? undefined : status.ownerWait
  const request = status.ownerKeyRequest
  const asksForKey = wait?.reason === 'own-key-required' || wait?.reason === 'own-key-refused'
  // The step failed for another reason while a key is still accepted: the owner may replace the key.
  const mayReplace = wait === undefined && status.failedStep === KEY_STEP && request !== undefined
  const deadAt = status.bootstrapKeyDeadAt

  return (
    <>
      {/* The region stays in the page, so that a screen reader hears a new wait. */}
      <div role="status" data-testid="cutover-owner-status">
        {wait ? (
          <div
            data-testid="cutover-owner-wait"
            data-reason={wait.reason}
            className="mb-3 rounded-md border border-[oklch(60%_0.18_220)] bg-[var(--color-bg)] p-3 text-xs text-[var(--color-text)]"
          >
            <h4 className="text-sm font-semibold text-[var(--color-text-strong)]">Your cloud key</h4>
            <div className="mt-1">
              <WaitText wait={wait} />
            </div>
            {wait.detail ? <p className="mt-1 text-[var(--color-text-dim)]">{wait.detail}</p> : null}
            {wait.checkedAt ? (
              <p data-testid="cutover-owner-checked" className="mt-1 text-[var(--color-text-dim)]">
                Last checked at {timeOf(wait.checkedAt)}. The platform checks again every few minutes.
              </p>
            ) : null}
          </div>
        ) : null}
        {deadAt ? (
          <p data-testid="cutover-bootstrap-key-dead" className="mb-3 text-xs text-[var(--color-text)]">
            The bootstrap key no longer works: the cloud refused it at {timeOf(deadAt)}.
          </p>
        ) : null}
      </div>

      {request && (asksForKey || mayReplace) ? (
        <OwnCloudKeyForm request={request} next="The cutover goes on with it." replacing={mayReplace} onStored={onKeyStored} />
      ) : null}

      {wait && !asksForKey && onCheckNow && status.failedStep !== undefined ? (
        <div className="mb-3">
          <Button data-testid="cutover-owner-check" size="sm" onClick={onCheckNow} loading={checking}>
            Check now
          </Button>
        </div>
      ) : null}
      {wait && checkError ? (
        <p role="alert" data-testid="cutover-owner-check-error" className="mb-3 text-xs text-red-300">
          {checkError}
        </p>
      ) : null}
    </>
  )
}
