/**
 * parts.tsx — the small pieces the operations pages share: the states of a
 * read (reading, waiting for the network, failed with the sentence of the
 * refusal and a way to read again), the table frame, and a dialog that runs a write and shows its
 * refusal in place.
 */

import { useState, type ReactNode } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { sentenceOf } from './ops.api'

export function Loading({ what }: { what: string }) {
  return (
    <p data-testid="ops-loading" className="text-sm text-[var(--color-text-dim)]">
      Reading {what}…
    </p>
  )
}

/** A read the network holds back: the browser is offline, so nothing was read yet. */
export function Waiting({ what }: { what: string }) {
  return (
    <p data-testid="ops-waiting" className="text-sm text-[var(--color-text-dim)]">
      Waiting for the network to read {what}.
    </p>
  )
}

/** The state of a read, as TanStack Query reports it. */
export interface ReadState {
  status: 'pending' | 'error' | 'success'
  fetchStatus: 'fetching' | 'paused' | 'idle'
  error: unknown
}

/**
 * A read with no answer to show: it failed (the sentence of the refusal and a
 * way to read again), it waits for the network (a paused query), or it reads.
 * It never says that there is nothing: only a read that succeeded may say so.
 */
export function NotRead({ what, read, onRetry }: { what: string; read: ReadState; onRetry: () => void }) {
  if (read.status === 'error') return <ReadFailed what={what.charAt(0).toUpperCase() + what.slice(1)} error={read.error} onRetry={onRetry} />
  if (read.fetchStatus === 'paused') return <Waiting what={what} />
  return <Loading what={what} />
}

/** A failed read: the sentence of the refusal, never an empty list. */
export function ReadFailed({ what, error, onRetry }: { what: string; error: unknown; onRetry: () => void }) {
  return (
    <div data-testid="ops-error" className="text-sm">
      <p className="text-[var(--color-text)]">
        {what} could not be read: {sentenceOf(error)}
      </p>
      <button type="button" data-testid="ops-error-retry" onClick={onRetry} className="mt-2 rounded border border-[var(--color-border)] px-2 py-1 text-xs">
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
export const selectClass = 'rounded border border-[var(--color-border)] bg-transparent px-2 py-1 text-sm'

/**
 * A dialog that runs a write when its action is pressed and shows the
 * refusal in place; it closes only when the write succeeded. `ready` keeps the
 * action off until the dialog's own fields are filled.
 */
export function ActionDialog({
  id,
  title,
  action,
  run,
  onClose,
  ready = true,
  danger = false,
  children,
}: {
  id: string
  title: string
  action: string
  run: () => Promise<unknown>
  onClose: () => void
  ready?: boolean
  danger?: boolean
  children: ReactNode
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
      primary={{ label: action, onClick: () => void go(), loading: busy, disabled: busy || !ready, danger }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      {children}
      {failed ? (
        <p data-testid={`ops-${id}-failed`} className="mt-2 text-sm text-[var(--color-text)]">
          {failed}
        </p>
      ) : null}
    </ModalShell>
  )
}
