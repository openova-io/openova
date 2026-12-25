/**
 * useHandoverLink — the one place that decides which hand-over link a page
 * follows.
 *
 * The link carries a sign-in token that lives five minutes. A page can stay
 * open for hours, and the event stream replays its history, so no link that
 * was received earlier may be followed. `open()` therefore asks the
 * deployment record at the moment of the click or of the redirect (the API
 * makes a new link at every read) and leaves the page only for the link of
 * that answer. When no link can be had the page stays, and `problem` says
 * why in words; `open()` again is the "Try again".
 */
import { useCallback, useEffect, useRef, useState } from 'react'
import { API_BASE } from '@/shared/config/urls'

/** A read that takes longer is given up, so that the page can say so. */
export const HANDOVER_READ_TIMEOUT_MS = 15_000

const NO_LINK =
  'A new sign-in link for your Sovereign console could not be made just now. You are still on this page and nothing is lost.'
const NO_ANSWER =
  'This page could not reach the server to get a new sign-in link for your Sovereign console. Check your connection.'
const SIGNED_OUT =
  'Your sign-in on this page has ended, so no link to your Sovereign console could be made. Sign in here again first.'

export interface HandoverLink {
  phase: 'idle' | 'opening' | 'failed'
  /** Why the last attempt did not open the console; '' unless failed. */
  problem: string
  /** Reads a fresh link and goes there. A call while one runs is ignored. */
  open: () => void
  /** Stops a running attempt: the page stays where it is. */
  cancel: () => void
}

type ReadResult = { url: string } | { problem: string }

async function readFreshLink(deploymentId: string, signal: AbortSignal): Promise<ReadResult> {
  try {
    const resp = await fetch(
      `${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}`,
      { headers: { Accept: 'application/json' }, cache: 'no-store', signal },
    )
    if (resp.status === 401 || resp.status === 403) return { problem: SIGNED_OUT }
    if (!resp.ok) return { problem: NO_LINK }
    const record = (await resp.json()) as { handoverURL?: unknown } | null
    // Only the top-level field: that is the one made for this read. An
    // older API also kept a copy of an earlier link inside `result`.
    const url = record?.handoverURL
    return typeof url === 'string' && url !== '' ? { url } : { problem: NO_LINK }
  } catch {
    return { problem: NO_ANSWER }
  }
}

interface Attempt {
  deploymentId: string
  phase: HandoverLink['phase']
  problem: string
}

export function useHandoverLink(deploymentId: string): HandoverLink {
  const [attempt, setAttempt] = useState<Attempt>({ deploymentId, phase: 'idle', problem: '' })
  const running = useRef<AbortController | null>(null)

  const cancel = useCallback(() => {
    if (!running.current) return
    running.current.abort()
    running.current = null
    setAttempt({ deploymentId, phase: 'idle', problem: '' })
  }, [deploymentId])

  const open = useCallback(() => {
    if (running.current) return
    const controller = new AbortController()
    running.current = controller
    setAttempt({ deploymentId, phase: 'opening', problem: '' })
    const timeout = window.setTimeout(() => controller.abort(), HANDOVER_READ_TIMEOUT_MS)
    void readFreshLink(deploymentId, controller.signal).then((result) => {
      window.clearTimeout(timeout)
      // Cancelled, unmounted or another deployment: this answer is not used.
      if (running.current !== controller) return
      if ('url' in result) {
        // `running` stays set, so a second click cannot start a second
        // navigation while the browser leaves the page.
        window.location.assign(result.url)
        return
      }
      running.current = null
      setAttempt({ deploymentId, phase: 'failed', problem: result.problem })
    })
  }, [deploymentId])

  // Leaving the page or changing the deployment ends a running attempt. A
  // page that the browser restores with its state (the back button) gets a
  // button that works again.
  useEffect(() => {
    const onPageShow = (event: PageTransitionEvent) => {
      if (event.persisted) cancel()
    }
    window.addEventListener('pageshow', onPageShow)
    return () => {
      window.removeEventListener('pageshow', onPageShow)
      running.current?.abort()
      running.current = null
    }
  }, [cancel])

  const current = attempt.deploymentId === deploymentId
  return {
    phase: current ? attempt.phase : 'idle',
    problem: current ? attempt.problem : '',
    open,
    cancel,
  }
}
