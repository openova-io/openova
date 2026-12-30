/**
 * FrameworkDetail — screen S9 of the posture hub (CMP-123) for one framework,
 * route /posture/frameworks/$fid, and the figures the list of the frameworks
 * (FrameworksTab) shares with it. The reads are in frameworks.ts.
 *
 * Every figure is route R15's: a value, none when the framework lists no
 * control the platform assesses, n/a with the reason when the route gives
 * one, when the view is of another cluster or when the read failed, and …
 * while it is read. The screen computes no score. A draft the route returns
 * (to a sovereign-admin only) is marked.
 *
 * A control opens (open=<control>) its checks with their counts from R15 and
 * the workloads of each that fail or warn, read from route R3 on the same
 * cluster: a mapped control fails on either result.
 *
 * A framework the route answered for exports (route R17, CMP-125) as the OSCAL
 * assessment-results document of the same scope and drafts, saved as served.
 */
import { useState, type ReactNode } from 'react'
import { ORGANIZATION_HUB } from '@/lib/liveStream'
import { errorSentence } from './api'
import type { Hub } from './PostureLayout'
import { DataTable } from './kit/DataTable'
import { Drawer } from './kit/Drawer'
import { ScoreCell } from './kit/ScoreCell'
import { Tile, Tiles } from './kit/Tile'
import type { Column } from './kit/table'
import { colsOf } from './state'
import { FailingTable } from './security/CheckList'
import type { FrameworkRow } from './security/reads'
import { NA } from './security/VulnerabilitiesView'
import { LEAVE, oscalResults, ROUTE, typeText, useFailOrWarn, useFramework, useWhere, type FrameworkAnswer, type FrameworkCheck, type FrameworkControl, type Where } from './frameworks'

const dim = 'text-[var(--color-text-dim)]'

/** Why the control counts of a framework say nothing ('' when they count its controls): its report has no result, or it lists no control the platform assesses. */
function reasonOf(row: FrameworkRow): string {
  if (row.reason) return `${row.reason}.`
  if (row.controls.pass + row.controls.fail + row.controls.notMeasured > 0) return ''
  return `The framework lists no control that the platform assesses${row.notAssessed ? `: its ${row.notAssessed} controls are not assessed` : ''}.`
}

interface Figure {
  value: number | null | undefined
  reason: string
  text?: ReactNode
}

/** A count of controls: the route's number; none when the framework lists no assessed control; n/a with the reason when not known or not read; … while read. */
function countOf(row: FrameworkRow | undefined, why: string, n: (r: FrameworkRow) => number): Figure {
  if (why) return { value: null, reason: why }
  if (!row) return { value: undefined, reason: '' }
  const reason = reasonOf(row)
  if (!reason) return { value: n(row), reason: '' }
  return { value: null, reason, text: row.reason ? undefined : 'none' }
}

function coverageOf(row: FrameworkRow | undefined, why: string): Figure {
  if (why) return { value: null, reason: why }
  if (!row) return { value: undefined, reason: '' }
  if (row.coverage === null) return { value: null, reason: reasonOf(row) || 'The route gives no coverage.' }
  return { value: row.coverage, reason: '', text: `${row.coverage}%` }
}

/** The tiles of a framework: controls passing, failing, not measured, and the coverage, as R15 gives them; why: the view has no answer (not known or the read failed). */
export function FrameworkTiles({ id, row, why }: { id: string; row?: FrameworkRow; why: string }) {
  const tiles: Array<[string, string, Figure, string]> = [
    ['pass', 'Controls passing', countOf(row, why, (r) => r.controls.pass), ''],
    ['fail', 'Controls failing', countOf(row, why, (r) => r.controls.fail), ''],
    ['not-measured', 'Controls not measured', countOf(row, why, (r) => r.controls.notMeasured), ''],
    ['coverage', 'Coverage', coverageOf(row, why), 'of the controls listed, the share judged'],
  ]
  return (
    <Tiles>
      {tiles.map(([t, label, f, hint]) => (
        <Tile key={t} id={`fw-${id}-${t}`} label={label} value={f.value} reason={f.reason} hint={hint || undefined}>
          {f.text}
        </Tile>
      ))}
    </Tiles>
  )
}

