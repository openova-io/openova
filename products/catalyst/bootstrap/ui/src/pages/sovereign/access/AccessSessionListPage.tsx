/**
 * AccessSessionListPage.tsx — the tab Sessions of /access: every session of
 * the access tool on this Sovereign, newest first, with the grant it ran
 * under (or the break-glass reason), how it ended and what was recorded.
 * The list is the AccessSession kind of bp-guacamole read through the
 * generic list of catalyst-api. An active session whose recording is still
 * streaming carries a Watch link to the player of bp-guacamole, which observes
 * it live (ACC-230); the broker decides who may: a reviewer of the recording,
 * never the person whose session it is, so no link is offered on one's own.
 */

import { useNavigate } from '@tanstack/react-router'
import { useSession } from '@/shared/lib/useSession'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import { keepingTimeEnded, useAccessSessionList, watchURL, when, type AccessSessionObject } from './access.api'
import { Loading, ReadFailed, Table, buttonClass, cell, primaryClass, rowClass } from './parts'

const startOf = (s: AccessSessionObject) => s.status?.startedAt || s.metadata.creationTimestamp || ''

/** What the recording of a session holds: that it is not replayed once its keeping time has ended, failed when its state or its end reason says so, then whether its end is missing. */
function recordingOf(s: AccessSessionObject): string {
  if (keepingTimeEnded(s)) return 'no longer kept for replay: its keeping time has ended'
  const end = s.status?.endReason
  if (s.status?.recording?.state === 'failed' || end === 'recording-failed' || end === 'recording-volume-full') return 'recording failed'
  if (s.status?.recording?.end === 'missing') return 'end of the recording missing'
  return s.spec?.controls?.keystrokes ? 'keystrokes recorded' : 'screen only'
}

/** The sessions newest first. */
function newestFirst(list: AccessSessionObject[]): AccessSessionObject[] {
  return [...list].sort((a, b) => startOf(b).localeCompare(startOf(a)))
}

/** Whether a session can be observed now: active, its recording streaming, and not the reader's own. */
function watchable(s: AccessSessionObject, me: string): boolean {
  return s.status?.phase === 'Active' && s.status?.recording?.state === 'streaming' && (s.spec?.subject?.email ?? '').toLowerCase() !== me
}

/** A session its target reviews: the review page lists its findings (ACC-204). */
function reviewed(s: AccessSessionObject): boolean {
  const state = s.status?.review?.state
  return state === 'pending' || state === 'reviewed'
}

function reviewPath(s: AccessSessionObject): string {
  return `/access/sessions/${encodeURIComponent(s.metadata.namespace ?? '')}/${encodeURIComponent(s.metadata.name)}`
}

export function AccessSessionListPage({ id }: { id: string }) {
  const navigate = useNavigate()
  const q = useAccessSessionList(id)
  const session = useSession()
  const me = (session.email ?? '').toLowerCase()
  const fqdn = DETECTED_MODE.sovereignFQDN ?? null
  const rows = newestFirst(q.data ?? [])

  let body
  if (q.isLoading) body = <Loading what="the sessions" />
  else if (q.error) body = <ReadFailed error={q.error} onRetry={() => void q.refetch()} />
  else if (rows.length === 0)
    body = (
      <p data-testid="access-session-empty" className="text-sm text-[var(--color-text-dim)]">
        No session yet. A session starts when a person with access connects.
      </p>
    )
  else
    body = (
      <Table testid="access-session-list" head={['Person', 'Target', 'Grant', 'Phase', 'Started', 'Ended', 'End reason', 'Recording', 'Watch']}>
        {rows.map((s) => (
          <tr key={`${s.metadata.namespace}/${s.metadata.name}`} data-testid="access-session-row" data-key={`${s.metadata.namespace}/${s.metadata.name}`} className={rowClass}>
            <td className={cell}>{s.spec?.subject?.email ?? ''}</td>
            <td className={cell}>
              {s.spec?.targetRef?.name ?? ''}
              <span className="block text-xs text-[var(--color-text-dim)]">{s.metadata.namespace}</span>
            </td>
            <td className={cell}>{s.spec?.breakGlass ? `break-glass: ${s.spec.breakGlass.reason}` : (s.spec?.grantRef?.name ?? '')}</td>
            <td className={cell} data-testid="access-session-phase">
              {s.status?.phase || 'Pending'}
            </td>
            <td className={cell}>{when(s.status?.startedAt)}</td>
            <td className={cell}>{when(s.status?.endedAt)}</td>
            <td className={cell}>{s.status?.endReason ?? ''}</td>
            <td className={cell}>{recordingOf(s)}</td>
            <td className={`${cell} whitespace-nowrap`}>
              {fqdn && watchable(s, me) ? (
                <a data-testid="access-session-watch" className={primaryClass} href={watchURL(fqdn, s.metadata.uid)} target="_blank" rel="noopener noreferrer">
                  Watch
                </a>
              ) : null}
              {reviewed(s) ? (
                <button
                  type="button"
                  data-testid="access-session-review"
                  className={`${buttonClass} ml-2`}
                  onClick={() => void navigate({ to: reviewPath(s) })}
                >
                  Review
                </button>
              ) : null}
            </td>
          </tr>
        ))}
      </Table>
    )

  return (
    <section data-testid="access-session-section">
      <h2 className="mb-2 text-sm font-semibold">Sessions</h2>
      {body}
    </section>
  )
}
