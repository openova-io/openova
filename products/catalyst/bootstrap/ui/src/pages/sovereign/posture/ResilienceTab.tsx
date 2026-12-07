/**
 * ResilienceTab — screen S8 of the posture hub (CMP-113), Resilience: can
 * this scope be restored, and does each Application run where it should?
 *
 * Route R14 answers four views of the scope. Schedules: each backup schedule
 * of the backup tool and of the database operator that covers a subject of
 * the scope, judged by rule B at the time of the request, with its last
 * success, its newest run and the instant it fails without a new success.
 * Locations: the storage locations of the backup tool. Continuity: each
 * Continuum that governs an Application of the scope, what its controller
 * wrote in its status and rule C on it (check continuity-healthy). Regions:
 * the region separation the Sovereign object states (route self) and, for
 * each Continuum, the regions it spans, its committed Primary and the
 * Primary its spec desires.
 *
 * The screen only reads: no control of it writes a topology object or moves
 * a Primary. A kind the API does not hold reads as not read with its reason,
 * never as an empty list or a zero.
 */
import { useQuery } from '@tanstack/react-query'
import { SELF_QUERY_KEY, fetchSovereignSelf, type SovereignSelf } from '@/shared/lib/sovereignSelf'
import { colsOf, toggleTile } from './state'
import {
  errorSentence,
  useResilienceView,
  type ContinuityRow,
  type ResilienceLocation,
  type ResilienceSchedule,
  type ResilienceSummary,
  type ResilienceView,
} from './api'
import type { Hub } from './PostureLayout'
import { DataTable } from './kit/DataTable'
import { Drawer } from './kit/Drawer'
import { Tile, Tiles } from './kit/Tile'
import type { Column } from './kit/table'

const VIEWS = ['schedules', 'locations', 'continuity', 'regions'] as const
type View = (typeof VIEWS)[number]
const TITLES: Record<View, string> = { schedules: 'Schedules', locations: 'Locations', continuity: 'Continuity', regions: 'Regions' }
const viewOf = (v: string): View => (VIEWS as readonly string[]).includes(v) ? (v as View) : 'schedules'

/** The kinds whose absence leaves a schedule unjudged: the schedules and the runs of both engines. */
const SCHEDULE_KINDS = ['veleroschedule', 'velerobackup', 'cnpgscheduledbackup', 'cnpgbackup']
const LOCATION_KIND = 'velerobackupstoragelocation'

const dim = 'text-[var(--color-text-dim)]'
const yesNo = (b: boolean) => (b ? 'yes' : 'no')
const scheduleKey = (r: ResilienceSchedule) => `${r.engine}|${r.namespace}/${r.name}`
const continuumKey = (r: ContinuityRow) => `${r.namespace}/${r.name}`

const SCHEDULE_COLUMNS: Column<ResilienceSchedule>[] = [
  { id: 'name', label: 'Schedule', value: (r) => `${r.namespace}/${r.name}` },
  { id: 'engine', label: 'Engine', value: (r) => r.engine },
  { id: 'expression', label: 'Expression', value: (r) => r.expression },
  { id: 'paused', label: 'Paused', value: (r) => yesNo(r.paused) },
  { id: 'result', label: 'Rule B', value: (r) => r.result },
  { id: 'lastSuccess', label: 'Last success', value: (r) => r.lastSuccess?.finished ?? null, render: (r) => r.lastSuccess?.finished ?? 'none' },
  { id: 'deadline', label: 'Fails at', value: (r) => r.deadline ?? null, render: (r) => r.deadline ?? 'not known' },
  { id: 'subjects', label: 'Subjects', value: (r) => r.subjects },
  { id: 'message', label: 'Message', value: (r) => r.message || null },
]

const LOCATION_COLUMNS: Column<ResilienceLocation>[] = [
  { id: 'name', label: 'Location', value: (r) => `${r.namespace}/${r.name}` },
  { id: 'provider', label: 'Provider', value: (r) => r.provider || null },
  { id: 'bucket', label: 'Bucket', value: (r) => r.bucket || null },
  { id: 'default', label: 'Default', value: (r) => yesNo(r.default) },
  { id: 'phase', label: 'Phase', value: (r) => r.phase || null, render: (r) => r.phase || 'not reported' },
  { id: 'lastValidated', label: 'Last validated', value: (r) => r.lastValidated ?? null, render: (r) => r.lastValidated ?? 'never' },
]

