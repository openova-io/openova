/**
 * Tile — one tile of the posture hub (CMP-052). A tile that filters is a
 * button: a click sets its filter, a second click clears it (aria-pressed
 * tells which). A value that is not measured (null) reads "n/a" with the
 * reason; undefined is a value still being read.
 */
import type { ReactNode } from 'react'

export interface TileProps {
  id: string
  label: string
  value?: number | null
  reason?: string
  /** One line under the value: what is counted. */
  hint?: string
  active?: boolean
  onToggle?: () => void
  /** Replaces the number (the Posture tile shows a score). */
  children?: ReactNode
}

export function Tile({ id, label, value, reason, hint, active, onToggle, children }: TileProps) {
  const body = (
    <>
      <span className="block text-xs text-[var(--color-text-dim)]">{label}</span>
      <span data-testid={`posture-tile-${id}-value`} className="block text-xl font-semibold text-[var(--color-text-strong)]">
        {children ?? (value === undefined ? '…' : value === null ? 'n/a' : value)}
      </span>
      {value === null && reason ? (
        <span data-testid={`posture-tile-${id}-reason`} className="block text-xs text-[var(--color-text-dim)]">{reason}</span>
      ) : hint ? (
        <span className="block text-xs text-[var(--color-text-dim)]">{hint}</span>
      ) : null}
    </>
  )
  const cls = `min-w-[9rem] flex-1 rounded-md border p-3 text-left ${active ? 'border-[var(--color-accent)] bg-[var(--color-surface-hover)]' : 'border-[var(--color-border)] bg-[var(--color-bg-2)]'}`
  return onToggle ? (
    <button type="button" data-testid={`posture-tile-${id}`} aria-pressed={!!active} onClick={onToggle} className={cls}>
      {body}
    </button>
  ) : (
    <div data-testid={`posture-tile-${id}`} className={cls}>
      {body}
    </div>
  )
}

export function Tiles({ children }: { children: ReactNode }) {
  return <div className="mb-4 flex flex-wrap gap-3" data-testid="posture-tiles">{children}</div>
}
