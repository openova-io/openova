/**
 * RequestFixDialog — the remediation request of the posture hub (CMP-085),
 * opened by "Request fix" on a failing or warning row of the workload view
 * (S2). It is a step of the page (the hub's own dialog, never one of the
 * browser) and names the workload, the finding and the day the fix is due.
 *
 * The fields: the reason, prefilled with the fix the check gives, and the
 * day the fix is due. The request is due at the last second of that day in
 * UTC, and catalyst-api judges it against its own clock, never this
 * browser's: a day the server reads as past is refused, and its sentence is
 * shown as it gave it, as is every other refusal; what was typed is kept. A
 * sent request is listed as open only when the regions applied its commit;
 * it is resolved when the finding is measured gone in the region it was
 * read from, or by a person with a reason (DecisionDrawer).
 */
import { useState } from 'react'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/shared/ui/dialog'
import type { DecisionRow, SubjectRef } from './api'
import { DAY_MS, dateOf, dueAtOf, fixSentence, fixText, reasonLength, requestFix, type WaiverRow, type Written } from './decisions'

/** What a fix is asked for: one check on one workload, of an Organization ('' : none), with what was found and the fix the check gives. */
export interface FixTarget {
  check: string
  title: string
  found: string
  fix: string
  subject: SubjectRef
  organization: string
}

type FixField = 'text' | 'due'

/** The days a fix is first offered for: two weeks from the day the dialog opened. */
const OFFERED_DAYS = 14

export function RequestFixDialog({ sov, target, onClose }: { sov: string; target: FixTarget; onClose: () => void }) {
  // The day the dialog opened (UTC): a fix is due on it or later.
  const [opened] = useState(() => Date.now())
  const today = dateOf(opened)
  const [text, setText] = useState(target.fix)
  const [due, setDue] = useState(() => dateOf(opened + OFFERED_DAYS * DAY_MS))
  const [errors, setErrors] = useState<Partial<Record<FixField, string>>>({})
  const [sentence, setSentence] = useState('')
  const [busy, setBusy] = useState(false)
  const [sent, setSent] = useState<Written | null>(null)
  const s = target.subject
  const workload = `${s.kind} ${s.namespace ? `${s.namespace}/` : ''}${s.name}`

  const send = async () => {
    if (busy) return
    const found: Partial<Record<FixField, string>> = {}
    const n = reasonLength(text)
    if (n < 20) found.text = `The reason has 20 characters or more; it has ${n}.`
    else if (n > 2000) found.text = `The reason has at most 2000 characters; it has ${n}.`
    if (!/^\d{4}-\d{2}-\d{2}$/.test(due)) found.due = 'Choose the day the fix is due.'
    else if (due < today) found.due = `The fix is due today (${today}) or later; ${due} is past.`
    setErrors(found)
    setSentence('')
    if (Object.keys(found).length > 0) return
    setBusy(true)
    try {
      setSent(
        await requestFix(sov, {
          organization: target.organization,
          target: { check: target.check, namespace: s.namespace, ...(s.kind && s.name ? { kind: s.kind, name: s.name } : {}) },
          reason: { code: 'remediation', text: text.trim() },
          dueAt: dueAtOf(due),
        }),
      )
    } catch (e) {
      setSentence(fixSentence(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent data-testid="posture-fix-dialog" aria-describedby={undefined}>
        <DialogHeader>
          <DialogTitle>Request a fix</DialogTitle>
          <DialogDescription data-testid="posture-fix-about">
            {target.title || target.check} on {workload}: {target.found || 'no producer said what it found'}.
          </DialogDescription>
        </DialogHeader>
        {sent ? (
          <Sent w={sent} due={due} onClose={onClose} />
        ) : (
          <div className="space-y-3 text-sm">
            <label className="block">
              <span className="block text-xs text-[var(--color-text-dim)]">Reason (20 characters or more)</span>
              <textarea data-testid="posture-fix-text" value={text} rows={4} onChange={(e) => setText(e.target.value)} className="w-full rounded border border-[var(--color-border)] bg-[var(--color-bg)] p-1" />
              <span data-testid="posture-fix-count" className="block text-xs text-[var(--color-text-dim)]">{reasonLength(text)} characters</span>
              {errors.text ? <span data-testid="posture-fix-text-error" className="block text-xs text-[var(--color-danger,#ef4444)]">{errors.text}</span> : null}
            </label>
            <label className="block">
              <span className="block text-xs text-[var(--color-text-dim)]">The fix is due on (UTC)</span>
              <input data-testid="posture-fix-due" type="date" value={due} min={today} onChange={(e) => setDue(e.target.value)} />
              <span data-testid="posture-fix-due-line" className="block text-xs text-[var(--color-text-dim)]">
                {`The request on ${workload} is overdue from ${due || 'the day chosen'} 23:59:59 UTC by the clock of catalyst-api. It is resolved when the finding is measured gone in region ${s.cluster}, or by a person with a reason.`}
              </span>
              {errors.due ? <span data-testid="posture-fix-due-error" className="block text-xs text-[var(--color-danger,#ef4444)]">{errors.due}</span> : null}
            </label>
            {sentence ? <p data-testid="posture-fix-result" className="text-xs text-[var(--color-text)]">{sentence}</p> : null}
            <div className="flex gap-2">
              <button type="button" data-testid="posture-fix-send" disabled={busy} onClick={() => void send()} className="rounded bg-[var(--color-accent)] px-3 py-1 text-xs text-white disabled:opacity-50">
                {busy ? 'Sending…' : 'Send request'}
              </button>
              <button type="button" data-testid="posture-fix-cancel" onClick={onClose} className="text-xs">
                Cancel
              </button>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

function Sent({ w, due, onClose }: { w: Written; due: string; onClose: () => void }) {
  return (
    <div className="space-y-3 text-sm">
      <p data-testid="posture-fix-result">
        {w.noop
          ? `Nothing changed: the request ${w.name} already holds this.`
          : `Sent: the remediation request ${w.name} is committed (commit ${w.commit.slice(0, 12) || 'not named'}), due on ${due}. It is listed as open once the regions have applied the commit.`}
      </p>
      <button type="button" data-testid="posture-fix-close" onClick={onClose} className="text-xs">
        Close
      </button>
    </div>
  )
}

/**
 * The fix cell of a finding row: the open or overdue remediation request
 * that holds it (route R5, read from the workload's own region), opening it
 * in Decisions, else "Request fix" on a failing or warning row.
 */
export function FixAction({ f, held, onAsk, onOpen }: { f: WaiverRow; held: DecisionRow | undefined; onAsk: () => void; onOpen: (name: string) => void }) {
  const stop = (e: { stopPropagation: () => void }) => e.stopPropagation()
  if (held) {
    return (
      <button type="button" data-testid="posture-fix-held" onClick={(e) => (stop(e), onOpen(held.name))} className="text-xs underline">
        Fix {held.state}, due {(held.dueAt ?? '').slice(0, 10) || 'not known'}
      </button>
    )
  }
  if (fixText(f, undefined) === null) return <span>—</span>
  return (
    <span onClick={stop}>
      <button type="button" data-testid="posture-request-fix" onClick={(e) => (stop(e), onAsk())} className="rounded border border-[var(--color-border)] px-2 py-0.5 text-xs">
        Request fix
      </button>
    </span>
  )
}