const CONTINUITY_COLUMNS: Column<ContinuityRow>[] = [
  { id: 'name', label: 'Continuum', value: continuumKey },
  { id: 'application', label: 'Application', value: (r) => r.application || null, render: (r) => r.application || 'names none' },
  { id: 'group', label: 'Group', value: (r) => r.group },
  { id: 'phase', label: 'Phase', value: (r) => r.phase || null, render: (r) => r.phase || 'not reported' },
  { id: 'converged', label: 'Converged', value: (r) => yesNo(r.converged) },
  { id: 'result', label: 'Rule C', value: (r) => r.result },
  { id: 'message', label: 'Message', value: (r) => r.message },
]

const REGION_COLUMNS: Column<ContinuityRow>[] = [
  { id: 'name', label: 'Continuum', value: continuumKey },
  { id: 'application', label: 'Application', value: (r) => r.application || null, render: (r) => r.application || 'names none' },
  { id: 'regions', label: 'Regions', value: (r) => r.regions.join(', ') || null, render: (r) => r.regions.join(', ') || 'none declared' },
  { id: 'primary', label: 'Primary', value: (r) => r.primaryRegion || null, render: (r) => r.primaryRegion || 'none committed' },
  { id: 'desired', label: 'Desired Primary', value: (r) => r.desiredPrimaryRegion || null, render: (r) => r.desiredPrimaryRegion || 'none stated' },
  { id: 'leaseHolder', label: 'Lease holder', value: (r) => r.leaseHolder || null, render: (r) => r.leaseHolder || 'none' },
]

const text = (v: unknown) => (typeof v === 'string' ? v : '')

/** The groups a member of which rule C fails: the groups the tile counts as failing. */
function failingGroups(rows: ContinuityRow[]): Set<string> {
  return new Set(rows.filter((r) => r.result === 'fail').map((r) => r.group))
}

export function ResilienceTab({ hub }: { hub: Hub }) {
  const { sov, scope, region, state: s, go } = hub
  const view = viewOf(s.view)
  const asked: ResilienceView = view === 'regions' ? 'continuity' : view
  const read = useResilienceView<ResilienceSchedule | ResilienceLocation | ContinuityRow>(sov, scope, region, asked)
  const pick = (v: View) => go({ view: v === 'schedules' ? '' : v, tile: '', open: '' })
  return (
    <div data-testid="posture-resilience">
      <div className="mb-2 flex items-center gap-2 text-xs">
        <span className={dim}>View</span>
        {VIEWS.map((v) => (
          <button
            key={v}
            type="button"
            data-testid={`posture-resilience-view-${v}`}
            aria-pressed={v === view}
            onClick={() => pick(v)}
            className={v === view ? 'font-semibold underline' : dim}
          >
            {TITLES[v]}
          </button>
        ))}
      </div>
      {read.error ? (
        <p data-testid="posture-error" className={`text-sm ${dim}`}>The resilience of this scope is not read: {errorSentence(read.error)}</p>
      ) : !read.data ? (
        <p data-testid="posture-resilience-reading" className={`text-sm ${dim}`}>Reading the resilience of the scope…</p>
      ) : (
        <>
          <SummaryTiles hub={hub} sum={read.data.summary} />
          {view === 'schedules' ? (
            <Schedules hub={hub} rows={read.data.items as ResilienceSchedule[]} sum={read.data.summary} />
          ) : view === 'locations' ? (
            <Locations hub={hub} rows={read.data.items as ResilienceLocation[]} sum={read.data.summary} />
          ) : (
            <Continuity hub={hub} rows={read.data.items as ContinuityRow[]} sum={read.data.summary} regions={view === 'regions'} />
          )}
        </>
      )}
    </div>
  )
}

