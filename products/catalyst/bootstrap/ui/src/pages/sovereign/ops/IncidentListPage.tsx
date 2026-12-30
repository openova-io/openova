/**
 * IncidentListPage.tsx — /ops (AIP-228): the incidents of the session's
 * Organization (every Organization for a sovereign-admin), the newest first,
 * narrowed by state. A row opens the incident.
 */

import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { LIST_LIMIT, severityLabel, useIncidents, when } from './ops.api'
import { NotRead, Table, cell, rowClass, selectClass } from './parts'
import { OpsLayout } from './OpsLayout'

const STATES: { value: string; label: string }[] = [
  { value: 'open', label: 'Open' },
  { value: 'mitigated', label: 'Mitigated' },
  { value: 'resolved', label: 'Resolved' },
  { value: '', label: 'Every state' },
]

export function IncidentListPage() {
  const [state, setState] = useState('open')
  const q = useIncidents(state)
  // The rows of the last read that succeeded; a later failed read keeps them with the stale line.
  const rows = q.data !== undefined && q.data.length > 0 ? q.data : null

  let body
  if (q.status === 'success' && q.data.length === 0) {
    // Only a read that succeeded says there is none.
    body = (
      <p data-testid="ops-incidents-empty" className="text-sm text-[var(--color-text-dim)]">
        {state === '' ? 'There is no incident.' : `There is no ${state} incident.`}
      </p>
    )
  } else if (rows === null) {
    body = <NotRead what="the incidents" read={q} onRetry={() => void q.refetch()} />
  } else {
    body = (
      <Table testid="ops-incidents" head={['Severity', 'Incident', 'State', 'Organization', 'Opened', 'By']}>
        {rows.map((r) => (
          <tr key={r.id} data-testid={`ops-incident-row-${r.id}`} className={rowClass}>
            <td className={cell}>{severityLabel(r.severity)}</td>
            <td className={cell}>
              <Link to="/ops/incidents/$id" params={{ id: r.id }} data-testid={`ops-incident-link-${r.id}`} className="text-[var(--color-accent)] hover:underline">
                {r.title || r.id}
              </Link>
              {r.parentId ? <span className="ml-2 text-xs text-[var(--color-text-dim)]">merged into {r.parentId}</span> : null}
            </td>
            <td className={cell}>{r.state}</td>
            <td className={cell}>{r.organization}</td>
            <td className={cell}>{when(r.openedAt)}</td>
            <td className={cell}>{r.openedBy}</td>
          </tr>
        ))}
      </Table>
    )
  }

  return (
    <OpsLayout tab="incidents">
      <label className="mb-3 flex items-center gap-2 text-sm">
        State
        <select data-testid="ops-incidents-state" value={state} onChange={(e) => setState(e.target.value)} className={selectClass}>
          {STATES.map((s) => (
            <option key={s.value} value={s.value}>
              {s.label}
            </option>
          ))}
        </select>
      </label>
      {q.isError && rows !== null ? (
        <p data-testid="ops-incidents-stale" className="mb-2 text-sm text-[var(--color-text)]">
          The list could not be read again and may be out of date.
        </p>
      ) : null}
      {rows !== null && rows.length >= LIST_LIMIT ? (
        <p data-testid="ops-incidents-bound" className="mb-2 text-sm text-[var(--color-text-dim)]">
          Showing the newest {LIST_LIMIT} incidents; an older one is not listed.
        </p>
      ) : null}
      {body}
    </OpsLayout>
  )
}