/** The score of a framework as R15 gives it. */
export function ScoreLine({ row, why }: { row?: FrameworkRow; why: string }) {
  const value = why ? null : row?.score
  const reason = why || (row ? reasonOf(row) || `No control of the framework is judged in this scope: ${row.controls.notMeasured} not measured.` : '')
  return (
    <p className="mb-1 text-xs">
      Score <ScoreCell testId="posture-fw-score" value={value} reason={reason} />
    </p>
  )
}

/** The controls of the framework the platform does not assess. */
export function NotAssessedLine({ row, why }: { row?: FrameworkRow; why: string }) {
  const text = why
    ? `Controls not assessed: n/a — ${why}`
    : !row
      ? 'Controls not assessed: …'
      : row.reason
        ? `Controls not assessed: not known — ${row.reason}.`
        : row.notAssessed === 0
          ? 'Controls not assessed: none — the platform assesses every control of the framework.'
          : `Controls not assessed by the platform: ${row.notAssessed}.`
  return <p data-testid="posture-fw-not-assessed" className={`mb-2 text-xs ${dim}`}>{text}</p>
}

export function DraftMark({ draft }: { draft?: boolean }) {
  return draft ? (
    <span data-testid="posture-fw-draft" className="ml-2 rounded border border-[var(--color-border)] px-1.5 text-xs font-normal text-[var(--color-warn,#b45309)]">
      Draft mapping, not reviewed
    </span>
  ) : null
}

/** The cluster R15 reads, each other region of the Sovereign not known, and why drafts are not asked for. */
export function WhereLines({ where }: { where: Where }) {
  return (
    <>
      {where.draftsNote ? <p data-testid="posture-fw-drafts-note" className={`text-xs ${dim}`}>{where.draftsNote}</p> : null}
      {where.cluster && !where.gap ? (
        <p data-testid="posture-fw-cluster" className={`text-xs ${dim}`}>Frameworks judged on the cluster {where.cluster}: {ROUTE} reads that cluster only.</p>
      ) : null}
      {where.others.map((o) => (
        <p key={o.cluster} data-testid="posture-fw-other-region" className={`text-xs ${dim}`}>
          <span className="font-medium">{o.cluster}</span>: {o.sentence}
        </p>
      ))}
    </>
  )
}

const unmeasured = (k: FrameworkCheck) => k.pass + k.fail === 0

/** The status of a control: a mark only for a judged result; not-measured is n/a with the checks that have no result. */
function Status({ c }: { c: FrameworkControl }) {
  if (c.status === 'pass') return <span className="text-[var(--color-ok,#15803d)]"><span data-mark="pass" aria-hidden="true">✓</span> pass</span>
  if (c.status === 'fail') return <span className="text-[var(--color-danger,#b91c1c)]"><span data-mark="fail" aria-hidden="true">✗</span> fail</span>
  const none = c.checks.filter(unmeasured).map((k) => k.id)
  return <NA reason={none.length ? `No result of ${none.join(', ')} is measured in this scope.` : `The control is ${c.status}.`} />
}

const NATIVE_CHECKS = 'none — the benchmark report judges it'

const COLUMNS: Column<FrameworkControl>[] = [
  { id: 'control', label: 'Control', value: (c) => c.id },
  { id: 'title', label: 'Title', value: (c) => c.title },
  { id: 'status', label: 'Status', value: (c) => c.status, render: (c) => <Status c={c} /> },
  { id: 'checks', label: 'Checks', value: (c) => (c.checks.length ? c.checks.map((k) => k.id).join(', ') : NATIVE_CHECKS) },
  {
    id: 'failing',
    label: 'Failing subjects',
    value: (c) => (c.checks.length ? c.checks.map((k) => `${k.id}: ${unmeasured(k) ? 'n/a' : k.fail}`).join(', ') : null),
    render: (c) =>
      c.checks.length ? (
        <span>
          {c.checks.map((k, i) => (
            <span key={k.id} data-check={k.id}>
              {i ? ', ' : ''}
              {k.id}: {unmeasured(k) ? <NA reason={`No result of ${k.id} is measured in this scope: ${k.notMeasured} not measured.`} /> : k.fail}
            </span>
          ))}
        </span>
      ) : (
        <NA reason="A control of a benchmark report names no workload." />
      ),
  },
]

