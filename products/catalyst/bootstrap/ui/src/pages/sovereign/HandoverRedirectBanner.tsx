/**
 * HandoverRedirectBanner — countdown + auto-redirect banner the
 * JobsPage renders when the deployment record signals the Sovereign
 * lifecycle has reached handover.
 *
 * Why this lives alongside the AppsPage version:
 *   AppsPage already drives a global toast + 5-second redirect via
 *   `useDeploymentEvents().handoverReady` (see AppsPage.tsx lines 284-
 *   361). But the operator routinely navigates to /jobs (especially
 *   while watching convergence) — without an in-page redirect there
 *   the operator gets stranded on the mothership Jobs view even
 *   though the Sovereign is ready.
 *
 *   This component renders the SAME affordance as the AppsPage banner
 *   (green hero panel + button) but adds a visible 3-2-1 countdown
 *   + a "Stay on this page" Cancel button so the operator can pin the
 *   mothership view if they want to inspect state first.
 *
 * Why a separate countdown banner (vs. reusing AppsPage's 5-second
 * silent timer):
 *   The AppsPage redirect fires from a global notification toast that
 *   sits in the corner — visually adjacent to the apps grid. On the
 *   JobsPage the operator's attention is on the table; a silent
 *   redirect would feel abrupt. A visible countdown gives 3-2-1
 *   warning and matches the founder's brief:
 *
 *     "Show a 3-2-1 countdown banner before redirect so the operator
 *      can cancel if they want to inspect the mothership state first.
 *      Cancel button = stay on mothership."
 *
 * Idempotency:
 *   The countdown runs once per mount and then calls `useHandoverLink`,
 *   which reads a fresh link and navigates at most once at a time.
 *
 * Test seam:
 *   `disableAutoRedirect` short-circuits the timer + window navigate
 *   so vitest can assert the banner DOM + cancel button without a
 *   real timer or jsdom-incompatible window.location mutation. Production
 *   call sites never set it.
 */

import { useEffect, useState } from 'react'
import { HandoverOpenButton } from './HandoverOpenButton'
import { useHandoverLink } from './useHandoverLink'

// CSS for this banner lives in `./HandoverRedirectBanner.css.ts` —
// non-component exports break Vite's HMR boundary
// (react-refresh/only-export-components), so this .tsx file only
// exports the React component + its props interface. The JobsPage
// imports the CSS directly from the `.css.ts` sibling.

/**
 * Visible countdown duration in seconds. 3-2-1 per the brief. The
 * tick interval is fixed at 1s.
 */
const COUNTDOWN_SECONDS = 3

export interface HandoverRedirectBannerProps {
  /** The deployment whose record is asked for the link when it is used. */
  deploymentId: string
  /**
   * True when the deployment record proves handover has fired AND the
   * caller wants the redirect to run (chroot Sovereign-side renders
   * suppress this — there's nowhere to redirect to).
   */
  active: boolean
  /**
   * Sovereign FQDN — displayed in the title for operator context.
   * Optional; falls back to "your new Sovereign".
   */
  sovereignFQDN?: string | null
  /**
   * Test seam — when true, the redirect timer + window.location.assign()
   * are not scheduled. The banner DOM still renders so visual + cancel-
   * button assertions work without faking timers / window.location.
   */
  disableAutoRedirect?: boolean
  /**
   * What on this page contradicts "ready" (see `readyClaim.ts`): a region
   * short of its releases, install rows still running or failed. When
   * non-empty the banner makes no ready claim and starts no redirect: it
   * names the contradictions and keeps the button, because the hand-over has
   * fired and the console is reachable. #7902 defects 6 and 8.
   */
  notReadyReasons?: readonly string[]
}

/**
 * The banner of a deployment whose hand-over has fired while the page's own
 * record or rows say it is not ready. No countdown, no redirect, no "ready".
 */
function HandoverNotReadyNotice(props: HandoverRedirectBannerProps) {
  const { deploymentId, sovereignFQDN, notReadyReasons = [] } = props
  const link = useHandoverLink(deploymentId)
  return (
    <div
      className="handover-redirect-banner"
      data-testid="sov-jobs-handover-not-ready"
      role="status"
    >
      <div className="handover-redirect-body">
        <span className="handover-redirect-title">
          Not every region is installed yet{sovereignFQDN ? ` — ${sovereignFQDN}` : ''}
        </span>
        <span
          className="handover-redirect-sub"
          data-testid="sov-jobs-handover-not-ready-reasons"
        >
          {notReadyReasons.join('. ')}. The Sovereign console is reachable; this
          page stays here until the rest is installed.
        </span>
        {link.problem ? (
          <span
            className="handover-redirect-sub"
            data-testid="sov-jobs-handover-link-problem"
          >
            {link.problem}
          </span>
        ) : null}
      </div>
      <div className="handover-redirect-actions">
        <HandoverOpenButton
          link={link}
          className="handover-redirect-cta"
          testId="sov-jobs-handover-not-ready-cta"
        />
      </div>
    </div>
  )
}

