/**
 * AccessSessionListPage.tsx — the tab Sessions of /access: every session of
 * the access tool on this Sovereign, newest first, with the grant it ran
 * under (or the break-glass reason), how it ended and what was recorded.
 * The list is the AccessSession kind of bp-guacamole read through the
 * generic list of catalyst-api; the replay of a recording is a later story.
 */

import { useAccessSessionList, when, type AccessSessionObject } from './access.api'
import { Loading, ReadFailed, Table, cell, rowClass } from './parts'

const startOf = (s: AccessSessionObject) => s.status?.startedAt || s.metadata.creationTimestamp || ''

/** What the recording of a session holds: failed when its state or its end reason says so. */
function recordingOf(s: AccessSessionObject): string {
  const end = s.status?.endReason
  if (s.status?.recording?.state === 'failed' || end === 'recording-failed' || end === 'recording-volume-full') return 'recording failed'
  return s.spec?.controls?.keystrokes ? 'keystrokes recorded' : 'screen only'
}

/** The sessions newest first. */
function newestFirst(list: AccessSessionObject[]): AccessSessionObject[] {
  return [...list].sort((a, b) => startOf(b).localeCompare(startOf(a)))
}

export function AccessSessionListPage({ id }: { id: string }) {
  const q = useAccessSessionList(id)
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
      <Table testid="access-session-list" head={['Person', 'Target', 'Grant', 'Phase', 'Started', 'Ended', 'End reason', 'Recording']}>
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
