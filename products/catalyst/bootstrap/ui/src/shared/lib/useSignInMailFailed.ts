/**
 * useSignInMailFailed — tells the code screen that the mail failed for
 * certain after the page was already answered.
 *
 * The code request answers `sent: false` when the send outlasts the time the
 * page is held. The outcome is known later, and the visitor has no session
 * yet, so there is no event stream to hear it on: the screen reads the state
 * of its own request, by the request id only this browser was given, every
 * READ_EVERY_MS, and stops at the failure, at READ_FOR_MS or when it closes.
 *
 * Anything but a clear `failed: true` (no connection, an API without this
 * route) leaves the screen as it is: the code may still arrive.
 */

import { useEffect, useState } from 'react'
import { API_BASE } from '@/shared/config/urls'

const READ_EVERY_MS = 3_000
// Longer than the two minutes after which a connection to a silent mail server fails.
const READ_FOR_MS = 180_000

/** `requestId` is null while there is nothing to wait for. */
export function useSignInMailFailed(requestId: string | null): boolean {
  const [failedId, setFailedId] = useState<string | null>(null)

  useEffect(() => {
    if (!requestId) return
    const id = requestId
    const stop = new AbortController()
    const until = Date.now() + READ_FOR_MS
    let timer: ReturnType<typeof setTimeout> | undefined

    async function read() {
      let failed = false
      try {
        const res = await fetch(`${API_BASE}/v1/auth/pin/issue/${encodeURIComponent(id)}`, {
          signal: stop.signal,
        })
        failed = res.ok && ((await res.json()) as { failed?: boolean } | null)?.failed === true
      } catch {
        // Not known: read again.
      }
      if (stop.signal.aborted) return
      if (failed) setFailedId(id)
      else if (Date.now() < until) timer = setTimeout(() => void read(), READ_EVERY_MS)
    }

    timer = setTimeout(() => void read(), READ_EVERY_MS)
    return () => {
      stop.abort()
      clearTimeout(timer)
    }
  }, [requestId])

  return requestId !== null && failedId === requestId
}
