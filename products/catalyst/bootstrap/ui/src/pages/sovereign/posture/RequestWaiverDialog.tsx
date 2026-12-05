/**
 * RequestWaiverDialog — the waiver request of the posture hub (CMP-082),
 * opened by "Request waiver" on a failing row of the workload view (S2) and
 * of the failing subjects of a check in Readiness (S3).
 *
 * The fields: a reason code chosen from the compliance model, a reason of 20
 * characters or more, and the day the waiver ends, with the latest day the
 * model allows shown. The model is the one of the region of catalyst-api,
 * which judges the request (route R9). A field the API would refuse says why
 * and nothing is sent; a refusal of the API is shown on its field or as one
 * sentence; what was typed is kept in the session's storage until the
 * request is sent, so a failed write, a closed dialog or a new sign-in loses
 * nothing. A sent request is listed as pending only when the regions applied
 * its commit: the screens change then, by push.
 */
import { useState } from 'react'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/shared/ui/dialog'
import type { SubjectRef } from './api'
import {
  dateLimits,
  draftKey,
  expiresAtOf,
  fieldOf,
  fieldSentence,
  loadDraft,
  policyFor,
  reasonLength,
  requestWaiver,
  saveDraft,
  useWaiverModel,
  validate,
  writeSentence,
  WriteError,
  type Draft,
  type Field,
  type PolicyAnswer,
  type WaiverRow,
  type Written,
} from './decisions'

/** What a waiver request is asked for: one check on one workload, of an Organization ('' : none). */
export interface WaiverTarget {
  check: string
  title: string
  subject: SubjectRef
  organization: string
}

const FIELD_IDS: Record<Field, string> = { code: 'posture-waiver-code', text: 'posture-waiver-text', expiry: 'posture-waiver-expiry' }

