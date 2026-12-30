/**
 * useParentAccess: the report of the parent's access from GET
 * /sovereign/cutover/status. It is read when the card opens, when the cutover
 * ends, when the page is shown again and when the owner asks. There is no
 * loop: a page that just stands open lets the report grow old, and the panel
 * then says so.
 */

import { useCallback, useEffect, useRef, useState } from 'react'

import { API_BASE } from '@/shared/config/urls'
import { parseParentAccess, type ParentAccess } from '@/shared/types/parentAccess'

/**
 * The API starts a new reading when it is asked and its last one is over a
 * minute old, and answers with the last one when the new one takes long. One
 * second look, after this time, fetches the new one.
 */
const RENEWED_FROM_SECONDS = 60
const SECOND_LOOK_MS = 10_000

export interface ReceivedParentAccess {
  report?: ParentAccess
  receivedAt: number // epoch ms: the report's age goes on from here
  failed?: boolean // the last try to read it got no answer
}

export function useParentAccess(active: boolean, complete: boolean): { access?: ReceivedParentAccess; readAgain: () => void } {
  const [access, setAccess] = useState<ReceivedParentAccess>()
  const turn = useRef(0) // only the newest reading counts
  const read = useCallback(async () => {
    turn.current += 1
    const mine = turn.current
    const look = async (second: boolean): Promise<void> => {
      if (mine !== turn.current) return
      try {
        const res = await fetch(`${API_BASE}/v1/sovereign/cutover/status`, { headers: { Accept: 'application/json' } })
        if (!res.ok) throw new Error(`status ${res.status}`)
        const report = parseParentAccess(await res.json())
        if (mine !== turn.current) return
        setAccess(report && { report, receivedAt: Date.now() })
        if (!second && report && (!report.readAt || report.ageSeconds >= RENEWED_FROM_SECONDS)) {
          setTimeout(() => void look(true), SECOND_LOOK_MS)
        }
      } catch {
        // The last report stays, with its age.
        if (mine === turn.current) setAccess((last) => ({ report: last?.report, receivedAt: last?.receivedAt ?? Date.now(), failed: true }))
      }
    }
    await look(false)
  }, [])
  useEffect(() => {
    if (!active) return
    const shown = () => {
      if (document.visibilityState === 'visible') void read()
    }
    void read()
    document.addEventListener('visibilitychange', shown)
    return () => {
      turn.current += 1
      document.removeEventListener('visibilitychange', shown)
    }
  }, [active, complete, read])
  return { access: active ? access : undefined, readAgain: () => void read() }
}
