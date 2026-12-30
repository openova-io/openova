/**
 * JudgementsPage.tsx — /ops/judgements (AIP-228): the questions the rule path
 * asked a judge and what came of them, the newest first, narrowed by outcome
 * and by judge. An undecided judgement waits for its judge until its deadline.
 */

import { useEffect, useState } from 'react'
import { LIST_LIMIT, OUTCOMES, useJudgements, when, words, type Judgement } from './ops.api'
import { NotRead, Table, cell, rowClass, selectClass } from './parts'
import { OpsLayout } from './OpsLayout'

/** The subject of a judgement: its kind and its id. */
function subject(j: Judgement): string {
  return j.subjectKind ? `${words(j.subjectKind)} ${j.subjectId}` : j.subjectId
}

/** How long the judge filter waits for the typing to stop before it reads: one read per name, not one per key. */
const JUDGE_WAIT_MS = 300

export function JudgementsPage() {
  const [outcome, setOutcome] = useState('')
  const [judgeInput, setJudgeInput] = useState('')
  const [judge, setJudge] = useState('')
  useEffect(() => {
    const t = setTimeout(() => setJudge(judgeInput.trim()), JUDGE_WAIT_MS)
    return () => clearTimeout(t)
  }, [judgeInput])
  const q = useJudgements(outcome, judge)
  // The rows of the last read that succeeded; a later failed read keeps them with the stale line.
  const rows = q.data !== undefined && q.data.length > 0 ? q.data : null

  let body
  if (q.status === 'success' && q.data.length === 0) {
    // Only a read that succeeded says there is none.
    body = (
      <p data-testid="ops-judgements-empty" className="text-sm text-[var(--color-text-dim)]">
        {outcome === '' && judge === '' ? 'No judge was asked yet.' : 'No judgement matches these filters.'}
      </p>
    )
  } else if (rows === null) {
    body = <NotRead what="the judgements" read={q} onRetry={() => void q.refetch()} />
  } else {
    body = (
      <Table testid="ops-judgements" head={['Asked', 'Judge', 'Subject', 'Outcome', 'Answered', 'Deadline', 'Organization']}>
        {rows.map((j) => (
          <tr key={j.id} data-testid={`ops-judgement-row-${j.id}`} className={rowClass}>
            <td className={cell}>{when(j.askedAt)}</td>
            <td className={cell}>{j.judge}</td>
            <td className={cell}>{subject(j)}</td>
            <td className={cell} data-testid={`ops-judgement-outcome-${j.id}`}>
              {words(j.outcome)}
            </td>
            <td className={cell}>{j.answeredAt ? when(j.answeredAt) : '—'}</td>
            <td className={cell}>{when(j.deadlineAt)}</td>
            <td className={cell}>{j.organization}</td>
          </tr>
        ))}
      </Table>
    )
  }

  return (
    <OpsLayout tab="judgements">
      <div className="mb-3 flex flex-wrap items-center gap-4">
        <label className="flex items-center gap-2 text-sm">
          Outcome
          <select data-testid="ops-judgements-outcome" value={outcome} onChange={(e) => setOutcome(e.target.value)} className={selectClass}>
            <option value="">Every outcome</option>
            {OUTCOMES.map((o) => (
              <option key={o} value={o}>
                {words(o)}
              </option>
            ))}
          </select>
        </label>
        <label className="flex items-center gap-2 text-sm">
          Judge
          <input
            data-testid="ops-judgements-judge"
            value={judgeInput}
            onChange={(e) => setJudgeInput(e.target.value)}
            placeholder="Every judge"
            className={selectClass}
          />
        </label>
      </div>
      {q.isError && rows !== null ? (
        <p data-testid="ops-judgements-stale" className="mb-2 text-sm text-[var(--color-text)]">
          The list could not be read again and may be out of date.
        </p>
      ) : null}
      {rows !== null && rows.length >= LIST_LIMIT ? (
        <p data-testid="ops-judgements-bound" className="mb-2 text-sm text-[var(--color-text-dim)]">
          Showing the newest {LIST_LIMIT} judgements; an older one is not listed.
        </p>
      ) : null}
      {body}
    </OpsLayout>
  )
}
