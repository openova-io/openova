/**
 * parts.tsx — the small pieces the access pages share: the states of a read
 * (loading, failed with the server's sentence and a way to read again), the
 * table frame, a confirm dialog that shows the refusal of its write, and the
 * time format.
 */

import { useState, type ReactNode } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { sentenceOf } from './access.api'

export function Loading({ what }: { what: string }) {
  return (
    <p data-testid="access-loading" className="text-sm text-[var(--color-text-dim)]">
      Reading {what}…
    </p>
  )
}

/** A failed read: the server's sentence, never an empty list. */
export function ReadFailed({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  return (
    <div data-testid="access-error" className="text-sm">
      <p className="text-[var(--color-text)]">The list could not be read: {sentenceOf(error)}</p>
      <button type="button" data-testid="access-error-retry" onClick={onRetry} className="mt-2 rounded border border-[var(--color-border)] px-2 py-1 text-xs">
        Read again
      </button>
    </div>
  )
}

export function Table({ testid, head, children }: { testid: string; head: string[]; children: ReactNode }) {
  return (
    <table data-testid={testid} className="w-full border-collapse text-sm">
      <thead className="text-xs uppercase tracking-wide text-[var(--color-text-dim)]">
        <tr>
          {head.map((h) => (
            <th key={h} className="px-2 py-1 text-left font-medium">
              {h}
            </th>
          ))}
        </tr>
      </thead>
      <tbody>{children}</tbody>
    </table>
  )
}

export const cell = 'px-2 py-1 align-top'
export const rowClass = 'border-b border-[var(--color-border)]'
export const buttonClass = 'rounded border border-[var(--color-border)] px-2 py-0.5 text-xs disabled:opacity-50'
export const primaryClass = 'rounded bg-[var(--color-accent)] px-3 py-1 text-xs text-white disabled:opacity-50'

/** A dialog that asks before a write and shows its refusal in place. */
export function ConfirmDialog({
  id,
  title,
  text,
  action,
  run,
  onClose,
}: {
  id: string
  title: string
  text: string
  action: string
  run: () => Promise<unknown>
  onClose: () => void
}) {
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const go = async () => {
    setBusy(true)
    setFailed('')
    try {
      await run()
      onClose()
    } catch (e) {
      setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }
  return (
    <ModalShell
      id={id}
      open
      title={title}
      onClose={onClose}
      primary={{ label: action, onClick: () => void go(), loading: busy, disabled: busy, danger: true }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      <p className="text-sm">{text}</p>
      {failed ? (
        <p data-testid={`access-${id}-failed`} className="mt-2 text-sm text-[var(--color-text)]">
          {failed}
        </p>
      ) : null}
    </ModalShell>
  )
}

