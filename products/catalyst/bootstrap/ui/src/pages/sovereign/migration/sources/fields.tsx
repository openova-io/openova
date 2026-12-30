/**
 * fields.tsx — the labelled inputs of the migration dialogs, and the shared
 * classes of their pages.
 */
import type { ReactNode } from 'react'

export const inputClass = 'w-full rounded border border-[var(--color-border)] bg-transparent px-2 py-1 text-sm'
export const primaryClass = 'rounded bg-[var(--color-accent)] px-3 py-1 text-xs text-white disabled:opacity-50'
export const buttonClass = 'rounded border border-[var(--color-border)] px-2 py-0.5 text-xs disabled:opacity-50'
export const cellClass = 'px-2 py-1 align-top'
export const rowClass = 'border-b border-[var(--color-border)]'
export const headClass = 'text-xs uppercase tracking-wide text-[var(--color-text-dim)]'

/** One labelled field; the label names the input for the screen reader. */
export function Field({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <label className="mb-2 block text-sm">
      <span className="mb-0.5 block text-xs font-semibold text-[var(--color-text-dim)]">{label}</span>
      {children}
      {hint ? <span className="mt-0.5 block text-xs text-[var(--color-text-dim)]">{hint}</span> : null}
    </label>
  )
}

/** The problems of a form, shown after the first save. */
export function Problems({ id, problems }: { id: string; problems: string[] }) {
  if (!problems.length) return null
  return (
    <ul data-testid={id} role="alert" className="mt-2 list-disc pl-5 text-xs text-[var(--color-danger,#b91c1c)]">
      {problems.map((p) => (
        <li key={p}>{p}</li>
      ))}
    </ul>
  )
}
