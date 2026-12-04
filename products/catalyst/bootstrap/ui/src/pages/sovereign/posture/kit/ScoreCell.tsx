/**
 * ScoreCell — a score of the posture hub (CMP-052): the number, its level
 * and a bar. A score that is not measured (null) is written "n/a" with the
 * reason the model gives, in grey, and never drawn as a full or an empty bar.
 */
import { scoreTone } from './table'

export interface ScoreCellProps {
  value: number | null | undefined
  level?: string
  /** The reason of a score that is not measured (the model's naText). */
  reason?: string
  testId?: string
}

export function ScoreCell({ value, level, reason, testId }: ScoreCellProps) {
  if (value === undefined) return <span data-testid={testId} className="text-[var(--color-text-dim)]">…</span>
  if (value === null) {
    return (
      <span data-testid={testId} data-na="true" className="text-[var(--color-text-dim)]">
        <span className="font-mono">n/a</span>
        {reason ? <span data-testid={testId ? `${testId}-reason` : undefined} className="ml-1 text-xs">{reason}</span> : null}
      </span>
    )
  }
  return (
    <span data-testid={testId} data-score={value} className="inline-flex items-center gap-2">
      <span className="font-mono font-semibold text-[var(--color-text-strong)]">{value}</span>
      {level ? <span className="text-xs text-[var(--color-text-dim)]">{level}</span> : null}
      <span aria-hidden="true" className="inline-block h-1.5 w-16 rounded-sm bg-[var(--color-bg)]">
        <span className="block h-1.5 rounded-sm" style={{ width: `${value}%`, background: scoreTone(value) }} />
      </span>
    </span>
  )
}
