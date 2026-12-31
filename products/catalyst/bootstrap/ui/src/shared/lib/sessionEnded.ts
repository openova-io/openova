/**
 * sessionEnded — what an open page of a Sovereign does when its session ends.
 *
 * A stream is the first to know: catalyst-api ends it with one last event,
 * `session-ended` (internal/sessionend), a WebSocket with a close code, and a
 * stream opened again answers 401. The console then asks /whoami, whose 401 is
 * the only verdict that counts, and loads the page again. The gate of the
 * router does the rest: it signs in without a code where the identity server
 * still has a session and comes back to this page, and shows the sign-in page
 * where it has none. That page says why (sessionEndNotice).
 *
 * On the mothership the gate asks for no session, so nothing happens there.
 */

import { probeWhoamiAndCacheMarker } from '@/app/auth-gate'
import { API_BASE } from '@/shared/config/urls'
import { DETECTED_MODE } from './detectMode'

/** The last event of a stream whose session ended. */
export const SESSION_ENDED_EVENT = 'session-ended'

const NOTICE_KEY = 'catalyst:session-ended'
/** The notice belongs to the sign-in that follows at once, not to a later one. */
const NOTICE_MS = 5 * 60 * 1000
/** Many streams close together and reopen: one question in this time is enough. */
const ASK_EVERY_MS = 2_000

const NOTICES = {
  renewed: 'The console has a new signing key, so your session ended. Sign in again to continue.',
  ended: 'Your session has ended. Sign in again to continue.',
} as const
type Why = keyof typeof NOTICES

let why: Why = 'ended'
let askedAt = -Infinity
let leaving = false

/** Asks whether the session is over, and leaves for the sign-in when it is. */
export async function checkSession(): Promise<void> {
  if (DETECTED_MODE.mode !== 'sovereign' || leaving) return
  if (Date.now() - askedAt < ASK_EVERY_MS) return
  askedAt = Date.now()
  if ((await probeWhoamiAndCacheMarker(API_BASE)) !== false || leaving) return
  leaving = true
  try {
    sessionStorage.setItem(NOTICE_KEY, JSON.stringify({ why, at: Date.now() }))
  } catch {
    /* private browsing may throw: the sign-in page then gives no reason */
  }
  window.location.reload()
}

/** An event stream of the console: it leaves for the sign-in when its session ends. */
export function openEventSource(url: string, init?: EventSourceInit): EventSource {
  const es = init ? new EventSource(url, init) : new EventSource(url)
  es.addEventListener(SESSION_ENDED_EVENT, () => {
    why = 'renewed'
    askedAt = -Infinity
    void checkSession()
  })
  // A refused stream is closed for good; one that lost its connection is not.
  es.addEventListener('error', () => {
    if (es.readyState === 2) void checkSession()
  })
  return es
}

/** The sentence of the sign-in page after a session ended in this tab, or ''. */
export function sessionEndNotice(): string {
  try {
    const kept = JSON.parse(sessionStorage.getItem(NOTICE_KEY) ?? 'null') as { why?: string; at?: number } | null
    const age = Date.now() - (kept?.at ?? 0)
    if (kept && age >= 0 && age < NOTICE_MS && kept.why && kept.why in NOTICES) return NOTICES[kept.why as Why]
  } catch {
    /* private browsing may throw */
  }
  return ''
}

/** Forgets what this tab knows (for tests). */
export function resetSessionEnd(): void {
  why = 'ended'
  askedAt = -Infinity
  leaving = false
}
