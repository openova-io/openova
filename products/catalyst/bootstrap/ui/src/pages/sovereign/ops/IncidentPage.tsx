/**
 * IncidentPage.tsx — /ops/incidents/$id (AIP-228): one incident, its
 * timeline, its signals and the actions a person takes on it: acknowledge,
 * set the severity, merge into another open or mitigated incident of its
 * Organization, detach a signal and
 * resolve. Every action shows its refusal in place; the answer of an action is
 * the incident after it, and a hint of the operations stream reads it again
 * when another person or the rule path changed it.
 *
 * A viewer reads and does not act (ops-records refuses it, 403 tier_too_low):
 * the actions are on only for a tier that acts (ACTING_TIERS), else off with
 * that sentence, and off while the session is still read. A merged or resolved incident takes
 * no action: the page says why instead of offering one.
 */

import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { useSession } from '@/shared/lib/useSession'
import {
  ACTING_TIERS,
  MERGE_LIMIT,
  READ_ONLY,
  eventText,
  sentenceOf,
  severityLabel,
  useIncident,
  useIncidentAction,
  useIncidents,
  when,
  words,
  type IncidentDetail,
  type Signal,
} from './ops.api'
import { ActionDialog, Loading, NotRead, ReadFailed, Table, Waiting, buttonClass, cell, rowClass, selectClass } from './parts'
import { OpsLayout } from './OpsLayout'

type Dialog = { kind: 'severity' } | { kind: 'merge' } | { kind: 'resolve' } | { kind: 'detach'; signal: Signal }

/** Why the incident takes no action now ('' when it takes one). */
function closedReason(d: IncidentDetail): string {
  if (d.parentId) return 'merged'
  if (d.state === 'resolved') return 'This incident is resolved; it takes no more actions.'
  return ''
}

/**
 * The page of the route: one page per incident id. TanStack Router keeps the
 * component when only `$id` changes, so without the key a refusal or an open
 * dialog of one incident would show on the next one.
 */
export function IncidentRoute({ id }: { id: string }) {
  return <IncidentPage key={id} id={id} />
}

