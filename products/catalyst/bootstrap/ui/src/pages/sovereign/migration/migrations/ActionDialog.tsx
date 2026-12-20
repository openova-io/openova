/**
 * ActionDialog.tsx — the confirmation of one action on a migration. Each
 * dialog states the consequence of its action in one sentence, takes what the
 * action needs (the cutover time, the reason of a rollback, the machines to
 * cancel) and commits it; a refusal stays in the dialog as its sentence.
 */
import { useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { sentenceOf } from '../sources/migration.api'
import { Field, inputClass } from '../sources/fields'
import { postAction, type ActionBody } from './migrations.api'
import {
  CONSEQUENCE,
  NO_CUTOVER,
  cancelable,
  cutoverAt,
  inputOf,
  pastNote,
  reasonProblem,
  type Action,
  type MachineRow,
} from './model'

const TITLE: Record<Action, string> = {
  cutover: 'Schedule cutover',
  accept: 'Accept the migration',
  rollback: 'Roll back the migration',
  cancel: 'Cancel machines',
}

const FAILED: Record<Action, string> = {
  cutover: 'The cutover time was not saved',
  accept: 'The migration was not accepted',
  rollback: 'The rollback was not requested',
  cancel: 'The machines were not canceled',
}

export interface ActionDialogProps {
  action: Action
  /** The migration's name. */
  name: string
  /** Its cutover time in Git, '' when none is set. */
  cutover: string
  rows: MachineRow[]
  onClose: () => void
  /** Called once the action is committed. */
  onDone: (action: Action) => void
  /** The clock of the note on a past cutover time. */
  now?: () => number
}

export function ActionDialog({ action, name, cutover, rows, onClose, onDone, now = Date.now }: ActionDialogProps) {
  const [at, setAt] = useState(inputOf(cutover))
  const [remove, setRemove] = useState(false)
  const [reason, setReason] = useState('')
  const [chosen, setChosen] = useState<string[]>([])
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')

  const offered = cancelable(rows)
  const nameOf = (id: string) => rows.find((r) => r.id === id)?.name ?? id
  const when = cutoverAt(at)
  const reasonWhy = reason ? reasonProblem(reason) : ''

  let body: ActionBody
  let ready = true
  let primary = 'Confirm'
  if (action === 'cutover') {
    body = { at: remove ? null : when }
    ready = remove ? cutover !== '' : when !== ''
    primary = remove ? 'Remove the time' : 'Save the time'
  } else if (action === 'accept') {
    body = undefined
    primary = 'Accept'
  } else if (action === 'rollback') {
    body = { reason: reason.trim() }
    ready = reasonProblem(reason) === ''
    primary = 'Roll back'
  } else {
    body = { vms: chosen }
    ready = chosen.length > 0
    primary = 'Cancel the machines'
  }

  const commit = async () => {
    setBusy(true)
    setFailed('')
    try {
      await postAction(name, action, body, nameOf)
      onDone(action)
    } catch (e) {
      setFailed(sentenceOf(e))
      setBusy(false)
    }
  }

  const toggle = (id: string) => setChosen((c) => (c.includes(id) ? c.filter((x) => x !== id) : [...c, id]))

  // While a request is in flight the dialog stays open (Escape, the backdrop,
  // the cross and Close do nothing): a refusal that arrives later is shown.
  const close = () => {
    if (!busy) onClose()
  }

  return (
    <ModalShell
      id={`migration-${action}`}
      open
      title={TITLE[action]}
      subtitle={name}
      onClose={close}
      primary={{ label: primary, onClick: () => void commit(), disabled: !ready || busy, loading: busy, danger: action === 'rollback' || action === 'cancel' }}
      secondary={{ label: 'Close', onClick: close }}
    >
      <p data-testid="migration-action-consequence" className="mb-3 text-sm">
        {action === 'cutover' && remove ? NO_CUTOVER : CONSEQUENCE[action]}
      </p>
      {action === 'cutover' ? (
        <>
          <Field label="Cutover time (UTC)" hint={pastNote(when, now()) || undefined}>
            <input
              type="datetime-local"
              data-testid="migration-cutover-at"
              className={inputClass}
              value={at}
              disabled={remove}
              onChange={(e) => setAt(e.target.value)}
            />
          </Field>
          {cutover ? (
            <label className="flex items-center gap-2 text-sm">
              <input type="checkbox" data-testid="migration-cutover-remove" checked={remove} onChange={(e) => setRemove(e.target.checked)} />
              Remove the cutover time
            </label>
          ) : null}
        </>
      ) : null}
      {action === 'rollback' ? (
        <Field label="Why roll back" hint={`${[...reason.trim()].length} of 200 characters`}>
          <textarea data-testid="migration-rollback-reason" className={inputClass} rows={3} value={reason} onChange={(e) => setReason(e.target.value)} />
        </Field>
      ) : null}
      {reasonWhy && action === 'rollback' ? (
        <p data-testid="migration-rollback-problem" role="alert" className="mt-1 text-xs text-[var(--color-danger,#b91c1c)]">
          {reasonWhy}
        </p>
      ) : null}
      {action === 'cancel' ? (
        <fieldset data-testid="migration-cancel-machines" className="text-sm">
          <legend className="mb-1 text-xs font-semibold text-[var(--color-text-dim)]">Machines</legend>
          {offered.map((r) => (
            <label key={r.id} className="flex items-center gap-2">
              <input type="checkbox" data-testid={`migration-cancel-${r.id}`} checked={chosen.includes(r.id)} onChange={() => toggle(r.id)} />
              {r.name}
            </label>
          ))}
        </fieldset>
      ) : null}
      {failed ? (
        <p data-testid="migration-action-failed" role="alert" className="mt-2 text-xs text-[var(--color-danger,#b91c1c)]">
          {FAILED[action]}: {failed}
        </p>
      ) : null}
    </ModalShell>
  )
}
