/**
 * HistoryTab — screen S13 of the posture hub (CMP-131), History: how has the
 * posture of this scope moved day by day, and what changed between two days?
 *
 * Route R16 reads the daily posture snapshots committed to the fleet
 * repository: the overall of the scope, and the value of the selected axis,
 * in the snapshot of each day of the window (today included) with the commit
 * that holds it; the days since the first snapshot that have none (a missed
 * day is never filled in afterwards, so it stays a gap); and, with two dates
 * from= and to=, every scope whose overall differs between those snapshots.
 * A snapshot holds the Sovereign, its regions, Organizations, Environments
 * and Applications: a namespace or a workload has no history, and the screen
 * says so instead of reading. Route R20 takes the snapshot of the day now; it
 * is offered to a sovereign-admin while the day has none, and the screen
 * shows the server's sentence for what it answers.
 */
import { useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { authedFetch } from '@/shared/lib/authedFetch'
import { base, errorSentence, getJSON, SOVEREIGN, url, useRoute } from './api'
import { useMe } from './decisions'
import type { Hub } from './PostureLayout'

/** The scope in the snapshot of one day; held false: that snapshot holds no posture of the scope. */
interface HistoryPoint {
  date: string
  held: boolean
  overall: number | null
  value: number | null
  commit: string | null
}

/**
 * A scope whose overall differs between the two snapshots; held false on the side whose snapshot does not hold
 * the scope. A row names no region: a region's row is the region itself (scope region, id its name).
 */
interface CompareRow {
  scope: string
  id: string
  from: number | null
  fromHeld: boolean
  to: number | null
  toHeld: boolean
}

interface HistoryAnswer {
  window: { from: string; to: string }
  first: string | null
  points: HistoryPoint[]
  gaps: string[]
  compare: CompareRow[] | null
}

/** The windows the screen offers, in days, written <days>d in the key view (a bare number is quoted by the router); the route takes 1 to 366. */
const WINDOWS = ['7', '30', '90', '366']
const DEFAULT_DAYS = '30'
const windowOf = (view: string) => (view.endsWith('d') && WINDOWS.includes(view.slice(0, -1)) ? view.slice(0, -1) : DEFAULT_DAYS)

const dim = 'text-[var(--color-text-dim)]'
const score = (v: number | null) => (v === null ? 'n/a' : String(v))

export function HistoryTab({ hub }: { hub: Hub }) {
  const { sov, scope, state: s, go } = hub
  const days = windowOf(s.view)
  const narrow = scope?.scope === 'namespace' || scope?.scope === 'workload'
  // A snapshot holds a region at the scope of the Sovereign only: route R16 refuses a region with any other scope.
  const regional = !narrow && !!s.region && !!scope && scope.scope !== 'sovereign'
  // A comparison is asked for once both days are chosen: the route refuses one without the other.
  const pair = s.from && s.to ? { from: s.from, to: s.to } : { from: '', to: '' }
  const read = useRoute(
    sov,
    ['history', s.region, days, s.axis, pair.from, pair.to],
    narrow || regional ? null : scope,
    () => getJSON<HistoryAnswer>(url(sov, '/history', scope ?? SOVEREIGN, s.region, { days, axis: s.axis, ...pair })),
    false,
  )
  if (narrow) {
    return (
      <p data-testid="posture-history-narrow" className={`text-sm ${dim}`}>
        A snapshot holds the Sovereign, its regions, Organizations, Environments and Applications: clear the Namespace filter and the workload to read the history.
      </p>
    )
  }
  if (regional) {
    return (
      <p data-testid="posture-history-regional" className={`text-sm ${dim}`}>
        A snapshot holds a region as a whole only: clear the Region filter to read the history of this scope across every region, or the Organization, Environment and Application filters to read the history of the region.
      </p>
    )
  }
  const h = read.data
  return (
    <div data-testid="posture-history">
      <div className="mb-2 flex items-center gap-2 text-xs">
        <span className={dim}>Days</span>
        {WINDOWS.map((d) => (
          <button
            key={d}
            type="button"
            data-testid={`posture-history-days-${d}`}
            aria-pressed={d === days}
            onClick={() => go({ view: d === DEFAULT_DAYS ? '' : `${d}d` })}
            className={d === days ? 'font-semibold underline' : dim}
          >
            {d}
          </button>
        ))}
      </div>
      {read.error ? (
        <>
          <p data-testid="posture-error" className={`text-sm ${dim}`}>The history is not read: {errorSentence(read.error)}</p>
          {/* The two days stay on the screen: a day the route does not hold (404) is chosen again or cleared here. */}
          <Compare hub={hub} dates={[]} rows={undefined} />
        </>
      ) : !h ? (
        <p data-testid="posture-history-loading" className="text-sm">Reading the snapshots…</p>
      ) : (
        <>
          <p data-testid="posture-history-window" className={`text-xs ${dim}`}>
            The snapshots of {h.window.from} to {h.window.to}.{' '}
            {h.first ? `The first snapshot is of ${h.first}.` : 'No posture snapshot is committed yet: the first is taken after midnight UTC.'}
          </p>
          {h.gaps.length > 0 ? (
            <p data-testid="posture-history-gaps" className={`text-xs ${dim}`}>
              No snapshot was taken on {h.gaps.length === 1 ? 'one day' : `${h.gaps.length} days`}, and none ever will be: {h.gaps.join(', ')}.
            </p>
          ) : null}
          <TakeSnapshot sov={sov} today={h.window.to} held={h.points.some((p) => p.date === h.window.to)} />
          {h.points.length === 0 ? (
            <p data-testid="posture-history-none" className="text-sm">No snapshot of these days is committed.</p>
          ) : (
            <Points points={h.points} axis={s.axis} />
          )}
          <Compare hub={hub} dates={h.points.map((p) => p.date)} rows={h.compare} />
        </>
      )}
    </div>
  )
}

function Points({ points, axis }: { points: HistoryPoint[]; axis: string }) {
  return (
    <table data-testid="posture-history-points" className="mb-4 text-sm">
      <thead>
        <tr className={`text-left text-xs ${dim}`}>
          <th className="pr-4">Day</th>
          <th className="pr-4">Overall</th>
          {axis ? <th className="pr-4">{axis}</th> : null}
          <th>Commit</th>
        </tr>
      </thead>
      <tbody>
        {points.map((p) => (
          <tr key={p.date} data-testid="posture-history-row" data-date={p.date}>
            <td data-col="date" className="pr-4">{p.date}</td>
            <td data-col="overall" className="pr-4">{p.held ? score(p.overall) : 'not in this snapshot'}</td>
            {axis ? <td data-col="value" className="pr-4">{p.held ? score(p.value) : 'not in this snapshot'}</td> : null}
            <td data-col="commit" className="font-mono text-xs">{p.commit ? p.commit.slice(0, 12) : 'not known'}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}

/** Two snapshots, from= and to=: the scopes whose overall differs between them; rows undefined: the comparison is not read. */
function Compare({ hub, dates, rows }: { hub: Hub; dates: string[]; rows: CompareRow[] | null | undefined }) {
  const { state: s, go } = hub
  const pick = (key: 'from' | 'to', value: string) => (
    <label className={`text-xs ${dim}`}>
      {key === 'from' ? 'From' : 'To'}{' '}
      <select data-testid={`posture-history-${key}`} value={value} onChange={(e) => go({ [key]: e.target.value })}>
        <option value="">none</option>
        {[...new Set([...dates, value].filter(Boolean))].sort().map((d) => (
          <option key={d} value={d}>{d}</option>
        ))}
      </select>
    </label>
  )
  return (
    <section data-testid="posture-history-compare" className="rounded-md border border-[var(--color-border)] p-3">
      <h3 className="mb-2 text-sm font-semibold text-[var(--color-text-strong)]">Compare two snapshots</h3>
      <div className="mb-2 flex gap-3">
        {pick('from', s.from)}
        {pick('to', s.to)}
      </div>
      {!s.from || !s.to ? (
        <p data-testid="posture-history-compare-hint" className={`text-xs ${dim}`}>Choose two days to list the scopes whose overall changed between them.</p>
      ) : !rows ? null : rows.length === 0 ? (
        <p data-testid="posture-history-compare-none" className="text-sm">No scope's overall differs between {s.from} and {s.to}.</p>
      ) : (
        <table data-testid="posture-history-compare-rows" className="text-sm">
          <thead>
            <tr className={`text-left text-xs ${dim}`}>
              <th className="pr-4">Scope</th>
              <th className="pr-4">{s.from}</th>
              <th>{s.to}</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={`${r.scope}|${r.id}`} data-testid="posture-history-compare-row" data-key={`${r.scope}|${r.id}`}>
                <td data-col="scope" className="pr-4">{r.scope === 'sovereign' ? 'Sovereign' : `${r.scope} ${r.id}`}</td>
                <td data-col="from" className="pr-4">{r.fromHeld ? score(r.from) : 'not in this snapshot'}</td>
                <td data-col="to">{r.toHeld ? score(r.to) : 'not in this snapshot'}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  )
}

/** Route R20: a sovereign-admin takes the snapshot of the day now, while the day has none. */
function TakeSnapshot({ sov, today, held }: { sov: string; today: string; held: boolean }) {
  const me = useMe()
  const qc = useQueryClient()
  const [said, say] = useState('')
  const [busy, setBusy] = useState(false)
  if (held || !me.data?.approver) return said ? <p data-testid="posture-history-taken" className="mb-2 text-xs">{said}</p> : null
  const take = async () => {
    setBusy(true)
    try {
      const res = await authedFetch(`${base(sov)}/snapshot`, { method: 'POST', headers: { Accept: 'application/json' } })
      const out = ((await res.json().catch(() => null)) ?? {}) as { commit?: string; date?: string; detail?: string; message?: string }
      say(res.ok ? `The snapshot of ${out.date ?? today} is committed: ${(out.commit ?? '').slice(0, 12)}.` : `No snapshot was taken: ${out.detail ?? out.message ?? `HTTP ${res.status}`}`)
    } catch (e) {
      say(`No snapshot was taken: ${e instanceof Error ? e.message : String(e)}`)
    }
    setBusy(false)
    void qc.invalidateQueries({ queryKey: ['posture', sov, 'history'] })
  }
  return (
    <div className="mb-2 flex items-center gap-2 text-xs">
      <button type="button" data-testid="posture-history-take" disabled={busy} onClick={() => void take()} className="rounded border border-[var(--color-border)] px-2 py-0.5">
        Take the snapshot of {today} now
      </button>
      {said ? <span data-testid="posture-history-taken">{said}</span> : null}
    </div>
  )
}