export function IncidentPage({ id }: { id: string }) {
  const q = useIncident(id)
  const session = useSession()
  const act = useIncidentAction(id)
  const [dialog, setDialog] = useState<Dialog | null>(null)
  const [ackBusy, setAckBusy] = useState(false)
  const [ackFailed, setAckFailed] = useState('')
  // The actions are on only for a tier known to act; while the session is read, they wait.
  const readOnly = !session.loading && !ACTING_TIERS.includes(session.tier)

  const back = (
    <Link to="/ops" data-testid="ops-incident-back" className="mb-3 inline-block text-sm text-[var(--color-accent)] hover:underline">
      ← Incidents
    </Link>
  )
  const d = q.data
  if (!d) {
    return (
      <OpsLayout tab="incidents">
        {back}
        <NotRead what="the incident" read={q} onRetry={() => void q.refetch()} />
      </OpsLayout>
    )
  }

  const closed = closedReason(d)
  // Only a read that succeeded says a list of the incident is empty; a stale record has the stale line instead.
  const read = q.status === 'success'
  const off = session.loading || readOnly || closed !== '' || ackBusy
  const acknowledge = async () => {
    setAckBusy(true)
    setAckFailed('')
    try {
      await act({ action: 'acknowledge' })
    } catch (e) {
      setAckFailed(sentenceOf(e))
    } finally {
      setAckBusy(false)
    }
  }

  return (
    <OpsLayout tab="incidents">
      {back}
      <div data-testid="ops-incident" className="mb-4">
        <h2 className="text-base font-semibold text-[var(--color-text-strong)]">{d.title || d.id}</h2>
        <dl className="mt-1 grid grid-cols-[max-content_1fr] gap-x-4 gap-y-0.5 text-sm">
          <dt className="text-[var(--color-text-dim)]">Incident</dt>
          <dd>{d.id}</dd>
          <dt className="text-[var(--color-text-dim)]">Severity</dt>
          <dd data-testid="ops-incident-severity">
            {severityLabel(d.severity)} <span className="text-[var(--color-text-dim)]">set by {d.severitySetBy}</span>
          </dd>
          <dt className="text-[var(--color-text-dim)]">State</dt>
          <dd data-testid="ops-incident-state">{d.state}</dd>
          <dt className="text-[var(--color-text-dim)]">Organization</dt>
          <dd>{d.organization}</dd>
          <dt className="text-[var(--color-text-dim)]">Opened</dt>
          <dd>
            {when(d.openedAt)} by {d.openedBy}
          </dd>
          {d.resolvedAt ? (
            <>
              <dt className="text-[var(--color-text-dim)]">Resolved</dt>
              <dd>{when(d.resolvedAt)}</dd>
            </>
          ) : null}
        </dl>
      </div>

      <div data-testid="ops-incident-actions" className="mb-2 flex flex-wrap gap-2">
        <button type="button" data-testid="ops-action-acknowledge" disabled={off} onClick={() => void acknowledge()} className={buttonClass}>
          Acknowledge
        </button>
        <button type="button" data-testid="ops-action-severity" disabled={off} onClick={() => setDialog({ kind: 'severity' })} className={buttonClass}>
          Set severity
        </button>
        <button type="button" data-testid="ops-action-merge" disabled={off} onClick={() => setDialog({ kind: 'merge' })} className={buttonClass}>
          Merge into…
        </button>
        <button type="button" data-testid="ops-action-resolve" disabled={off} onClick={() => setDialog({ kind: 'resolve' })} className={buttonClass}>
          Resolve
        </button>
      </div>
      {closed === 'merged' ? (
        <p data-testid="ops-incident-closed" className="mb-2 text-sm">
          This incident was merged into{' '}
          <Link to="/ops/incidents/$id" params={{ id: d.parentId ?? '' }} data-testid="ops-incident-parent" className="text-[var(--color-accent)] hover:underline">
            {d.parentId}
          </Link>
          ; act on that one.
        </p>
      ) : closed ? (
        <p data-testid="ops-incident-closed" className="mb-2 text-sm">
          {closed}
        </p>
      ) : readOnly ? (
        <p data-testid="ops-incident-read-only" className="mb-2 text-sm text-[var(--color-text-dim)]">
          {READ_ONLY}
        </p>
      ) : null}
      {ackFailed ? (
        <p data-testid="ops-acknowledge-failed" className="mb-2 text-sm text-[var(--color-text)]">
          {ackFailed}
        </p>
      ) : null}
      {q.isError ? (
        <p data-testid="ops-incident-stale" className="mb-2 text-sm text-[var(--color-text)]">
          The incident could not be read again and may be out of date: {sentenceOf(q.error)}
        </p>
      ) : null}

      <h3 className="mt-4 mb-1 text-sm font-semibold">Timeline</h3>
      {d.events.length === 0 ? (
        read ? (
          <p data-testid="ops-timeline-empty" className="text-sm text-[var(--color-text-dim)]">
            The timeline has no entry yet.
          </p>
        ) : null
      ) : (
        <Table testid="ops-timeline" head={['When', 'Who', 'What', 'Details']}>
          {d.events.map((e) => (
            <tr key={e.id} data-testid={`ops-event-${e.id}`} className={rowClass}>
              <td className={cell}>{when(e.at)}</td>
              <td className={cell}>
                {e.actor} <span className="text-xs text-[var(--color-text-dim)]">({e.actorKind})</span>
              </td>
              <td className={cell}>{words(e.kind)}</td>
              <td className={cell}>{eventText(e)}</td>
            </tr>
          ))}
        </Table>
      )}

      <h3 className="mt-4 mb-1 text-sm font-semibold">Signals</h3>
      {d.signals.length === 0 ? (
        read ? (
          <p data-testid="ops-signals-empty" className="text-sm text-[var(--color-text-dim)]">
            No signal is attached to this incident.
          </p>
        ) : null
      ) : (
        <Table testid="ops-signals" head={['Signal', 'Entity', 'Source', 'Floor', 'Last seen', '']}>
          {d.signals.map((s) => (
            <tr key={s.id} data-testid={`ops-signal-${s.id}`} className={rowClass}>
              <td className={cell}>{s.title || s.kind}</td>
              <td className={cell}>
                {s.entity}
                {s.cluster ? <span className="text-xs text-[var(--color-text-dim)]"> on {s.cluster}</span> : null}
              </td>
              <td className={cell}>{s.source}</td>
              <td className={cell}>{severityLabel(s.severityFloor)}</td>
              <td className={cell}>{when(s.lastSeen)}</td>
              <td className={cell}>
                <button type="button" data-testid={`ops-detach-${s.id}`} disabled={off} onClick={() => setDialog({ kind: 'detach', signal: s })} className={buttonClass}>
                  Detach
                </button>
              </td>
            </tr>
          ))}
        </Table>
      )}

      {dialog?.kind === 'severity' ? <SeverityDialog current={d.severity} run={(severity) => act({ action: 'set_severity', severity })} onClose={() => setDialog(null)} /> : null}
      {dialog?.kind === 'merge' ? <MergeDialog self={d.id} org={d.organization} run={(other) => act({ action: 'merge', otherIncidentId: other })} onClose={() => setDialog(null)} /> : null}
      {dialog?.kind === 'resolve' ? (
        <ActionDialog id="ops-resolve" title="Resolve the incident" action="Resolve" danger run={() => act({ action: 'resolve' })} onClose={() => setDialog(null)}>
          <p className="text-sm">Resolve {d.title || d.id}? A resolved incident takes no more actions.</p>
        </ActionDialog>
      ) : null}
      {dialog?.kind === 'detach' ? (
        <ActionDialog
          id="ops-detach"
          title="Detach the signal"
          action="Detach"
          danger
          run={() => act({ action: 'detach', signalId: dialog.signal.id })}
          onClose={() => setDialog(null)}
        >
          <p className="text-sm">Take the signal {dialog.signal.title || dialog.signal.id} out of this incident? It is decided anew.</p>
        </ActionDialog>
      ) : null}
    </OpsLayout>
  )
}

