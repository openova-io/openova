/**
 * SessionReviewPage.tsx — the review of one recorded session (ACC-204), at
 * /access/sessions/<namespace>/<name>.
 *
 * It lists the findings of status.review, each with its source and its
 * clock named. The two clocks are never put on one number line:
 *
 *   session    a rule of the target; the offset counts from status.startedAt
 *   recording  the model reviewer; the offset counts from the first byte of the recording
 *
 * No field of the session records when the recording started, so a session
 * offset is never converted to a recording offset: it is shown with its clock
 * named. Only a recording-clock finding opens the recording at its moment. A
 * model finding is listed after the rule findings and never displaces one.
 *
 * A reviewer confirms or dismisses a finding through catalyst-api, which
 * forwards the disposition to the access-controller; the controller commits
 * it on the session. Between the route's answer and the controller's write
 * the finding shows "committed, not yet applied". The subject of the session
 * never reviews it: catalyst-api answers 403 own-session.
 */

import { useState } from 'react'
import { useResolvedDeploymentId } from '@/shared/lib/useResolvedDeploymentId'
import { useSession } from '@/shared/lib/useSession'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import {
  AccessError,
  actionText,
  disposeFinding,
  findingState,
  keepingTimeEnded,
  momentOf,
  orderedFindings,
  removalDue,
  replayAt,
  sentenceOf,
  useAccessSessionList,
  when,
  type AccessSessionObject,
  type FindingState,
  type SessionFinding,
} from './access.api'
import { Loading, ReadFailed, Table, buttonClass, cell, primaryClass, rowClass } from './parts'

/** The longest comment a disposition carries, in characters (catalyst-api refuses a longer one with 422 comment-invalid). */
export const COMMENT_MAX = 300

/** The sentence of the 403 own-session refusal: the subject of a session never reviews it. */
export const OWN_SESSION = 'This is your own session: another person reviews it.'

const STATE_TEXT: Record<FindingState, string> = {
  pending: 'pending',
  committed: 'committed, not yet applied',
  reviewed: 'reviewed',
}