/**
 * Inner banner — receives `active === true` as an invariant from its
 * parent wrapper. The wrapper conditionally mounts/unmounts the inner
 * on activation transitions, which gives us a fresh component
 * lifecycle every time handover fires anew (the countdown + cancel
 * state initialise from scratch on mount; React handles the cleanup
 * on unmount). This avoids the react-hooks/set-state-in-effect
 * anti-pattern of resetting state imperatively when a prop flips.
 */
function HandoverRedirectBannerInner(props: HandoverRedirectBannerProps) {
  const { deploymentId, sovereignFQDN, disableAutoRedirect = false } = props
  const link = useHandoverLink(deploymentId)
  const openLink = link.open

  // Operator cancel — drops the banner and the timer for the rest of
  // this mount's lifetime.
  const [cancelled, setCancelled] = useState(false)
  // Countdown tick — decrements each second.
  const [remaining, setRemaining] = useState<number>(COUNTDOWN_SECONDS)
  // The countdown ended: by itself or because the owner opened the console.
  const [countdownOver, setCountdownOver] = useState(false)

  // Tick driver — one second per step while the banner is uncancelled. At
  // zero it asks for a fresh link and goes there. Disabled entirely under
  // the test seam.
  useEffect(() => {
    if (cancelled || countdownOver || disableAutoRedirect) return
    let left = COUNTDOWN_SECONDS
    const id = window.setInterval(() => {
      left -= 1
      setRemaining(left)
      if (left > 0) return
      window.clearInterval(id)
      setCountdownOver(true)
      openLink()
    }, 1000)
    return () => {
      window.clearInterval(id)
    }
  }, [cancelled, countdownOver, disableAutoRedirect, openLink])

  if (cancelled) return null

  const openNow = () => {
    setCountdownOver(true)
    openLink()
  }

  const targetLabel = sovereignFQDN ?? 'your new Sovereign'

  return (
    <div
      className="handover-redirect-banner"
      data-testid="sov-jobs-handover-redirect-banner"
      role="status"
    >
      <div className="handover-redirect-body">
        <span className="handover-redirect-title">
          ✓ Sovereign is ready{sovereignFQDN ? ` — ${sovereignFQDN}` : ''}
        </span>
        <span
          className="handover-redirect-sub"
          data-testid="sov-jobs-handover-redirect-sub"
        >
          {link.problem ? (
            link.problem
          ) : countdownOver ? (
            `Opening ${targetLabel}.`
          ) : (
            <>
              Redirecting to {targetLabel} in{' '}
              <span
                className="handover-redirect-count"
                data-testid="sov-jobs-handover-redirect-countdown"
              >
                {remaining}
              </span>
              {' '}second{remaining === 1 ? '' : 's'}.
            </>
          )}
        </span>
      </div>
      <div className="handover-redirect-actions">
        <HandoverOpenButton
          link={link}
          className="handover-redirect-cta"
          testId="sov-jobs-handover-redirect-cta"
          onOpen={openNow}
        />
        <button
          type="button"
          className="handover-redirect-cancel"
          data-testid="sov-jobs-handover-redirect-cancel"
          onClick={() => {
            link.cancel()
            setCancelled(true)
          }}
        >
          Stay on mothership
        </button>
      </div>
    </div>
  )
}

/**
 * Public wrapper — gates on `active` so the inner banner's state
 * (countdown + cancel) gets a fresh React
 * lifecycle every time the deployment record transitions to
 * handover-fired. The conditional render here is the only React-
 * idiomatic way to "reset" a child's useState without falling back
 * to setState-in-effect (react-hooks/set-state-in-effect).
 */
export function HandoverRedirectBanner(props: HandoverRedirectBannerProps) {
  if (!props.active) return null
  if (props.notReadyReasons && props.notReadyReasons.length > 0) {
    return <HandoverNotReadyNotice {...props} />
  }
  return <HandoverRedirectBannerInner {...props} />
}