function SeverityDialog({ current, run, onClose }: { current: number; run: (severity: number) => Promise<unknown>; onClose: () => void }) {
  const [severity, setSeverity] = useState(current >= 1 && current <= 4 ? current : 2)
  return (
    <ActionDialog id="ops-severity" title="Set the severity" action="Set severity" run={() => run(severity)} onClose={onClose}>
      <label className="flex items-center gap-2 text-sm">
        Severity
        <select data-testid="ops-severity-select" value={severity} onChange={(e) => setSeverity(Number(e.target.value))} className={selectClass}>
          {[1, 2, 3, 4].map((n) => (
            <option key={n} value={n}>
              {severityLabel(n)}
              {n === 1 ? ' (highest)' : n === 4 ? ' (lowest)' : ''}
            </option>
          ))}
        </select>
      </label>
      <p className="mt-2 text-xs text-[var(--color-text-dim)]">A severity a person sets holds: the rules no longer raise it.</p>
    </ActionDialog>
  )
}

/**
 * The incidents this one can merge into. ops-records looks the target up in
 * this incident's Organization and takes an open or a mitigated one that was
 * not merged. Its list route has no Organization filter and no cursor, so the
 * dialog reads the newest MERGE_LIMIT of each state (the most it gives) and
 * keeps this Organization's. A full list may leave an older target out: the
 * dialog then says it shows only the newest, and never that there is none.
 */
function MergeDialog({ self, org, run, onClose }: { self: string; org: string; run: (other: string) => Promise<unknown>; onClose: () => void }) {
  const open = useIncidents('open', MERGE_LIMIT)
  const mitigated = useIncidents('mitigated', MERGE_LIMIT)
  const [target, setTarget] = useState('')
  let body
  if (open.status === 'success' && mitigated.status === 'success') {
    const others = [...open.data, ...mitigated.data].filter((r) => r.organization === org && r.id !== self && !r.parentId)
    const full = open.data.length >= MERGE_LIMIT || mitigated.data.length >= MERGE_LIMIT
    body = (
      <>
        {full ? (
          <p data-testid="ops-merge-bound" className="mb-2 text-sm">
            Showing the newest {MERGE_LIMIT} open and the newest {MERGE_LIMIT} mitigated incidents; an older one is not offered.
          </p>
        ) : null}
        {others.length === 0 ? (
          <p data-testid="ops-merge-none" className="text-sm">
            {full ? `None of these is another incident of ${org}.` : `There is no other open or mitigated incident of ${org} to merge into.`}
          </p>
        ) : (
          <label className="flex items-center gap-2 text-sm">
            Into
            <select data-testid="ops-merge-select" value={target} onChange={(e) => setTarget(e.target.value)} className={selectClass}>
              <option value="">Choose an incident</option>
              {others.map((r) => (
                <option key={r.id} value={r.id}>
                  {severityLabel(r.severity)} {r.title || r.id} ({r.organization}, {r.state})
                </option>
              ))}
            </select>
          </label>
        )}
      </>
    )
  } else if (open.status === 'error' || mitigated.status === 'error') {
    const retry = () => {
      void open.refetch()
      void mitigated.refetch()
    }
    body = <ReadFailed what="The open and mitigated incidents" error={open.status === 'error' ? open.error : mitigated.error} onRetry={retry} />
  } else if (open.fetchStatus === 'paused' || mitigated.fetchStatus === 'paused') {
    body = <Waiting what="the open and mitigated incidents" />
  } else {
    body = <Loading what="the open and mitigated incidents" />
  }
  return (
    <ActionDialog id="ops-merge" title="Merge the incident" action="Merge" ready={target !== ''} run={() => run(target)} onClose={onClose}>
      {body}
      <p className="mt-2 text-xs text-[var(--color-text-dim)]">The signals move to the chosen incident, and this one points to it.</p>
    </ActionDialog>
  )
}
