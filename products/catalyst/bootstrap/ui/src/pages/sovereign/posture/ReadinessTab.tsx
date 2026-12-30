/**
 * ReadinessTab — screen S3 of the posture hub (CMP-052): which control fails
 * most, and where.
 *
 * Tiles: checks failing (a filter), subjects failing, subjects in view. Left,
 * the axes of the group `run` (Build and run) with their value: an axis
 * selects its checks (axis=). Right, one row per check: pass rate, fail,
 * pass, n/a, waived, exempt, not measured, weight, mode and fix. A check
 * opens the drawer (open=<check>) with its failing subjects and what was
 * found on each; a subject opens it in the hub (wl=), and offers "Request
 * waiver" (CMP-082) unless a pending or active waiver holds it.
 */
import { useState } from 'react'
import { colsOf, toggleTile, type PostureState } from './state'
import { errorSentence, useChecks, useFindings, usePosture, workloadId, type CheckRow, type Counts } from './api'
import type { Hub } from './PostureLayout'
import { policyFor, useWaiverModel } from './decisions'
import { RequestWaiverDialog, WaiverAction, type WaiverTarget } from './RequestWaiverDialog'
import { DataTable } from './kit/DataTable'
import { Drawer } from './kit/Drawer'
import { ScoreCell } from './kit/ScoreCell'
import { Tile, Tiles } from './kit/Tile'
import type { Column } from './kit/table'

/** The group of the model whose axes Readiness lists: run (Build and run); the axes of the group security are not listed here. */
const READINESS_GROUP = 'run'

const COUNT_OF: Record<string, keyof Counts> = { pass: 'pass', fail: 'fail', warn: 'warn', na: 'na', waived: 'waived', exempt: 'exempt', 'not-measured': 'notMeasured' }

/** The checks the table lists: those of the axis selected, else of every axis of the group; then the filters. */
function keptChecks(cs: CheckRow[], axes: string[], s: PostureState): CheckRow[] {
  return cs.filter(
    (c) =>
      (s.axis ? c.axis === s.axis : axes.includes(c.axis)) &&
      (s.tile !== 'failing' || c.counts.fail > 0) &&
      (!s.owner || c.ownerSide === s.owner) &&
      (!s.result || c.counts[COUNT_OF[s.result] ?? 'fail'] > 0),
  )
}

const COLUMNS: Column<CheckRow>[] = [
  { id: 'check', label: 'Check', value: (c) => c.title || c.id },
  { id: 'axis', label: 'Axis', value: (c) => c.axis },
  { id: 'passRate', label: 'Pass rate', value: (c) => c.passRate, render: (c) => <ScoreCell value={c.passRate} reason="no pass, fail or warn" /> },
  { id: 'fail', label: 'Fail', value: (c) => c.counts.fail },
  { id: 'pass', label: 'Pass', value: (c) => c.counts.pass },
  { id: 'na', label: 'n/a', value: (c) => c.counts.na },
  { id: 'waived', label: 'Waived', value: (c) => c.counts.waived },
  { id: 'exempt', label: 'Exempt', value: (c) => c.counts.exempt },
  { id: 'notMeasured', label: 'Not measured', value: (c) => c.counts.notMeasured },
  { id: 'weight', label: 'Weight', value: (c) => c.weight },
  { id: 'mode', label: 'Mode', value: (c) => c.mode },
  { id: 'fix', label: 'Fix', value: (c) => c.remediation || null },
]