export function RequestWaiverDialog({ sov, target, onClose }: { sov: string; target: WaiverTarget; onClose: () => void }) {
  const model = useWaiverModel(sov)
  const answer = policyFor(model)
  const key = draftKey(sov, target.check, target.subject)
  const [draft, setDraft] = useState<Draft>(() => loadDraft(key))
  // The day the dialog opened: the days the waiver may end on are counted from it.
  const [opened] = useState(() => Date.now())
  const [errors, setErrors] = useState<Partial<Record<Field, string>>>({})
  const [sentence, setSentence] = useState('')
  const [busy, setBusy] = useState(false)
  const [sent, setSent] = useState<Written | null>(null)
  const s = target.subject
  const policy = answer?.policy ?? null
  const waivable = policy ? policy.waivable[target.check] !== false : true
  const limits = dateLimits(opened, policy?.maxDays ?? 0)

  const change = (f: Field, v: string) => {
    const next = { ...draft, [f]: v }
    setDraft(next)
    saveDraft(key, next)
  }

  const send = async () => {
    if (!policy || !waivable || busy) return
    const found = validate(draft, policy.reasonCodes, limits)
    setErrors(found)
    setSentence('')
    if (Object.keys(found).length > 0) return
    setBusy(true)
    try {
      const w = await requestWaiver(sov, {
        organization: target.organization,
        target: { check: target.check, namespace: s.namespace, ...(s.kind && s.name ? { kind: s.kind, name: s.name } : {}) },
        reason: { code: draft.code, text: draft.text.trim() },
        expiresAt: expiresAtOf(draft.expiry),
      })
      saveDraft(key, null)
      setSent(w)
    } catch (e) {
      const f = fieldOf(e)
      if (f && e instanceof WriteError) setErrors({ [f]: fieldSentence(e) })
      else setSentence(writeSentence(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent data-testid="posture-waiver-dialog" aria-describedby={undefined}>
        <DialogHeader>
          <DialogTitle>Request a waiver</DialogTitle>
          <DialogDescription data-testid="posture-waiver-about">
            {target.title || target.check} on {s.kind} {s.namespace ? `${s.namespace}/` : ''}{s.name}. The waiver covers this workload in every region of the Sovereign, and a second person approves it.
          </DialogDescription>
        </DialogHeader>
        {sent ? (
          <Sent w={sent} onClose={onClose} />
        ) : (
          <div className="space-y-3 text-sm">
            <ModelLine answer={answer} waivable={waivable} check={target.check} />
            <label className="block">
              <span className="block text-xs text-[var(--color-text-dim)]">Reason code</span>
              <select data-testid={FIELD_IDS.code} value={draft.code} disabled={!policy} onChange={(e) => change('code', e.target.value)}>
                <option value="">Choose a reason code</option>
                {(policy?.reasonCodes ?? []).map((c) => (
                  <option key={c} value={c}>{c}</option>
                ))}
              </select>
              <FieldError id="code" text={errors.code} />
            </label>
            <label className="block">
              <span className="block text-xs text-[var(--color-text-dim)]">Reason (20 characters or more)</span>
              <textarea data-testid={FIELD_IDS.text} value={draft.text} rows={4} onChange={(e) => change('text', e.target.value)} className="w-full rounded border border-[var(--color-border)] bg-[var(--color-bg)] p-1" />
              <span data-testid="posture-waiver-count" className="block text-xs text-[var(--color-text-dim)]">{reasonLength(draft.text)} characters</span>
              <FieldError id="text" text={errors.text} />
            </label>
            <label className="block">
              <span className="block text-xs text-[var(--color-text-dim)]">The waiver ends on (UTC)</span>
              <input data-testid={FIELD_IDS.expiry} type="date" value={draft.expiry} min={limits.min} max={policy ? limits.max : undefined} disabled={!policy} onChange={(e) => change('expiry', e.target.value)} />
              <span data-testid="posture-waiver-latest" className="block text-xs text-[var(--color-text-dim)]">
                {policy ? `Latest allowed date: ${limits.max} (${policy.maxDays} days from today).` : 'Latest allowed date: not known.'}
              </span>
              <FieldError id="expiry" text={errors.expiry} />
            </label>
            {sentence ? <p data-testid="posture-waiver-result" className="text-xs text-[var(--color-text)]">{sentence}</p> : null}
            <div className="flex gap-2">
              <button type="button" data-testid="posture-waiver-send" disabled={!policy || !waivable || busy} onClick={() => void send()} className="rounded bg-[var(--color-accent)] px-3 py-1 text-xs text-white disabled:opacity-50">
                {busy ? 'Sending…' : 'Send request'}
              </button>
              <button type="button" data-testid="posture-waiver-cancel" onClick={onClose} className="text-xs">
                Cancel
              </button>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

function FieldError({ id, text }: { id: Field; text?: string }) {
  return text ? <span data-testid={`${FIELD_IDS[id]}-error`} className="block text-xs text-[var(--color-danger,#ef4444)]">{text}</span> : null
}

/** Where the reason codes and the longest waiver come from, or why they are not known. */
function ModelLine({ answer, waivable, check }: { answer: PolicyAnswer | undefined; waivable: boolean; check: string }) {
  const text = !answer
    ? 'Reading the compliance model…'
    : !answer.policy
      ? `The request cannot be sent: ${answer.reason}`
      : !waivable
        ? `The request cannot be sent: the compliance model of region ${answer.policy.cluster} makes the check ${check} not waivable.`
        : `The reason codes and the longest waiver are those of the compliance model of region ${answer.policy.cluster}, which judges the request; it needs ${answer.policy.requiredApprovals} approval${answer.policy.requiredApprovals === 1 ? '' : 's'} by another person.`
  return <p data-testid="posture-waiver-model" className="text-xs text-[var(--color-text-dim)]">{text}</p>
}

function Sent({ w, onClose }: { w: Written; onClose: () => void }) {
  return (
    <div className="space-y-3 text-sm">
      <p data-testid="posture-waiver-result">
        {w.noop
          ? `Nothing changed: the waiver ${w.name} already holds this request.`
          : `Sent: the waiver ${w.name} is committed (commit ${w.commit.slice(0, 12) || 'not named'}). It is listed as pending once the regions have applied the commit; a second person then gives the verdict.`}
      </p>
      <button type="button" data-testid="posture-waiver-close" onClick={onClose} className="text-xs">
        Close
      </button>
    </div>
  )
}

/**
 * The waiver cell of a finding row: the waiver that holds it (pending or
 * active, opening it in Decisions), "Not waivable" when the model says so,
 * else "Request waiver" on a failing row. The decision and its state are the
 * row's own, read from the region of the subject.
 */
export function WaiverAction({ f, policy, onAsk, onOpen }: { f: WaiverRow; policy: PolicyAnswer | undefined; onAsk: () => void; onOpen: (name: string) => void }) {
  const stop = (e: { stopPropagation: () => void }) => e.stopPropagation()
  const last = f.decision && f.decisionState !== 'pending' && f.decisionState !== 'active' ? (
    <button type="button" data-testid="posture-waiver-last" onClick={(e) => (stop(e), onOpen(f.decision ?? ''))} className="block text-xs text-[var(--color-text-dim)] underline">
      Last waiver: {f.decisionState}
    </button>
  ) : null
  if (f.decision && (f.decisionState === 'pending' || f.decisionState === 'active')) {
    return (
      <button type="button" data-testid="posture-waiver-held" onClick={(e) => (stop(e), onOpen(f.decision ?? ''))} className="text-xs underline">
        Waiver {f.decisionState}
      </button>
    )
  }
  if (f.result !== 'fail') return last ?? <span>—</span>
  if (policy?.policy && policy.policy.waivable[f.check] === false) return <span data-testid="posture-waiver-not-waivable" className="text-xs">Not waivable{last}</span>
  return (
    <span onClick={stop}>
      <button type="button" data-testid="posture-request-waiver" onClick={(e) => (stop(e), onAsk())} className="rounded border border-[var(--color-border)] px-2 py-0.5 text-xs">
        Request waiver
      </button>
      {last}
    </span>
  )
}
