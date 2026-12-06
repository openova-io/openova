/**
 * DecisionDrawer — one decision of screen S10 (CMP-082): what it waives, why,
 * for how long, its state with the region the state was read from, each
 * step with the person and the time, and what this session may do.
 *
 * The actions reflect GET /whoami: "Approve" and "Reject" are offered only to
 * an approver who is not the requester and gave no verdict yet; the requester
 * withdraws a pending request; an approver revokes a pending or active one.
 * The API decides each write: a refusal (the session expired, someone else
 * decided in the meantime, the write failed) is a sentence in the dialog,
 * which keeps the note typed. A write changes the screen only when the
 * regions applied its commit and the compliance stream says so.
 *
 * A remediation request (CMP-085) shows the day it is due instead of an
 * end, takes no verdict, and is resolved when its finding is measured gone
 * or by hand: "Mark resolved", offered to its requester and to an approver,
 * with a reason of 20 to 500 characters; the server's refusal is shown as it
 * gave it.
 */
import { useState } from 'react'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/shared/ui/dialog'
import type { DecisionRow } from './api'
import { Drawer } from './kit/Drawer'
import {
  actionsFor,
  fixSentence,
  giveVerdict,
  meSentence,
  policyFor,
  revokeDecision,
  scopeText,
  stateLabel,
  stateLine,
  stepsOf,
  typeLabel,
  writeSentence,
  type Action,
  type Me,
  type ModelRead,
  type Written,
} from './decisions'

const ACTION_LABEL: Record<Action, string> = { approve: 'Approve', reject: 'Reject', withdraw: 'Withdraw', revoke: 'Revoke', resolve: 'Mark resolved' }
const ACTION_TITLE: Record<Action, string> = {
  approve: 'Approve the waiver',
  reject: 'Reject the waiver',
  withdraw: 'Withdraw your request',
  revoke: 'Revoke the waiver',
  resolve: 'Mark the fix resolved',
}
const ACTION_DONE: Record<Action, string> = { approve: 'Approved', reject: 'Rejected', withdraw: 'Withdrawn', revoke: 'Revoked', resolve: 'Resolved' }

export interface DecisionDrawerProps {
  sov: string
  d: DecisionRow
  me: { data?: Me; error: Error | null }
  model: { data?: ModelRead; error: Error | null }
  onClose: () => void
}

export function DecisionDrawer({ sov, d, me, model, onClose }: DecisionDrawerProps) {
  const [acting, setActing] = useState<Action | null>(null)
  const steps = stepsOf(d)
  const approvals = d.approvals.filter((a) => a.verdict === 'approve').length
  const policy = policyFor(model, d.cluster)
  const fix = d.decision === 'remediate'
  return (
    <Drawer title={`Decision ${d.name}`} onClose={onClose}>
      <dl data-testid="posture-decision" className="grid grid-cols-[8rem_1fr] gap-1 text-xs">
        <dt>Type</dt>
        <dd>{typeLabel(d)}</dd>
        <dt>Check</dt>
        <dd>{d.target.check}</dd>
        <dt>Scope</dt>
        <dd>{scopeText(d)}</dd>
        <dt>Reason</dt>
        <dd>{d.reason.code}: {d.reason.text}</dd>
        <dt>{fix ? 'Due' : 'Ends'}</dt>
        <dd data-testid="posture-decision-end">{fix ? `${d.dueAt ?? 'not given'} (UTC, by the clock of catalyst-api)` : (d.expiresAt ?? 'not given')}</dd>
        <dt>State</dt>
        <dd data-testid="posture-decision-state">{stateLine(d)}</dd>
        <dt>Approvals</dt>
        <dd data-testid="posture-decision-approvals">
          {fix
            ? 'None apply: a remediation request takes no verdict.'
            : policy === undefined
            ? `${approvals}; the number needed is being read.`
            : policy.policy
              ? `${approvals} of ${policy.policy.requiredApprovals} needed by the compliance model of region ${d.cluster}.`
              : `${approvals}; the number needed is not known: ${policy.reason}`}
        </dd>
        <dt>Covers</dt>
        <dd>{d.subjectsCovered} subject{d.subjectsCovered === 1 ? '' : 's'} of region {d.cluster || 'not named'}</dd>
        <dt>Latest change</dt>
        <dd>{d.changeId || 'not known: catalyst-api names no change of this decision'}</dd>
      </dl>
      <h4 className="mt-3 text-xs font-semibold">Steps</h4>
      <ol className="space-y-1 text-xs">
        {steps.map((s, i) => (
          <li key={i} data-testid="posture-decision-step">
            {s.what} by {s.by.name || s.by.email} ({s.by.email}) at {s.at}{s.note ? `: ${s.note}` : ''}. Commit not known: catalyst-api names only the latest change of a decision.
          </li>
        ))}
        {d.state === 'expired' ? <li data-testid="posture-decision-step">Ended at {d.expiresAt}: the waiver has no effect after it.</li> : null}
      </ol>
      <Actions d={d} me={me} onAct={setActing} />
      {acting ? <VerdictDialog sov={sov} d={d} action={acting} onClose={() => setActing(null)} /> : null}
    </Drawer>
  )
}