export function FrameworkDetail({ hub }: { hub: Hub }) {
  const { sov, scope, fid, state: s, go } = hub
  const where = useWhere(hub)
  const q = useFramework(sov, scope, fid, where.drafts, where.ready)
  const failed = q.error ? errorSentence(q.error) : ''
  const why = where.gap || failed
  const row = why ? undefined : q.data?.framework
  return (
    <div data-testid="posture-fw-detail" data-id={fid}>
      <button type="button" data-testid="posture-fw-back" onClick={() => go(LEAVE, 'frameworks', '')} className={`mb-2 text-xs ${dim}`}>
        ‹ All frameworks
      </button>
      <h2 data-testid="posture-fw-title" className="text-base font-semibold text-[var(--color-text-strong)]">
        {row?.title ?? fid}
        <DraftMark draft={row?.draft} />
      </h2>
      {row ? <p className={`text-xs ${dim}`}>{typeText(row)}</p> : null}
      <WhereLines where={where} />
      {where.gap ? (
        <p data-testid="posture-fw-unknown" className={`text-sm ${dim}`}>{where.gap}</p>
      ) : failed ? (
        <p data-testid="posture-error" className={`text-sm ${dim}`}>{failed}</p>
      ) : !row ? (
        <p data-testid="posture-fw-loading" className="text-sm">Reading the framework {fid}…</p>
      ) : null}
      <FrameworkTiles id={fid} row={row} why={why} />
      <ScoreLine row={row} why={why} />
      <NotAssessedLine row={row} why={why} />
      {/* No route of an Organization serves the export (R17, CMP-141): its hub offers none. */}
      {row && sov !== ORGANIZATION_HUB ? <OSCALExport key={`${fid}\u0000${hub.scope?.scope ?? ''}\u0000${hub.scope?.id ?? ''}\u0000${where.drafts}`} hub={hub} drafts={where.drafts} /> : null}
      {row && q.data ? (
        row.reason ? (
          <p data-testid="posture-fw-controls-unknown" className={`text-sm ${dim}`}>Not known: {row.reason}.</p>
        ) : (
          <DataTable
            testId="posture-fw-controls"
            rows={q.data.controls}
            columns={COLUMNS}
            rowKey={(c) => c.id}
            sort={s.sort}
            group={s.group}
            cols={colsOf(s)}
            onTable={(c) => go(c)}
            onRow={(c) => go({ open: c.id })}
            exportName={`framework-${fid}`}
            empty="The framework lists no control that the platform assesses."
          />
        )
      ) : null}
      <ControlDrawer hub={hub} answer={row ? q.data : undefined} why={why} cluster={where.cluster} />
    </div>
  )
}

/** Saves text as the file name.json; false when the browser has no object URLs to save it with. */
function saveJSON(name: string, text: string): boolean {
  if (typeof URL.createObjectURL !== 'function') return false
  const a = document.createElement('a')
  a.href = URL.createObjectURL(new Blob([text], { type: 'application/json' }))
  a.download = `${name}.json`
  a.click()
  URL.revokeObjectURL(a.href)
  return true
}

/**
 * Route R17: saves the framework judged over the scope of the view as an OSCAL
 * assessment-results document, the bytes the route writes, and says why when the
 * export fails. The parent keys it by the framework, the scope and the drafts, so
 * that a sentence never outlives the view it was written for.
 */