export function ReadinessTab({ hub }: { hub: Hub }) {
  const { sov, state: s, scope, region, go } = hub
  const posture = usePosture(sov, scope, region)
  const checks = useChecks(sov, scope, region)
  const failing = useFindings(sov, scope, region, { check: s.open, result: 'fail' }, !!s.open)
  const model = useWaiverModel(sov)
  const [asking, setAsking] = useState<WaiverTarget | null>(null)
  if (posture.error) return <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(posture.error)}</p>
  const p = posture.data
  const axes = (p?.axes ?? []).filter((a) => a.group === READINESS_GROUP)
  const rows = keptChecks(checks.data ?? [], axes.map((a) => a.id), s)
  const opened = (checks.data ?? []).find((c) => c.id === s.open)
  return (
    <div data-testid="posture-readiness">
      <Tiles>
        <Tile
          id="checks-failing"
          label="Checks failing"
          value={checks.error ? null : checks.data && rows.filter((c) => c.counts.fail > 0).length}
          reason={checks.error ? errorSentence(checks.error) : undefined}
          active={s.tile === 'failing'}
          onToggle={() => go(toggleTile(s, 'failing'))}
        />
        <Tile id="subjects-failing" label="Subjects failing" value={p?.subjectsFailing} />
        <Tile id="subjects" label="Subjects in view" value={p?.subjects} />
      </Tiles>
      <div className="grid gap-4 md:grid-cols-[14rem_1fr]">
        <ul data-testid="posture-readiness-axes" className="space-y-1 text-xs">
          {axes.map((a) => (
            <li key={a.id}>
              <button type="button" aria-pressed={s.axis === a.id} data-testid={`posture-readiness-axis-${a.id}`} onClick={() => go({ axis: s.axis === a.id ? '' : a.id })} className="w-full text-left">
                <span className="mr-2 font-medium">{a.title || a.id}</span>
                <ScoreCell value={a.value} level={a.level} reason={a.reason} />
              </button>
            </li>
          ))}
        </ul>
        <DataTable
          testId="posture-readiness-checks"
          rows={rows}
          columns={COLUMNS}
          rowKey={(c) => c.id}
          sort={s.sort}
          group={s.group}
          cols={colsOf(s)}
          onTable={(c) => go(c)}
          onRow={(c) => go({ open: c.id })}
          exportName="posture-readiness-checks"
          empty={checks.data ? 'No check of this view matches the filters.' : 'Reading the checks…'}
        />
      </div>
      {s.open ? (
        <Drawer title={`${opened?.title || s.open}: failing subjects`} onClose={() => go({ open: '' })}>
          {failing.error ? (
            <p className="text-xs">{errorSentence(failing.error)}</p>
          ) : !failing.data ? (
            <p className="text-xs">Reading the failing subjects…</p>
          ) : failing.data.items.length === 0 ? (
            <p data-testid="posture-failing-none" className="text-xs">No subject of this scope fails the check.</p>
          ) : (
            <ul className="space-y-2 text-xs">
              {failing.data.items.map((f) => (
                <li key={workloadId(f.subject)}>
                  <div data-testid="posture-failing-subject">
                    <button type="button" onClick={() => go({ wl: workloadId(f.subject), open: '' }, 'overview')} className="font-medium underline">
                      {f.subject.kind} {f.subject.namespace}/{f.subject.name}
                    </button>
                    <span className="block text-[var(--color-text-dim)]">{f.message || 'no message'}</span>
                  </div>
                  <div data-testid="posture-failing-waiver">
                    <WaiverAction
                      f={f}
                      policy={policyFor(model)}
                      onAsk={() => setAsking({ check: f.check, title: opened?.title ?? '', subject: f.subject, organization: f.organization })}
                      onOpen={(name) => go({ view: '', tile: '', check: '', axis: '', sort: '', group: '', cols: '', open: name }, 'decisions')}
                    />
                  </div>
                </li>
              ))}
              {failing.data.nextCursor ? (
                <li data-testid="posture-failing-more" className="text-[var(--color-text-dim)]">
                  The first {failing.data.items.length}{opened ? ` of ${opened.counts.fail}` : ''} subjects that fail; narrow the scope to see the rest.
                </li>
              ) : null}
            </ul>
          )}
        </Drawer>
      ) : null}
      {asking ? <RequestWaiverDialog sov={sov} target={asking} onClose={() => setAsking(null)} /> : null}
    </div>
  )
}