function Actions({ d, me, onAct }: { d: DecisionRow; me: DecisionDrawerProps['me']; onAct: (a: Action) => void }) {
  if (me.error) return <p data-testid="posture-decision-me" className="mt-3 text-xs">What you may do here is not known: {meSentence(me.error)}</p>
  if (!me.data) return <p data-testid="posture-decision-me" className="mt-3 text-xs">Reading your session…</p>
  const actions = actionsFor(d, me.data)
  const requester = d.requestedBy.email.trim().toLowerCase() === me.data.email.toLowerCase()
  const note =
    requester && d.state === 'pending'
      ? 'You asked for this waiver: a second person gives its verdict.'
      : actions.length > 0
        ? ''
        : d.state === 'pending' || d.state === 'active'
          ? 'You give no verdict on this waiver: a sovereign-admin of tier admin or owner who did not ask for it does.'
          : d.state === 'open' || d.state === 'overdue'
            ? 'A remediation request is resolved by hand by its requester or by a sovereign-admin of tier admin or owner.'
            : d.decision === 'remediate' && d.state === 'resolved' && !d.revoked
              ? 'The fix is measured: the request opens again if the finding returns.'
              : `The decision is ${stateLabel(d)}: nothing more is done with it.`
  return (
    <div className="mt-3 space-y-2">
      {note ? <p data-testid="posture-decision-me" className="text-xs">{note}</p> : null}
      <div className="flex gap-2">
        {actions.map((a) => (
          <button key={a} type="button" data-testid={`posture-decision-${a}`} onClick={() => onAct(a)} className="rounded border border-[var(--color-border)] px-2 py-0.5 text-xs">
            {ACTION_LABEL[a]}
          </button>
        ))}
      </div>
    </div>
  )
}

/**
 * The dialog of one action: an optional note of at most 500 characters, then
 * the write; a failure keeps the note. Marking a remediation request resolved
 * needs the note, its reason, of 20 to 500 characters.
 */
function VerdictDialog({ sov, d, action, onClose }: { sov: string; d: DecisionRow; action: Action; onClose: () => void }) {
  const [note, setNote] = useState('')
  const [sentence, setSentence] = useState('')
  const [busy, setBusy] = useState(false)
  const [done, setDone] = useState<Written | null>(null)
  const send = async () => {
    if (busy) return
    const n = [...note].length
    if (n > 500) return setSentence(`The note has at most 500 characters; it has ${n}. Nothing was sent.`)
    const reason = [...note.trim()].length
    if (action === 'resolve' && reason < 20) return setSentence(`The reason has 20 characters or more; it has ${reason}. Nothing was sent.`)
    setBusy(true)
    setSentence('')
    try {
      setDone(action === 'approve' || action === 'reject' ? await giveVerdict(sov, d.name, action, note) : await revokeDecision(sov, d.name, note))
    } catch (e) {
      setSentence(action === 'resolve' ? fixSentence(e) : writeSentence(e))
    } finally {
      setBusy(false)
    }
  }
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent data-testid="posture-verdict-dialog" data-action={action} aria-describedby={undefined}>
        <DialogHeader>
          <DialogTitle>{ACTION_TITLE[action]}</DialogTitle>
          <DialogDescription>
            {d.name}: {d.target.check} on {scopeText(d)}, asked for by {d.requestedBy.name || d.requestedBy.email}.
          </DialogDescription>
        </DialogHeader>
        {done ? (
          <div className="space-y-3 text-sm">
            <p data-testid="posture-verdict-result">
              {done.noop
                ? 'Nothing changed: the decision already held this.'
                : `${ACTION_DONE[action]}: commit ${done.commit.slice(0, 12) || 'not named'}. The state on this screen changes once the regions have applied the commit.`}
            </p>
            <button type="button" data-testid="posture-verdict-close" onClick={onClose} className="text-xs">
              Close
            </button>
          </div>
        ) : (
          <div className="space-y-3 text-sm">
            <label className="block">
              <span className="block text-xs text-[var(--color-text-dim)]">{action === 'resolve' ? 'Reason the fix is resolved (20 to 500 characters)' : 'Note (optional, at most 500 characters)'}</span>
              <textarea data-testid="posture-verdict-note" value={note} rows={3} onChange={(e) => setNote(e.target.value)} className="w-full rounded border border-[var(--color-border)] bg-[var(--color-bg)] p-1" />
            </label>
            {sentence ? <p data-testid="posture-verdict-result" className="text-xs">{sentence}</p> : null}
            <div className="flex gap-2">
              <button type="button" data-testid="posture-verdict-send" disabled={busy} onClick={() => void send()} className="rounded bg-[var(--color-accent)] px-3 py-1 text-xs text-white disabled:opacity-50">
                {busy ? 'Sending…' : ACTION_LABEL[action]}
              </button>
              <button type="button" data-testid="posture-verdict-cancel" onClick={onClose} className="text-xs">
                Cancel
              </button>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}
