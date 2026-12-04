/**
 * DataTable — the one table of a screen of the posture hub (CMP-052):
 * sortable, groupable, paged on the server, a column chooser, and export of
 * the rows shown as CSV. Its state (sort, group, cols, page) is in the
 * address; the table only reads it and reports a change. A table of one
 * page of a longer list never orders it: the server sorts (serverSort), and
 * the groups and the export say that they hold the page.
 */
import { sortRows, toCSV, type Column, type TableChange } from './table'

export interface DataTableProps<R> {
  testId: string
  rows: R[]
  columns: Column<R>[]
  rowKey: (r: R) => string
  /** A column id, with '-' before it for the descending order; '' keeps the order of the rows. */
  sort: string
  /** The columns the server sorts by: given, the rows are in the server's order and only these columns offer a sort. */
  serverSort?: readonly string[]
  group: string
  /** The columns shown; none listed: every column. */
  cols: string[]
  onTable: (c: TableChange) => void
  onRow?: (r: R) => void
  /** The cursor of the next page of the server ('' on the last page). */
  nextCursor?: string
  /** Whether a page after the first is shown. */
  paged?: boolean
  onPage?: (cursor: string) => void
  exportName: string
  empty: string
}

function download(name: string, text: string) {
  if (typeof URL.createObjectURL !== 'function') return
  const a = document.createElement('a')
  a.href = URL.createObjectURL(new Blob([text], { type: 'text/csv' }))
  a.download = `${name}.csv`
  a.click()
  URL.revokeObjectURL(a.href)
}

export function DataTable<R>(p: DataTableProps<R>) {
  const shown = p.cols.length > 0 ? p.columns.filter((c) => p.cols.includes(c.id)) : p.columns
  const rows = p.serverSort ? p.rows : sortRows(p.rows, p.columns, p.sort)
  const onePage = !!p.onPage && (!!p.paged || !!p.nextCursor)
  const groupCol = p.columns.find((c) => c.id === p.group)
  const groups: Array<[string, R[]]> = []
  for (const r of rows) {
    const g = groupCol ? String(groupCol.value(r) ?? '—') : ''
    const last = groups.find(([k]) => k === g)
    if (last) last[1].push(r)
    else groups.push([g, [r]])
  }
  const toggleCol = (id: string) => {
    const next = shown.some((c) => c.id === id) ? shown.filter((c) => c.id !== id) : p.columns.filter((c) => c.id === id || shown.includes(c))
    p.onTable({ cols: next.length === p.columns.length ? '' : next.map((c) => c.id).join(',') })
  }
  return (
    <div data-testid={p.testId}>
      <div className="mb-2 flex flex-wrap items-center gap-3 text-xs text-[var(--color-text-dim)]">
        <label>
          Group by{' '}
          <select data-testid={`${p.testId}-group`} value={p.group} onChange={(e) => p.onTable({ group: e.target.value })}>
            <option value="">none</option>
            {p.columns.map((c) => (
              <option key={c.id} value={c.id}>{c.label}</option>
            ))}
          </select>
        </label>
        <details>
          <summary data-testid={`${p.testId}-columns`}>Columns</summary>
          {p.columns.map((c) => (
            <label key={c.id} className="mr-2">
              <input type="checkbox" checked={shown.includes(c)} onChange={() => toggleCol(c.id)} /> {c.label}
            </label>
          ))}
        </details>
        <button type="button" data-testid={`${p.testId}-csv`} onClick={() => download(p.exportName, toCSV(shown, rows))}>
          {onePage ? 'Export this page as CSV' : 'Export CSV'}
        </button>
      </div>
      <table className="w-full text-sm">
        <thead className="text-xs text-[var(--color-text-dim)]">
          <tr className="border-b border-[var(--color-border)] text-left">
            {shown.map((c) => (
              <th key={c.id} className="px-2 py-1">
                {p.serverSort && !p.serverSort.includes(c.id) ? (
                  c.label
                ) : (
                  <button
                    type="button"
                    data-testid={`${p.testId}-sort-${c.id}`}
                    onClick={() => p.onTable({ sort: p.sort === c.id ? `-${c.id}` : p.sort === `-${c.id}` ? '' : c.id })}
                  >
                    {c.label}
                    {p.sort === c.id ? ' ▲' : p.sort === `-${c.id}` ? ' ▼' : ''}
                  </button>
                )}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.length === 0 ? (
            <tr>
              <td colSpan={shown.length} data-testid={`${p.testId}-empty`} className="px-2 py-3 text-[var(--color-text-dim)]">{p.empty}</td>
            </tr>
          ) : null}
          {groups.map(([g, rs]) => [
            groupCol ? (
              <tr key={`g:${g}`} className="bg-[var(--color-bg)]">
                <td colSpan={shown.length} className="px-2 py-1 text-xs font-semibold">{groupCol.label}: {g} ({rs.length}{onePage ? ' on this page' : ''})</td>
              </tr>
            ) : null,
            ...rs.map((r) => (
              <tr
                key={p.rowKey(r)}
                data-testid={`${p.testId}-row`}
                data-key={p.rowKey(r)}
                onClick={p.onRow ? () => p.onRow?.(r) : undefined}
                className={`border-t border-[var(--color-border)] align-top ${p.onRow ? 'cursor-pointer hover:bg-[var(--color-surface-hover)]' : ''}`}
              >
                {shown.map((c) => (
                  <td key={c.id} data-col={c.id} className="px-2 py-1">{c.render ? c.render(r) : (c.value(r) ?? '—')}</td>
                ))}
              </tr>
            )),
          ])}
        </tbody>
      </table>
      {p.onPage && (p.paged || p.nextCursor) ? (
        <div className="mt-2 flex gap-3 text-xs">
          {p.paged ? <button type="button" data-testid={`${p.testId}-first`} onClick={() => p.onPage?.('')}>First page</button> : null}
          {p.nextCursor ? <button type="button" data-testid={`${p.testId}-next`} onClick={() => p.onPage?.(p.nextCursor ?? '')}>Next page</button> : null}
        </div>
      ) : null}
    </div>
  )
}
