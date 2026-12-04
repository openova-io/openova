/**
 * table.ts — the rules of the tables and scores of the posture hub
 * (CMP-052), apart from the components that draw them.
 */
import type { ReactNode } from 'react'

export interface Column<R> {
  id: string
  label: string
  /** The value the table sorts, groups and exports by (null: none). */
  value: (r: R) => string | number | null
  render?: (r: R) => ReactNode
}

export interface TableChange {
  sort?: string
  group?: string
  cols?: string
}

function compare(a: string | number | null, b: string | number | null): number {
  if (a === b) return 0
  if (a === null) return 1
  if (b === null) return -1
  return typeof a === 'number' && typeof b === 'number' ? a - b : String(a).localeCompare(String(b))
}

/** The rows in the order of a sort of the address ('-' before the column: descending). A row without a value is last in either order. */
export function sortRows<R>(rows: R[], columns: Column<R>[], sort: string): R[] {
  const desc = sort.startsWith('-')
  const col = columns.find((c) => c.id === (desc ? sort.slice(1) : sort))
  if (!col) return rows
  return [...rows].sort((x, y) => {
    const [a, b] = [col.value(x), col.value(y)]
    if (a === null || b === null) return compare(a, b)
    return desc ? compare(b, a) : compare(a, b)
  })
}

/** The CSV of the rows: one header line of labels, one line per row; a field with a comma, a quote or a line break is quoted. */
export function toCSV<R>(columns: Column<R>[], rows: R[]): string {
  const field = (v: string | number | null) => {
    const s = v === null ? '' : String(v)
    return /[",\n]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s
  }
  return [columns.map((c) => field(c.label)).join(','), ...rows.map((r) => columns.map((c) => field(c.value(r))).join(','))].join('\n') + '\n'
}

/** The colour of a score: green from 90, amber from 60, red below. */
export function scoreTone(value: number): string {
  if (value >= 90) return 'var(--color-success, #22c55e)'
  if (value >= 60) return 'var(--color-warning, #f59e0b)'
  return 'var(--color-danger, #ef4444)'
}
