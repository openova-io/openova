/**
 * useParentAccess: the report of the parent's access from GET
 * /sovereign/cutover/status, read again while the page stands open. It has a
 * loop of its own: the event stream does not carry the report, and it closes
 * at the end of the cutover, when the report begins to matter.
 */

import { useEffect, useState } from 'react'

import { API_BASE } from '@/shared/config/urls'
import { parseParentAccess, type ParentAccess } from '@/shared/types/parentAccess'

const REFRESH_MS = 60_000
const FIRST_READING_MS = 5_000

export interface ReceivedParentAccess {
  report: ParentAccess
  receivedAt: number // epoch ms: the report's age goes on from here
}

export function useParentAccess(active: boolean): ReceivedParentAccess | undefined {
  const [got, setGot] = useState<ReceivedParentAccess>()
  useEffect(() => {
    if (!active) return
    let ended = false
    let timer: ReturnType<typeof setTimeout> | undefined
    const read = async () => {
      // A refresh that fails keeps the last report: its age grows until the panel calls it not known.
      let wait = REFRESH_MS
      try {
        const res = await fetch(`${API_BASE}/v1/sovereign/cutover/status`, { headers: { Accept: 'application/json' } })
        if (res.ok) {
          const report = parseParentAccess(await res.json())
          if (ended) return
          setGot(report && { report, receivedAt: Date.now() })
          if (report && !report.readAt) wait = FIRST_READING_MS
        }
      } catch {
        /* the next turn reads again */
      }
      if (!ended) timer = setTimeout(() => void read(), wait)
    }
    void read()
    return () => {
      ended = true
      clearTimeout(timer)
    }
  }, [active])
  return active ? got : undefined
}
