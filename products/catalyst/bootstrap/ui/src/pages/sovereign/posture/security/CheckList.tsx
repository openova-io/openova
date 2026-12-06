/**
 * CheckList — the checks of some axes of the compliance model, counted over
 * the scope by route R2, and the drawer of one check: the workloads whose
 * finding of it fails, from route R3 (CMP-093). Shared by Hardening and
 * Network and secrets.
 *
 * R2 and R3 sum every region of the request, or read the one region= names
 * (CMP-150). A count is a number only when a result of the check is measured
 * in the scope; else it reads n/a with the reason. A check that a region's
 * model does not hold says which regions its figure speaks for.
 */
import { colsOf, type PostureState } from '../state'
import { errorSentence, workloadId, type CheckRow, type FindingRow } from '../api'
import type { Hub } from '../PostureLayout'
import { DataTable } from '../kit/DataTable'
import { Drawer } from '../kit/Drawer'
import type { Column } from '../kit/table'
import { measured, useFailing } from './reads'
import { NA } from './VulnerabilitiesView'

const notMeasured = (r: CheckRow) => `no result of this check is measured in this scope: ${r.counts.notMeasured} not measured`

const counted = (id: string, label: string, f: (r: CheckRow) => number): Column<CheckRow> => ({
  id,
  label,
  value: (r) => (measured(r.counts) ? f(r) : null),
  render: (r) => (measured(r.counts) ? f(r) : <NA reason={notMeasured(r)} />),
})

/** Which regions the figure of a check speaks for: every region in view, or some with the others not known. */
function speaksForText(r: CheckRow): string {
  const sf = r.speaksFor
  if (!sf) return 'every region in view'
  return `${sf.regions} of ${sf.of} regions; not known: ${sf.notHeld.map((n) => `${n.cluster} (${n.reason})`).join(', ')}`
}

const CHECK_COLUMNS: Column<CheckRow>[] = [
  { id: 'check', label: 'Check', value: (r) => r.title || r.id },
  { id: 'severity', label: 'Severity', value: (r) => r.severity || null },
  counted('fail', 'Failing', (r) => r.counts.fail),
  counted('pass', 'Passing', (r) => r.counts.pass),
  { id: 'notMeasured', label: 'Not measured', value: (r) => r.counts.notMeasured },
  { id: 'mode', label: 'Mode', value: (r) => r.mode, render: (r) => r.mode ?? <NA reason={r.modeReason || 'the mode is not known'} /> },
  { id: 'regions', label: 'Regions', value: speaksForText },
]

/** The table of the checks; a row opens its failing workloads (open=<check>). */
export function CheckTable({ testId, rows, read, s, go, empty }: { testId: string; rows: CheckRow[]; read: boolean; s: PostureState; go: Hub['go']; empty: string }) {
  return (
    <DataTable
      testId={testId}
      rows={rows}
      columns={CHECK_COLUMNS}
      rowKey={(r) => r.id}
      sort={s.sort}
      group={s.group}
      cols={colsOf(s)}
      onTable={(c) => go(c)}
      onRow={(r) => go({ open: r.id })}
      exportName={testId}
      empty={read ? empty : 'Reading the checks…'}
    />
  )
}

const subjectName = (f: FindingRow) => `${f.subject.kind} ${f.subject.namespace || '_'}/${f.subject.name}`

/** The failing findings of one check as a table: subject, region, what was found, when. */
export function FailingTable({ testId, rows }: { testId: string; rows: FindingRow[] }) {
  return (
    <table data-testid={testId} className="w-full text-xs">
      <thead>
        <tr className="text-left">
          <th>Workload</th>
          <th>Region</th>
          <th>What was found</th>
          <th>Observed</th>
        </tr>
      </thead>
      <tbody>
        {rows.map((f) => (
          <tr key={workloadId(f.subject)} data-testid={`${testId}-row`} data-key={workloadId(f.subject)}>
            <td>{subjectName(f)}</td>
            <td>{f.subject.cluster}</td>
            <td>{f.message || '—'}</td>
            <td>{f.observedAt ?? <NA reason="no finding gave the result" />}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}

/** The drawer of the check open= names: its failing workloads over the scope, read when it opens; read and error are of the read of the rows (R2). */
export function CheckDrawer({ hub, rows, read, error }: { hub: Hub; rows: CheckRow[]; read: boolean; error: string }) {
  const { sov, state: s, scope, region, go } = hub
  const check = rows.find((r) => r.id === s.open)
  const failing = useFailing(sov, scope, region, check && measured(check.counts) ? check.id : '')
  if (!s.open) return null
  return (
    <Drawer title={check ? check.title || check.id : s.open} onClose={() => go({ open: '' })}>
      {!check ? (
        <p data-testid="posture-check-gone" className="text-xs">{error || (read ? 'This check is not in this view.' : 'Reading the checks…')}</p>
      ) : !measured(check.counts) ? (
        <p data-testid="posture-check-not-measured" className="text-xs">Not known: {notMeasured(check)}.</p>
      ) : failing.error ? (
        <p data-testid="posture-check-error" className="text-xs">{errorSentence(failing.error)}</p>
      ) : !failing.data ? (
        <p className="text-xs">Reading the failing workloads…</p>
      ) : failing.data.length === 0 ? (
        <p data-testid="posture-check-none" className="text-xs">No workload of this scope fails this check.</p>
      ) : (
        <>
          <p className="mb-2 text-xs">{check.remediation ? `Fix: ${check.remediation}` : 'No fix text in the model.'}</p>
          <FailingTable testId="posture-check-failing" rows={failing.data} />
        </>
      )}
    </Drawer>
  )
}