function OSCALExport({ hub, drafts }: { hub: Hub; drafts: boolean }) {
  const { sov, scope, fid } = hub
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const save = async () => {
    setBusy(true)
    setFailed('')
    try {
      if (!saveJSON(`assessment-results-${fid}`, await oscalResults(sov, scope, fid, drafts))) {
        setFailed(`The OSCAL export of ${fid} was read, but this browser cannot save a file.`)
      }
    } catch (e) {
      setFailed(`The OSCAL export of ${fid} failed. ${errorSentence(e)}`)
    } finally {
      setBusy(false)
    }
  }
  return (
    <p className="mb-2 text-xs">
      <button type="button" data-testid="posture-fw-oscal" disabled={busy} onClick={() => void save()} className="rounded border border-[var(--color-border)] px-2 py-0.5">
        {busy ? 'Exporting the OSCAL assessment results…' : 'Export as OSCAL assessment results'}
      </button>
      {failed ? <span data-testid="posture-fw-oscal-error" className={`ml-2 ${dim}`}>{failed}</span> : null}
    </p>
  )
}

/** The control open= names: its checks with their counts and the workloads that fail or warn on each; a benchmark control names none. */
function ControlDrawer({ hub, answer, why, cluster }: { hub: Hub; answer?: FrameworkAnswer; why: string; cluster: string }) {
  const { state: s, fid, go } = hub
  if (!s.open) return null
  const c = answer?.controls.find((x) => x.id === s.open)
  return (
    <Drawer title={c ? `${c.id} ${c.title}` : s.open} onClose={() => go({ open: '' })}>
      {why ? (
        <p data-testid="posture-fw-drawer-unknown" className={`text-sm ${dim}`}>{why}</p>
      ) : !answer ? (
        <p className="text-sm">Reading the framework {fid}…</p>
      ) : !c ? (
        <p data-testid="posture-fw-drawer-none" className="text-sm">The framework {fid} has no control {s.open} in this scope.</p>
      ) : (
        <>
          <p data-testid="posture-fw-drawer-status" className="mb-2 text-sm">
            Status: <Status c={c} />
          </p>
          {answer.framework.type === 'native' ? (
            <p data-testid="posture-fw-native" className={`text-sm ${dim}`}>
              The scanner&apos;s benchmark report of the cluster {cluster} judges this control: it names no check of the compliance model and no workload.
            </p>
          ) : (
            c.checks.map((k) => <CheckEvidence key={k.id} hub={hub} cluster={cluster} check={k} />)
          )}
        </>
      )}
    </Drawer>
  )
}

/** One check of a control: the counts of R15, and from R3 the workloads that fail or warn on it. */
function CheckEvidence({ hub, cluster, check: k }: { hub: Hub; cluster: string; check: FrameworkCheck }) {
  const read = useFailOrWarn(hub.sov, hub.scope, cluster, !unmeasured(k) && k.fail > 0 ? k.id : '')
  const rows = read.data
  return (
    <section data-testid="posture-fw-check" data-id={k.id} className="mb-3">
      <h4 className="text-sm font-semibold">{k.id}</h4>
      <p data-testid="posture-fw-check-counts" className={`text-xs ${dim}`}>
        {unmeasured(k)
          ? `Not known: no result of ${k.id} is measured in this scope: ${k.notMeasured} not measured.`
          : `${k.fail} fail or warn, ${k.pass} pass, ${k.notMeasured} not measured.`}
      </p>
      {unmeasured(k) ? null : k.fail === 0 ? (
        <p data-testid="posture-fw-check-none" className="text-xs">No workload of this scope fails or warns on {k.id}.</p>
      ) : read.error ? (
        <p data-testid="posture-fw-check-error" className={`text-xs ${dim}`}>{errorSentence(read.error)}</p>
      ) : !rows ? (
        <p className="text-xs">Reading the workloads that fail or warn…</p>
      ) : rows.fail.length + rows.warn.length === 0 ? (
        <p data-testid="posture-fw-check-none" className="text-xs">The findings route names no workload of this scope that fails or warns on {k.id}.</p>
      ) : (
        <>
          {rows.fail.length ? (
            <>
              <p className="mt-1 text-xs font-medium">Fail</p>
              <FailingTable testId="posture-fw-fail" rows={rows.fail} />
            </>
          ) : null}
          {rows.warn.length ? (
            <>
              <p className="mt-1 text-xs font-medium">Warn</p>
              <FailingTable testId="posture-fw-warn" rows={rows.warn} />
            </>
          ) : null}
        </>
      )}
    </section>
  )
}
