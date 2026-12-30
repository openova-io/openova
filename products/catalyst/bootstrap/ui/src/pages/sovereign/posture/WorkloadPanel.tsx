/**
 * WorkloadPanel — screen S2 of the posture hub (CMP-052), the hub narrowed
 * to one workload (wl=): why the workload scores what it scores.
 *
 * Tiles: score and level, checks failing, waived, not measured. One row per
 * check of the model (route R5), joined with the check's weight, mandatory
 * flag, mode and source (route R2 on the workload's scope). A row opens the
 * drawer (open=<check>) with what was found, the evidence object and the fix.
 *
 * A failing row offers "Request waiver" (CMP-082), unless a pending or active
 * waiver holds it, which the row names (read from the workload's own region
 * by R5) and opens in Decisions, or the compliance model makes the check not
 * waivable.
 *
 * A failing or warning row also offers "Request fix" (CMP-085), a
 * remediation request with the day the fix is due, unless an open or
 * overdue request holds the check, which the row names with its due day and
 * opens in Decisions.
 */
import { useState } from 'react'
import { Link } from '@tanstack/react-router'
import { colsOf } from './state'
import { errorSentence, useChecks, useSubject, type CheckRow, type DecisionRow, type FindingRow } from './api'
import type { Hub } from './PostureLayout'
import { fixOf, fixText, policyFor, useWaiverModel, waiverText, type PolicyAnswer } from './decisions'
import { DataTable } from './kit/DataTable'
import { Drawer } from './kit/Drawer'
import { Tile, Tiles } from './kit/Tile'
import type { Column } from './kit/table'
import { RequestWaiverDialog, WaiverAction, type WaiverTarget } from './RequestWaiverDialog'
import { FixAction, RequestFixDialog, type FixTarget } from './RequestFixDialog'

const owner = (side: string) => (side === 'sovereign' ? 'sovereign-admin' : 'Organization')

export function WorkloadPanel({ hub }: { hub: Hub }) {
  const { sov, state: s, scope, region, go } = hub
  const detail = useSubject(sov, s.wl)
  const checks = useChecks(sov, scope, region)
  const model = useWaiverModel(sov)
  const [asking, setAsking] = useState<WaiverTarget | null>(null)
  const [fixing, setFixing] = useState<FixTarget | null>(null)
  const byId = new Map((checks.data ?? []).map((c) => [c.id, c]))
  const d = detail.data
  if (detail.error) return <p data-testid="posture-workload-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(detail.error)}</p>
  if (!d) return <p className="text-sm text-[var(--color-text-dim)]">Reading the workload…</p>
  const count = (r: string) => d.findings.filter((f) => f.result === r).length
  const rows = d.findings.filter((f) => (!s.result || f.result === s.result) && (!s.owner || f.ownerSide === s.owner))
  const opened = d.findings.find((f) => f.check === s.open)
  const sub = d.subject
  const waiver: WaiverCell = {
    policy: policyFor(model),
    onAsk: (f) => setAsking({ check: f.check, title: byId.get(f.check)?.title ?? '', subject: sub.subject, organization: sub.organization }),
    onOpen: (name) => go({ view: '', tile: '', check: '', sort: '', group: '', cols: '', open: name }, 'decisions'),
    decisions: d.decisions ?? [],
    onFix: (f) =>
      setFixing({ check: f.check, title: byId.get(f.check)?.title ?? '', found: f.message, fix: f.remediation, subject: sub.subject, organization: sub.organization }),
  }
  return (
    <div data-testid="posture-workload" data-wl={s.wl}>
      <p className="mb-2 text-sm text-[var(--color-text)]">
        {sub.subject.kind} {sub.subject.namespace}/{sub.subject.name} · Organization {sub.organization || 'none'} · Application {sub.application || 'none'} · exposure {sub.exposure}
      </p>
      <Tiles>
        <Tile id="score" label="Score and level" value={sub.score} reason="No check of this workload has a result." hint={`${sub.level ? `level ${sub.level}` : ''}${sub.capped ? ', capped: a mandatory check fails' : ''}`} />
        <Tile id="failing" label="Checks failing" value={count('fail')} />
        <Tile id="waived" label="Waived" value={count('waived')} />
        <Tile id="not-measured" label="Not measured" value={count('not-measured')} />
      </Tiles>
      <DataTable
        testId="posture-checks-of-workload"
        rows={rows}
        columns={checkColumns(byId, waiver)}
        rowKey={(f) => f.check}
        sort={s.sort}
        group={s.group}
        cols={colsOf(s)}
        onTable={(c) => go(c)}
        onRow={(f) => go({ open: f.check })}
        exportName="posture-workload-checks"
        empty="No check of the model matches the filters."
      />
      {opened ? (
        <Drawer title={byId.get(opened.check)?.title || opened.check} onClose={() => go({ open: '' })}>
          <FindingDetail f={opened} />
        </Drawer>
      ) : null}
      {asking ? <RequestWaiverDialog sov={sov} target={asking} onClose={() => setAsking(null)} /> : null}
      {fixing ? <RequestFixDialog sov={sov} target={fixing} onClose={() => setFixing(null)} /> : null}
    </div>
  )
}

