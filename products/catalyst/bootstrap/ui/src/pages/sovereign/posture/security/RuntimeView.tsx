/**
 * RuntimeView — screen S5 of the posture hub (CMP-101), Security › Runtime:
 * what happened inside containers?
 *
 * The rows are route R13: one runtime finding per rule of the sensor and
 * workload, open or expected (an active waiver of runtime/<rule> covers the
 * workload). The sensor's side-car publishes its events to NATS and the API
 * reads the NATS of its own region only, so the detections of every other
 * region are not delivered: the screen names each such region and never
 * counts it clean. The query is pushed by the compliance stream (a change
 * frame of kind runtime); nothing here polls. While the API does not know
 * the findings (known false: its reading of the stream is lost or not
 * complete, or its cache has not synced) the screen says so with the reason,
 * lists the rows known last and counts nothing. A finding on a Pod the cache
 * did not hold reads "workload not known".
 *
 * Tiles: needs a decision (open findings; a filter), events in 24 hours,
 * workloads affected, the sensor, regions not delivered. A row opens the
 * drawer (open=<workload>|<rule>) with the newest ten events and their kept
 * fields.
 */
import { colsOf, toggleTile, type PostureState } from '../state'
import { errorSentence, useRuntimeView, workloadId, type RuntimeRow } from '../api'
import type { Hub } from '../PostureLayout'
import { DataTable } from '../kit/DataTable'
import { Drawer } from '../kit/Drawer'
import { Tile, Tiles } from '../kit/Tile'
import type { Column } from '../kit/table'

/** The sentence of a region whose detections do not reach the API. */
const NOT_DELIVERED = 'Runtime detections are not delivered from this region.'

const DAY_MS = 86_400_000

/** The id of a finding in open=: its workload and its rule. */
const findingKey = (r: RuntimeRow) => `${workloadId(r.subject)}|${r.rule}`

const workload = (r: RuntimeRow) => `${r.subject.kind} ${r.subject.namespace || '_'}/${r.subject.name}${r.unattributed ? ' (workload not known)' : ''}`

const COLUMNS: Column<RuntimeRow>[] = [
  { id: 'rule', label: 'Rule', value: (r) => r.rule },
  { id: 'priority', label: 'Priority', value: (r) => r.priority },
  { id: 'workload', label: 'Workload', value: workload },
  { id: 'runsAs', label: 'Runs as', value: (r) => r.runsAs || null },
  { id: 'events', label: 'Events', value: (r) => r.events },
  { id: 'firstSeen', label: 'First seen', value: (r) => r.firstSeen },
  { id: 'lastSeen', label: 'Last seen', value: (r) => r.lastSeen },
  { id: 'state', label: 'State', value: (r) => r.state },
]

/** The rows the table lists: the tile filter, then the kind and the free text of the filter bar. */
function keptRows(rows: RuntimeRow[], s: PostureState): RuntimeRow[] {
  const q = s.q.toLowerCase()
  return rows.filter(
    (r) => (s.tile !== 'open' || r.state === 'open') && (!s.kind || r.subject.kind === s.kind) && (!q || r.subject.name.toLowerCase().includes(q)),
  )
}

/** The events of the rows in the 24 hours before the instant at (the time the view was read), counted over the newest ten events each row holds. */
function eventsInDay(rows: RuntimeRow[], at: number): number {
  return rows.reduce((n, r) => n + r.last.filter((e) => at - Date.parse(e.time) < DAY_MS).length, 0)
}