/** The three tiles of the summary; each is a filter of the view it counts. */
function SummaryTiles({ hub, sum }: { hub: Hub; sum: ResilienceSummary }) {
  const { state: s, go } = hub
  const scheduleUnread = (sum.unread ?? []).filter((k) => SCHEDULE_KINDS.includes(k))
  const locationUnread = (sum.unread ?? []).includes(LOCATION_KIND)
  const continuity = continuityNotRead(sum)
  return (
    <Tiles>
      <Tile
        id="resilience-schedules-failing"
        label="Schedules failing"
        value={scheduleUnread.length ? null : sum.schedulesFailing}
        reason={`The kinds of the backup tool are not read yet: ${scheduleUnread.join(', ')}.`}
        hint={`of ${sum.schedules}; a click lists them`}
        active={s.tile === 'failing'}
        onToggle={() => go({ view: '', open: '', ...toggleTile(s, 'failing') })}
      />
      <Tile
        id="resilience-locations-available"
        label="Locations available"
        value={locationUnread ? null : sum.locationsAvailable}
        reason={`The kind ${LOCATION_KIND} is not read yet.`}
        hint={`of ${sum.locations}; a click lists the others`}
        active={s.tile === 'unavailable'}
        onToggle={() => go({ view: 'locations', open: '', ...toggleTile(s, 'unavailable') })}
      />
      <Tile
        id="resilience-groups-healthy"
        label="Continuity groups healthy"
        value={continuity ? null : sum.groupsHealthy}
        reason={continuity}
        hint={`of ${sum.groups}; ${sum.groupsFailing} failing; a click lists the failing`}
        active={s.tile === 'failing-groups'}
        onToggle={() => go({ view: 'continuity', open: '', ...toggleTile(s, 'failing-groups') })}
      />
    </Tiles>
  )
}

/** Why the Continuums are not read, or '' when they are. An API that answers no list (it predates them) never reads as read. */
function continuityNotRead(sum: ResilienceSummary): string {
  if (sum.continuityUnread === undefined) return 'This API does not answer the Continuums.'
  if (sum.continuityUnread.length) return 'The Continuum kind is not read yet: its definition has not arrived in the cache of this region.'
  return ''
}

function Schedules({ hub, rows, sum }: { hub: Hub; rows: ResilienceSchedule[]; sum: ResilienceSummary }) {
  const { state: s, go } = hub
  const unread = (sum.unread ?? []).filter((k) => SCHEDULE_KINDS.includes(k))
  const shown = s.tile === 'failing' ? rows.filter((r) => r.result === 'fail') : rows
  const opened = rows.find((r) => scheduleKey(r) === s.open)
  return (
    <>
      {unread.length ? (
        <p data-testid="posture-resilience-schedules-unread" className={`mb-2 text-xs ${dim}`}>
          Not read yet: {unread.join(', ')}. A schedule of an engine whose runs are not read is not judged (not-measured), and one whose kind is not read is not listed.
        </p>
      ) : null}
      <DataTable
        testId="posture-resilience-schedules"
        rows={shown}
        columns={SCHEDULE_COLUMNS}
        rowKey={scheduleKey}
        sort={s.sort}
        group={s.group}
        cols={colsOf(s)}
        onTable={(c) => go(c)}
        onRow={(r) => go({ open: scheduleKey(r) })}
        exportName="posture-resilience-schedules"
        empty={s.tile === 'failing' ? 'No schedule in view fails rule B.' : 'No backup schedule covers a subject of this scope.'}
      />
      {opened ? (
        <Drawer title={`Schedule ${opened.namespace}/${opened.name}`} onClose={() => go({ open: '' })}>
          <dl data-testid="posture-resilience-schedule" className="grid grid-cols-[9rem_1fr] gap-1 text-xs">
            <dt className={dim}>Rule B</dt>
            <dd data-col="result">{opened.result}: {opened.message}</dd>
            <dt className={dim}>Interval</dt>
            <dd data-col="interval">{opened.intervalSeconds ? `${opened.intervalSeconds} s` : 'not known'}</dd>
            <dt className={dim}>Last success</dt>
            <dd data-col="lastSuccess">{opened.lastSuccess ? `${opened.lastSuccess.name}, ${opened.lastSuccess.finished ?? 'not finished'}` : 'none'}</dd>
            <dt className={dim}>Newest run</dt>
            <dd data-col="newestRun">{opened.newestRun ? `${opened.newestRun.name}, ${opened.newestRun.phase || 'no phase'}` : 'none'}</dd>
          </dl>
        </Drawer>
      ) : null}
    </>
  )
}

function Locations({ hub, rows, sum }: { hub: Hub; rows: ResilienceLocation[]; sum: ResilienceSummary }) {
  const { state: s, go } = hub
  if ((sum.unread ?? []).includes(LOCATION_KIND)) {
    return (
      <p data-testid="posture-resilience-locations-unread" className={`text-sm ${dim}`}>
        The storage locations are not read: the kind {LOCATION_KIND} is not in the cache of this region yet.
      </p>
    )
  }
  const shown = s.tile === 'unavailable' ? rows.filter((r) => r.phase !== 'Available') : rows
  return (
    <DataTable
      testId="posture-resilience-locations"
      rows={shown}
      columns={LOCATION_COLUMNS}
      rowKey={(r) => `${r.namespace}/${r.name}`}
      sort={s.sort}
      group={s.group}
      cols={colsOf(s)}
      onTable={(c) => go(c)}
      exportName="posture-resilience-locations"
      empty={s.tile === 'unavailable' ? 'Every storage location is available.' : 'The backup tool declares no storage location.'}
    />
  )
}

