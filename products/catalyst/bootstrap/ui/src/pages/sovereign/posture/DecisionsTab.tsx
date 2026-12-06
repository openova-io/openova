/**
 * DecisionsTab — screen S10 of the posture hub (CMP-082), /posture/decisions:
 * what have I asked for, and what waits for me?
 *
 * Tiles, each a filter (tile=): Mine (route R8 ?mine=true), Waiting for me
 * (?toDecide=true: the API decides who waits), Active waivers and Expiring
 * in 14 days and Overdue fixes (every decision, R8; the last the remediation
 * requests past their due day by the server's clock, CMP-085). Every count
 * and list has three answers: a
 * value, none (only when its read succeeded and returned none), and not
 * known with the reason (the read failed, or is still in flight). One row per
 * decision: type, check, scope, reason, requested by, state, the day a
 * waiver ends or a remediation request is due, and the region its state was
 * read from. A row opens the drawer
 * (open=<name>) with the steps and the actions of this session.
 *
 * The lists are pushed by the compliance stream: a decision the regions
 * applied sends a change frame and the lists are read again; while the
 * stream is not connected they are read again every minute, and the screen
 * says so.
 */
import { useDecisions, errorSentence, type DecisionRow } from './api'
import type { Hub } from './PostureLayout'
import { colsOf, toggleTile } from './state'
import { DecisionDrawer } from './DecisionDrawer'
import { expiringSoon, filtersNotApplied, keptDecisions, scopeText, stateLabel, typeLabel, useDecisionsFor, useMe, useWaiverModel } from './decisions'
import { DataTable } from './kit/DataTable'
import { Tile, Tiles } from './kit/Tile'
import type { Column } from './kit/table'

const COLUMNS: Column<DecisionRow>[] = [
  { id: 'type', label: 'Type', value: (d) => typeLabel(d) },
  { id: 'check', label: 'Check', value: (d) => d.target.check },
  { id: 'scope', label: 'Scope', value: (d) => scopeText(d) },
  { id: 'reason', label: 'Reason', value: (d) => `${d.reason.code}: ${d.reason.text}` },
  { id: 'requestedBy', label: 'Requested by', value: (d) => d.requestedBy.name || d.requestedBy.email },
  { id: 'state', label: 'State', value: (d) => stateLabel(d) },
  { id: 'expires', label: 'Ends or due', value: (d) => (d.decision === 'remediate' ? (d.dueAt ?? null) : d.expiresAt) },
  { id: 'region', label: 'State read from', value: (d) => d.cluster || null },
]

type Read = { data?: DecisionRow[]; error: Error | null }

/** The tiles of S10, each a filter of the table, and the sentence of its list when the read returned none. */
const TILES = {
  mine: { label: 'Mine', none: 'You have asked for no decision.' },
  waiting: { label: 'Waiting for me', none: 'No decision waits for your verdict.' },
  active: { label: 'Active waivers', none: 'No waiver is active.' },
  expiring: { label: 'Expiring in 14 days', none: 'No active waiver ends in the next 14 days.' },
  overdue: { label: 'Overdue fixes', none: 'No remediation request is overdue.' },
} as const

type TileId = keyof typeof TILES