export function RuntimeView({ hub }: { hub: Hub }) {
  const { sov, state: s, scope, region, go } = hub
  const view = useRuntimeView(sov, scope, region)
  if (view.error) return <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(view.error)}</p>
  const v = view.data
  const all = v?.items ?? []
  const open = all.filter((r) => r.state === 'open')
  const rows = keptRows(all, s)
  const opened = all.find((r) => findingKey(r) === s.open)
  // A count of findings that are not known is never shown: the tile reads n/a with the reason.
  const count = (n: number) => (v ? (v.known ? n : null) : undefined)
  const unknown = v && !v.known ? `Not known: ${v.reason}` : undefined
  return (
    <div data-testid="posture-runtime">
      <Tiles>
        <Tile
          id="runtime-open"
          label="Needs a decision"
          value={count(open.length)}
          reason={unknown}
          hint="open findings; an expected one has an active waiver"
          active={s.tile === 'open'}
          onToggle={() => go(toggleTile(s, 'open'))}
        />
        <Tile id="runtime-events" label="Events in 24 hours" value={count(eventsInDay(all, view.dataUpdatedAt))} reason={unknown} hint="before the view was read, over the newest ten events of each finding" />
        <Tile id="runtime-workloads" label="Workloads affected" value={count(new Set(open.map((r) => workloadId(r.subject))).size)} reason={unknown} />
        <Tile
          id="runtime-sensor"
          label="Sensor"
          value={v && (v.sensor.reporting ? undefined : null)}
          reason={v && !v.sensor.reporting ? 'The runtime sensor has not reported in 24 hours.' : undefined}
          hint={v?.sensor.lastEvent ? `last event ${v.sensor.lastEvent}` : 'no event yet'}
        >
          {v ? (v.sensor.reporting ? 'reporting' : 'not reporting') : undefined}
        </Tile>
        <Tile id="runtime-not-delivered" label="Regions not delivered" value={v && v.notDelivered.length} />
      </Tiles>
      {unknown ? (
        <p data-testid="posture-runtime-unknown" className="mb-3 text-xs text-[var(--color-text-dim)]">
          Runtime detections are not known now: {v?.reason}. The rows below are those known last.
        </p>
      ) : null}
      {v && v.notDelivered.length > 0 ? (
        <ul data-testid="posture-runtime-not-delivered" className="mb-3 text-xs text-[var(--color-text-dim)]">
          {v.notDelivered.map((c) => (
            <li key={c} data-testid="posture-runtime-region">
              <span className="font-medium">{c}</span>: {NOT_DELIVERED}
            </li>
          ))}
        </ul>
      ) : null}
      <DataTable
        testId="posture-runtime-findings"
        rows={rows}
        columns={COLUMNS}
        rowKey={findingKey}
        sort={s.sort}
        group={s.group}
        cols={colsOf(s)}
        onTable={(c) => go(c)}
        onRow={(r) => go({ open: findingKey(r) })}
        exportName="posture-runtime-findings"
        empty={v ? 'No runtime finding of this view matches the filters.' : 'Reading the runtime findings…'}
      />
      {s.open ? (
        <Drawer title={opened ? `${opened.rule}: ${workload(opened)}` : s.open} onClose={() => go({ open: '' })}>
          {!opened ? (
            <p data-testid="posture-runtime-gone" className="text-xs">This finding is no longer open or expected in this view.</p>
          ) : (
            <>
              <p className="mb-2 text-xs">
                Priority {opened.priority}, runs as {opened.runsAs || 'unknown'}, {opened.events} events from {opened.firstSeen} to {opened.lastSeen}, {opened.state}.
              </p>
              <table data-testid="posture-runtime-events" className="w-full text-xs">
                <thead>
                  <tr>
                    <th className="text-left">Time</th>
                    <th className="text-left">Process</th>
                    <th className="text-left">Event</th>
                    <th className="text-left">File</th>
                  </tr>
                </thead>
                <tbody>
                  {opened.last.map((e, i) => (
                    <tr key={`${e.time}-${i}`} data-testid="posture-runtime-event">
                      <td>{e.time}</td>
                      <td>{e.procName || '—'}</td>
                      <td>{e.evtType || '—'}</td>
                      <td>{e.fdName || '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </>
          )}
        </Drawer>
      ) : null}
    </div>
  )
}