function DispositionForm({
  id,
  session,
  finding,
  onCommitted,
}: {
  id: string
  session: AccessSessionObject
  finding: SessionFinding
  onCommitted: () => void
}) {
  const [comment, setComment] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  const decide = async (decision: 'confirmed' | 'dismissed') => {
    setBusy(true)
    setError('')
    try {
      await disposeFinding(id, session.metadata.namespace ?? '', session.metadata.name, finding.id, decision, comment)
      onCommitted()
    } catch (e) {
      setError(e instanceof AccessError && e.code === 'own-session' ? OWN_SESSION : sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="flex flex-col gap-1">
      <textarea
        data-testid="access-review-comment"
        aria-label="Comment"
        className="rounded border border-[var(--color-border)] p-1 text-xs"
        maxLength={COMMENT_MAX}
        rows={2}
        value={comment}
        onChange={(e) => setComment(e.target.value)}
      />
      <div className="flex gap-2">
        <button type="button" data-testid="access-review-confirm" className={primaryClass} disabled={busy} onClick={() => void decide('confirmed')}>
          Confirm
        </button>
        <button type="button" data-testid="access-review-dismiss" className={buttonClass} disabled={busy} onClick={() => void decide('dismissed')}>
          Dismiss
        </button>
      </div>
      {error ? (
        <p role="alert" data-testid="access-review-error" className="text-xs text-[var(--color-danger)]">
          {error}
        </p>
      ) : null}
    </div>
  )
}

export function SessionReviewPage({ namespace, name }: { namespace: string; name: string }) {
  const { deploymentId, isLoading } = useResolvedDeploymentId()
  const id = deploymentId ?? ''
  const q = useAccessSessionList(id)
  const me = (useSession().email ?? '').toLowerCase()
  const fqdn = DETECTED_MODE.sovereignFQDN ?? null
  const [committed, setCommitted] = useState<Record<string, true>>({})

  const s = (q.data ?? []).find((x) => x.metadata.namespace === namespace && x.metadata.name === name)
  const review = s?.status?.review
  const own = s !== undefined && me !== '' && (s.spec?.subject?.email ?? '').toLowerCase() === me

  let body
  if (id === '' || q.isLoading) body = <Loading what={isLoading || id === '' ? 'the Sovereign' : 'the session'} />
  else if (q.error) body = <ReadFailed error={q.error} onRetry={() => void q.refetch()} />
  else if (!s)
    body = (
      <p data-testid="access-review-missing" className="text-sm text-[var(--color-text-dim)]">
        No session {namespace}/{name}.
      </p>
    )
  else if (!review || review.state === 'off' || !review.state)
    body = (
      <p data-testid="access-review-off" className="text-sm text-[var(--color-text-dim)]">
        This session is not reviewed: its target does not review sessions.
      </p>
    )
  else {
    const findings = orderedFindings(review.findings ?? [])
    body = (
      <>
        <p data-testid="access-review-state" data-state={review.state} className="mb-2 text-sm">
          {review.state === 'pending' ? 'The review is running.' : `Reviewed${review.verdict ? `: ${review.verdict}` : ''}.`}
          {review.summary ? <span className="block text-[var(--color-text-dim)]">{review.summary}</span> : null}
        </p>
        {own ? (
          <p data-testid="access-review-own" className="mb-2 text-sm text-[var(--color-text-dim)]">
            {OWN_SESSION}
          </p>
        ) : null}
        {keepingTimeEnded(s) ? (
          <p data-testid="access-review-not-kept" className="mb-2 text-sm text-[var(--color-text-dim)]">
            The recording is no longer kept for replay: its keeping time ended on {when(s.status?.recording?.retainUntil)}. Its removal is due by{' '}
            {removalDue(s)}.
          </p>
        ) : null}
        {findings.length === 0 ? (
          <p data-testid="access-review-empty" className="text-sm text-[var(--color-text-dim)]">
            No finding.
          </p>
        ) : (
          <Table testid="access-review-findings" head={['Source', 'Rule', 'Severity', 'Moment', 'Evidence', 'Action', 'State', 'Disposition']}>
            {findings.map((f) => {
              const state = findingState(f, committed[f.id] === true)
              return (
                <tr key={f.id} data-testid="access-review-finding" data-key={f.id} data-clock={f.clock} data-state={state} className={rowClass}>
                  <td className={cell} data-testid="access-review-source">
                    {f.source || (f.clock === 'session' ? 'rule' : 'model')}
                  </td>
                  <td className={cell}>{f.ruleId ?? ''}</td>
                  <td className={cell}>{f.severity ?? ''}</td>
                  <td className={`${cell} whitespace-nowrap`} data-testid="access-review-moment">
                    {momentOf(f)}
                    {fqdn && f.clock === 'recording' && !keepingTimeEnded(s) ? (
                      <a
                        data-testid="access-review-jump"
                        className={`${buttonClass} ml-2`}
                        href={replayAt(fqdn, s.metadata.uid, f.offsetSeconds)}
                        target="_blank"
                        rel="noopener noreferrer"
                      >
                        Open the recording
                      </a>
                    ) : null}
                  </td>
                  <td className={cell}>
                    {f.evidence ?? ''}
                    {f.excerpt ? <code className="block text-xs">{f.excerpt}</code> : null}
                  </td>
                  <td className={cell} data-testid="access-review-action">
                    {actionText(f)}
                  </td>
                  <td className={cell} data-testid="access-review-finding-state">
                    {STATE_TEXT[state]}
                  </td>
                  <td className={cell}>
                    {f.disposition ? (
                      <span data-testid="access-review-disposition">
                        {f.disposition.decision} by {f.disposition.by}
                        {f.disposition.at ? `, ${when(f.disposition.at)}` : ''}
                        {f.disposition.comment ? <span className="block text-xs">{f.disposition.comment}</span> : null}
                      </span>
                    ) : state === 'pending' && !own ? (
                      <DispositionForm id={id} session={s} finding={f} onCommitted={() => setCommitted((c) => ({ ...c, [f.id]: true }))} />
                    ) : null}
                  </td>
                </tr>
              )
            })}
          </Table>
        )}
      </>
    )
  }

  return (
    <div data-testid="access-review-page" className="p-4">
      <h1 className="text-lg font-semibold text-[var(--color-text-strong)]">Session review</h1>
      <p className="mb-3 text-sm text-[var(--color-text-dim)]">
        {namespace}/{name}
        {s?.spec?.subject?.email ? ` by ${s.spec.subject.email}` : ''}
        {s?.status?.startedAt ? `, started ${when(s.status.startedAt)}` : ''}
        {s?.status?.endReason ? `, ended: ${s.status.endReason}` : ''}
      </p>
      {body}
    </div>
  )
}