export function DecisionsTab({ hub }: { hub: Hub }) {
  const { sov, state: s, go } = hub
  const all = useDecisions(sov)
  const mine = useDecisionsFor(sov, 'mine')
  const waiting = useDecisionsFor(sov, 'toDecide')
  const me = useMe()
  const model = useWaiverModel(sov)
  // The clock of the read of every decision: a render stays a function of what was read.
  const now = all.dataUpdatedAt
  const sources: Record<TileId, { read: Read; keep: (d: DecisionRow) => boolean }> = {
    mine: { read: mine, keep: () => true },
    waiting: { read: waiting, keep: () => true },
    active: { read: all, keep: (d) => d.decision === 'waive' && d.state === 'active' },
    expiring: { read: all, keep: (d) => expiringSoon(d, now) },
    overdue: { read: all, keep: (d) => d.decision === 'remediate' && d.state === 'overdue' },
  }
  /** The rows of a list the filters keep: undefined while it is read, null when the read failed. */
  const rowsOf = (id: TileId | '') => {
    const { read, keep } = id ? sources[id] : { read: all, keep: () => true }
    if (read.error) return null
    if (!read.data) return undefined
    return { ...keptDecisions(read.data.filter(keep), s), read: read.data.filter(keep).length }
  }
  const tile = (Object.keys(TILES) as TileId[]).find((t) => t === s.tile) ?? ''
  const shown = rowsOf(tile)
  const source = tile ? sources[tile].read : all
  const notApplied = filtersNotApplied(s)
  const opened = s.open ? [all, mine, waiting].map((q) => q.data?.find((d) => d.name === s.open)).find(Boolean) : undefined
  const empty = !shown ? '' : shown.read === 0 ? (tile ? TILES[tile].none : 'No decision has been asked for in this Sovereign.') : 'No decision of this list matches the filters.'

  return (
    <div data-testid="posture-decisions">
      <Tiles>
        {(Object.keys(TILES) as TileId[]).map((id) => {
          const r = rowsOf(id)
          return (
            <Tile
              key={id}
              id={`decisions-${id}`}
              label={TILES[id].label}
              value={r === null ? null : r?.rows.length}
              reason={r === null ? `Not known: ${errorSentence(sources[id].read.error)}` : undefined}
              active={s.tile === id}
              onToggle={() => go(toggleTile(s, id))}
            />
          )
        })}
      </Tiles>
      {all.data && !all.live ? (
        <p data-testid="posture-decisions-live" className="mb-2 text-xs text-[var(--color-text-dim)]">
          Not live: the compliance stream is not connected, so the decisions are read again every minute.
        </p>
      ) : null}
      {notApplied.length > 0 ? (
        <p data-testid="posture-decisions-filters" className="mb-2 text-xs text-[var(--color-text-dim)]">
          The filters {notApplied.join(', ')} do not apply here: a decision names an Organization, a namespace and a workload.
        </p>
      ) : null}
      {shown && shown.otherRegion > 0 ? (
        <p data-testid="posture-decisions-other-region" className="mb-2 text-xs text-[var(--color-text-dim)]">
          {shown.otherRegion} decision{shown.otherRegion === 1 ? ' is' : 's are'} left out: catalyst-api read {shown.otherRegion === 1 ? 'its state' : 'their state'} from another region than {s.region || s.wl.split('/')[0]}.
        </p>
      ) : null}
      {shown === null ? (
        <p data-testid="posture-decisions-error" className="text-sm text-[var(--color-text-dim)]">
          The decisions are not known: {errorSentence(source.error)}
        </p>
      ) : (
        <DataTable
          testId="posture-decisions-table"
          rows={shown?.rows ?? []}
          columns={COLUMNS}
          rowKey={(d) => d.name}
          sort={s.sort}
          group={s.group}
          cols={colsOf(s)}
          onTable={(c) => go(c)}
          onRow={(d) => go({ open: d.name })}
          exportName="posture-decisions"
          empty={shown ? empty : 'Reading the decisions…'}
        />
      )}
      {s.open ? (
        opened ? (
          <DecisionDrawer sov={sov} d={opened} me={me} model={model} onClose={() => go({ open: '' })} />
        ) : (
          <p data-testid="posture-decision-missing" className="mt-2 text-xs text-[var(--color-text-dim)]">
            {all.error
              ? `The decision ${s.open} is not known: ${errorSentence(all.error)}`
              : !all.data
                ? `Reading the decision ${s.open}…`
                : `The decision ${s.open} is not listed: catalyst-api has not read it from any region yet, or it does not exist.`}
          </p>
        )
      ) : null}
    </div>
  )
}
