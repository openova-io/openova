/**
 * kit.test.tsx — the parts of the posture hub (CMP-052): a score that is not
 * measured is "n/a" with its reason and no bar; a tile filters on the first
 * click and reports it; the table sorts, groups, chooses columns and exports.
 */
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { ScoreCell } from './ScoreCell'
import { Tile } from './Tile'
import { DataTable } from './DataTable'
import { sortRows, toCSV, type Column } from './table'

afterEach(cleanup)

describe('ScoreCell', () => {
  it('a score that is not measured reads n/a with the reason and draws no bar', () => {
    render(<ScoreCell testId="s" value={null} reason="No workload in view has a probe result." />)
    expect(screen.getByTestId('s').textContent).toBe('n/aNo workload in view has a probe result.')
    expect(screen.getByTestId('s').getAttribute('data-score')).toBeNull()
    expect(screen.getByTestId('s').querySelector('[aria-hidden="true"]')).toBeNull()
  })

  it('a score reads its number and level and draws a bar of its width', () => {
    render(<ScoreCell testId="s" value={71} level="L3" />)
    expect(screen.getByTestId('s').textContent).toBe('71L3')
    expect((screen.getByTestId('s').querySelector('[aria-hidden="true"] span') as HTMLElement).style.width).toBe('71%')
  })
})

describe('Tile', () => {
  it('a tile that filters is a button that reports its click and whether it is on; n/a shows its reason', () => {
    const toggle = vi.fn()
    render(<Tile id="m" label="Mandatory checks failing" value={null} reason="The route answered HTTP 503." active onToggle={toggle} />)
    fireEvent.click(screen.getByTestId('posture-tile-m'))
    expect(toggle).toHaveBeenCalledTimes(1)
    expect(screen.getByTestId('posture-tile-m').getAttribute('aria-pressed')).toBe('true')
    expect(screen.getByTestId('posture-tile-m-value').textContent).toBe('n/a')
    expect(screen.getByTestId('posture-tile-m-reason').textContent).toBe('The route answered HTTP 503.')
  })
})

interface R {
  name: string
  score: number | null
  team: string
}
const columns: Column<R>[] = [
  { id: 'name', label: 'Name', value: (r) => r.name },
  { id: 'score', label: 'Score', value: (r) => r.score },
  { id: 'team', label: 'Team', value: (r) => r.team },
]
const rows: R[] = [
  { name: 'b', score: 40, team: 'x' },
  { name: 'a', score: null, team: 'y' },
  { name: 'c', score: 90, team: 'x' },
]

describe('table rules', () => {
  it('sorts by a column either way, a row without a value last in both', () => {
    expect(sortRows(rows, columns, 'score').map((r) => r.name)).toEqual(['b', 'c', 'a'])
    expect(sortRows(rows, columns, '-score').map((r) => r.name)).toEqual(['c', 'b', 'a'])
    expect(sortRows(rows, columns, '').map((r) => r.name)).toEqual(['b', 'a', 'c'])
  })

  it('exports a header of labels and one line per row, quoting a field with a comma or a quote', () => {
    expect(toCSV(columns, [{ name: 'a,"b"', score: null, team: 'x' }])).toBe('Name,Score,Team\n"a,""b""",,x\n')
  })
})

describe('DataTable', () => {
  function mount(p: { sort?: string; group?: string; cols?: string[] }) {
    const onTable = vi.fn()
    render(<DataTable testId="t" rows={rows} columns={columns} rowKey={(r) => r.name} sort={p.sort ?? ''} group={p.group ?? ''} cols={p.cols ?? []} onTable={onTable} exportName="t" empty="none" />)
    return onTable
  }

  it('lists the rows in the sort of the address; a header click asks for the ascending sort, then the descending one, then none', () => {
    const asked: unknown[] = []
    for (const sort of ['', 'score', '-score']) {
      const onTable = mount({ sort })
      asked.push(screen.getAllByTestId('t-row').map((r) => r.getAttribute('data-key')).join(''))
      fireEvent.click(screen.getByTestId('t-sort-score'))
      asked.push(onTable.mock.calls[0][0])
      cleanup()
    }
    expect(asked).toEqual(['bac', { sort: 'score' }, 'bca', { sort: '-score' }, 'cba', { sort: '' }])
  })

  it('groups the rows under one line per value, and shows only the columns chosen', () => {
    mount({ group: 'team', cols: ['name'] })
    expect(screen.getByTestId('t').querySelector('tbody')?.textContent).toBe('Team: x (2)bcTeam: y (1)a')
    expect(screen.getAllByRole('columnheader').map((h) => h.textContent)).toEqual(['Name'])
  })

  it('a page of a longer list keeps the order of the server, offers a sort on its columns only, and its groups and export say they hold the page', () => {
    render(<DataTable testId="t" rows={rows} columns={columns} rowKey={(r) => r.name} sort="-score" serverSort={['name', 'score']} group="" cols={[]} onTable={vi.fn()} nextCursor="n" onPage={vi.fn()} exportName="t" empty="none" />)
    expect(screen.getAllByTestId('t-row').map((r) => r.getAttribute('data-key')).join('')).toBe('bac')
    expect(screen.getByTestId('t-sort-score').textContent).toBe('Score ▼')
    expect(screen.queryByTestId('t-sort-team')).toBeNull()
    expect(screen.getByTestId('t-csv').textContent).toBe('Export this page as CSV')
    cleanup()
    render(<DataTable testId="t" rows={rows} columns={columns} rowKey={(r) => r.name} sort="" serverSort={['name']} group="team" cols={['name']} onTable={vi.fn()} paged onPage={vi.fn()} exportName="t" empty="none" />)
    expect(screen.getByTestId('t').querySelector('tbody')?.textContent).toBe('Team: x (2 on this page)bcTeam: y (1 on this page)a')
  })

  it('a column unticked in the chooser is reported as the list of the others', () => {
    const onTable = mount({})
    fireEvent.click(screen.getAllByRole('checkbox')[1])
    expect(onTable).toHaveBeenCalledWith({ cols: 'name,team' })
  })
})