/**
 * The waiver and fix cells of the rows: the model that judges a waiver, the
 * dialogs a failing row opens, the decisions R5 lists for the workload, the
 * decision a held row opens.
 */
interface WaiverCell {
  policy: PolicyAnswer | undefined
  onAsk: (f: FindingRow) => void
  onOpen: (name: string) => void
  decisions: DecisionRow[]
  onFix: (f: FindingRow) => void
}

function checkColumns(byId: Map<string, CheckRow>, w: WaiverCell): Column<FindingRow>[] {
  return [
    { id: 'check', label: 'Check', value: (f) => byId.get(f.check)?.title || f.check },
    { id: 'result', label: 'Result', value: (f) => f.result },
    { id: 'found', label: 'What was found', value: (f) => f.message || null },
    { id: 'fix', label: 'Fix', value: (f) => f.remediation || null },
    { id: 'weight', label: 'Weight', value: (f) => byId.get(f.check)?.weight ?? null },
    { id: 'mandatory', label: 'Mandatory', value: (f) => (byId.has(f.check) ? (byId.get(f.check)?.mandatory ? 'yes' : 'no') : null) },
    { id: 'mode', label: 'Mode', value: (f) => byId.get(f.check)?.mode ?? null },
    { id: 'source', label: 'Source', value: (f) => byId.get(f.check)?.source ?? null },
    { id: 'owner', label: 'Who fixes', value: (f) => owner(f.ownerSide) },
    { id: 'waiver', label: 'Waiver', value: (f) => waiverText(f, w.policy), render: (f) => <WaiverAction f={f} policy={w.policy} onAsk={() => w.onAsk(f)} onOpen={w.onOpen} /> },
    {
      id: 'request',
      label: 'Fix request',
      value: (f) => fixText(f, fixOf(w.decisions, f.check)),
      render: (f) => <FixAction f={f} held={fixOf(w.decisions, f.check)} onAsk={() => w.onFix(f)} onOpen={w.onOpen} />,
    },
  ]
}

/** One finding: the result, what was found, the evidence object, the fix and who must make it. */
export function FindingDetail({ f }: { f: FindingRow }) {
  const e = f.evidence
  return (
    <dl data-testid="posture-finding" className="grid grid-cols-[8rem_1fr] gap-1 text-xs">
      <dt>Result</dt>
      <dd>{f.result}{f.reportedResult !== f.result ? ` (the producer reported ${f.reportedResult})` : ''}</dd>
      <dt>What was found</dt>
      <dd>{f.message || 'No producer reported a result for this check.'}</dd>
      <dt>Evidence</dt>
      <dd>
        {e ? (
          <Link
            to="/cloud/resource/$kind/$ns/$name/$tab"
            params={{ kind: e.kind.toLowerCase(), ns: e.namespace || '_', name: e.name, tab: 'yaml' }}
            data-testid="posture-evidence"
          >
            {e.apiVersion} {e.kind} {e.namespace ? `${e.namespace}/` : ''}{e.name}
          </Link>
        ) : (
          'none'
        )}
      </dd>
      <dt>Observed</dt>
      <dd>{f.observedAt ?? 'never'}</dd>
      <dt>Fix</dt>
      <dd>{f.remediation || 'none given'}</dd>
      <dt>Who fixes</dt>
      <dd>{owner(f.ownerSide)}</dd>
      {f.decision ? (
        <>
          <dt>Decision</dt>
          <dd>{f.decision} ({f.decisionState})</dd>
        </>
      ) : null}
    </dl>
  )
}