function Continuity({ hub, rows, sum, regions }: { hub: Hub; rows: ContinuityRow[]; sum: ResilienceSummary; regions: boolean }) {
  const { state: s, go } = hub
  const why = continuityNotRead(sum)
  const failing = failingGroups(rows)
  const shown = s.tile === 'failing-groups' ? rows.filter((r) => failing.has(r.group)) : rows
  const opened = rows.find((r) => continuumKey(r) === s.open)
  return (
    <>
      {regions ? <Separation /> : null}
      {why ? (
        <p data-testid="posture-resilience-continuity-unread" className={`text-sm ${dim}`}>
          The Continuums are not read: {why}
        </p>
      ) : (
        <DataTable
          testId={regions ? 'posture-resilience-regions' : 'posture-resilience-continuity'}
          rows={shown}
          columns={regions ? REGION_COLUMNS : CONTINUITY_COLUMNS}
          rowKey={continuumKey}
          sort={s.sort}
          group={s.group}
          cols={colsOf(s)}
          onTable={(c) => go(c)}
          onRow={(r) => go({ open: continuumKey(r) })}
          exportName={regions ? 'posture-resilience-regions' : 'posture-resilience-continuity'}
          empty={s.tile === 'failing-groups' ? 'No continuity group of this scope fails rule C.' : 'No Continuum governs an Application of this scope.'}
        />
      )}
      {opened ? (
        <Drawer title={`Continuum ${continuumKey(opened)}`} onClose={() => go({ open: '' })}>
          <dl data-testid="posture-resilience-continuum" className="grid grid-cols-[9rem_1fr] gap-1 text-xs">
            <dt className={dim}>Rule C</dt>
            <dd data-col="result">{opened.result}: {opened.message}</dd>
            <dt className={dim}>Primary</dt>
            <dd data-col="primary">{opened.primaryRegion || 'none committed'}; desired {opened.desiredPrimaryRegion || 'none stated'}</dd>
            <dt className={dim}>Lease holder</dt>
            <dd data-col="leaseHolder">{opened.leaseHolder || 'none'}</dd>
            <dt className={dim}>Transition</dt>
            <dd data-col="transition">{transitionText(opened)}</dd>
          </dl>
        </Drawer>
      ) : null}
    </>
  )
}

/** The transition of a Continuum as one sentence; its controller keeps none until a move. */
function transitionText(r: ContinuityRow): string {
  const t = r.transition
  const parts: string[] = []
  if (t.id) parts.push(`${t.id}: ${t.from || 'no Primary'} to ${t.to || 'not known'}${t.startedAt ? `, started ${t.startedAt}` : ''}${t.lossMode === true ? ', in loss mode (the region of the old Primary was lost)' : ''}`)
  if (t.outcome) parts.push(`outcome ${t.outcome}`)
  if (t.message) parts.push(t.message)
  return parts.length ? parts.join('; ') : 'The controller reports no transition.'
}

/** The separation of the regions of the Sovereign as the self route answers it. */
function Separation() {
  // The one answer of the self route the console holds (the dashboard and useResolvedDeploymentId read the same).
  const self = useQuery<SovereignSelf | null>({ queryKey: SELF_QUERY_KEY, queryFn: fetchSovereignSelf, staleTime: Infinity, retry: false })
  if (self.error) {
    return <p data-testid="posture-resilience-separation" className={`mb-2 text-xs ${dim}`}>The region separation is not read: {errorSentence(self.error)}</p>
  }
  if (self.isPending) return <p data-testid="posture-resilience-separation" className={`mb-2 text-xs ${dim}`}>Reading the region separation…</p>
  const value = text(self.data?.regionSeparation)
  const message = text(self.data?.regionSeparationMessage)
  return (
    <p data-testid="posture-resilience-separation" className="mb-2 text-xs">
      Region separation:{' '}
      <strong data-testid="posture-resilience-separation-value">
        {value || (self.data ? 'not known: the Sovereign object of this cluster states none' : 'not known: the self route of this console does not answer')}
      </strong>
      {message ? <span className={dim}>. {message}</span> : null}
    </p>
  )
}
