/**
 * OverviewTab — screen S1 of the posture hub (CMP-052): how ready and how
 * secure the scope is, and where its biggest gap is.
 *
 * Tiles (two of them filter the table: Mandatory checks failing and Critical
 * vulnerabilities past deadline); the posture card, the axes of each group
 * with value, level, biggest gap and the Sovereign's value, an axis opening
 * its checks on Readiness; and one list in four variants (view=): Workloads
 * (pages of 100 in the order the subjects route sorts them, never re-sorted
 * here), and Applications, Namespaces and Map, each built from every subject
 * of the scope, read page after page. A workload opens S2 (wl=).
 */
import { chooseScope, colsOf, keptRows, toggleTile, type PostureState } from './state'
import {
  errorSentence,
  useAllSubjects,
  useChecks,
  useDecisions,
  usePosture,
  useResilienceSummary,
  useRuntime,
  useSubjects,
  useVulnSummary,
  workloadId,
  type CheckRow,
  type PostureRow,
  type SubjectRow,
} from './api'
import type { Hub } from './PostureLayout'
import { DataTable } from './kit/DataTable'
import { scoreTone, type Column } from './kit/table'
import { ScoreCell } from './kit/ScoreCell'
import { Tile, Tiles } from './kit/Tile'

const DAY_MS = 86_400_000
/** The columns the subjects route sorts by, either way: the Workloads table offers a sort on these only. */
const SERVER_SORTS = ['score', 'name', 'fail', 'mandatory', 'critical', 'high', 'fixable', 'exposure', 'organization', 'application', 'region']
const VIEWS: Array<[string, string]> = [
  ['', 'Workloads'],
  ['applications', 'Applications'],
  ['namespaces', 'Namespaces'],
  ['map', 'Map'],
]

/** The value of a tile from a read: undefined while it is read, null (n/a) when it failed. */
function read<T>(q: { data?: T; error: Error | null }, f: (d: T) => number | null): number | null | undefined {
  if (q.error) return null
  return q.data === undefined ? undefined : f(q.data)
}

export function OverviewTab({ hub }: { hub: Hub }) {
  const { sov, state: s, scope, region, go } = hub
  const posture = usePosture(sov, scope, region)
  const checks = useChecks(sov, scope, region)
  // The Workloads table reads one page of 100 in the server's order; the other variants read every subject of the scope.
  const variant = (['applications', 'namespaces', 'map'] as const).find((v) => v === s.view) ?? ''
  const sort = SERVER_SORTS.includes(s.sort.replace(/^-/, '')) ? s.sort : ''
  const subjects = useSubjects(sov, variant ? null : scope, region, { sort, result: s.result, cursor: s.page, limit: 100 })
  const all = useAllSubjects(sov, variant ? scope : null, region, { result: s.result })
  const vuln = useVulnSummary(sov, scope, region)
  const resilience = useResilienceSummary(sov, scope, region)
  const decisions = useDecisions(sov)
  const runtime = useRuntime(sov, scope, region)
  const p = posture.data
  // The clock of the read of the decisions: a render stays a function of what was read.
  const now = decisions.dataUpdatedAt
  const mine = (d: { organization: string }) => !s.org || d.organization === s.org
  const where = s.org ? `in ${s.org}` : 'in the Sovereign'
  const rows = keptRows(subjects.data?.items ?? [], s)
  const everyRow = keptRows(all.data ?? [], s)
  const onePage = !!s.page || !!subjects.data?.nextCursor

  if (posture.error) {
    return <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(posture.error)}</p>
  }
  return (
    <div data-testid="posture-overview">
      <Tiles>
        <Tile id="workloads" label="Workloads" value={p?.subjects} hint="subjects judged in this scope" />
        <Tile
          id="posture"
          label="Posture"
          value={p ? p.overall : undefined}
          reason={p?.overall === null ? overallReason(p) : undefined}
          hint={p?.level ? `level ${p.level}${p.partial ? ', a group not measured' : ''}` : undefined}
        />
        <Tile
          id="mandatory"
          label="Mandatory checks failing"
          value={read(checks, (cs) => cs.filter((c) => c.mandatory && c.counts.fail > 0).length)}
          reason={checks.error ? errorSentence(checks.error) : undefined}
          hint="on: the workloads with one"
          active={s.tile === 'mandatory'}
          onToggle={() => go(toggleTile(s, 'mandatory'))}
        />
        <Tile
          id="critical-overdue"
          label="Critical vulnerabilities past deadline"
          value={read(vuln, (v) => v.criticalOverdue)}
          reason={vuln.error ? errorSentence(vuln.error) : undefined}
          active={s.tile === 'critical-overdue'}
          onToggle={() => go(toggleTile(s, 'critical-overdue'))}
        />
        <Tile
          id="runtime"
          label="Runtime findings to decide"
          value={read(runtime, (a) => (a.known ? (a.items ?? []).length : null))}
          reason={runtime.error ? errorSentence(runtime.error) : runtime.data && !runtime.data.known ? `Not known: ${runtime.data.reason}` : undefined}
        />
        <Tile
          id="backups"
          label="Backups overdue"
          value={read(resilience, (r) => (r.unread?.length ? null : r.schedulesFailing))}
          reason={resilience.error ? errorSentence(resilience.error) : `The kinds of the backup tool are not read yet: ${resilience.data?.unread?.join(', ')}.`}
          hint={resilience.data ? `of ${resilience.data.schedules} schedules` : undefined}
        />
        <Tile
          id="decisions"
          label="Decisions waiting"
          value={read(decisions, (ds) => ds.filter((d) => mine(d) && d.state === 'pending').length)}
          reason={decisions.error ? errorSentence(decisions.error) : undefined}
          hint={where}
        />
        <Tile
          id="waivers"
          label="Waivers expiring in 14 days"
          value={read(decisions, (ds) => ds.filter((d) => mine(d) && d.decision === 'waive' && d.state === 'active' && !!d.expiresAt && Date.parse(d.expiresAt) - now <= 14 * DAY_MS).length)}
          reason={decisions.error ? errorSentence(decisions.error) : undefined}
          hint={where}
        />
      </Tiles>
      {p ? <PostureCard p={p} checks={checks.data ?? []} go={go} /> : null}
      <div role="tablist" className="mb-2 flex gap-2 text-xs">
        {VIEWS.map(([v, label]) => (
          <button key={label} type="button" role="tab" aria-selected={s.view === v} data-testid={`posture-view-${v || 'workloads'}`} onClick={() => go({ view: v, group: '' })}>
            {label}
          </button>
        ))}
      </div>
      {(variant ? all.error : subjects.error) ? (
        <p className="text-sm text-[var(--color-text-dim)]">{errorSentence(variant ? all.error : subjects.error)}</p>
      ) : variant && !all.data ? (
        <p className="text-sm text-[var(--color-text-dim)]">Reading every workload of the scope…</p>
      ) : variant === 'map' ? (
        <WorkloadMap rows={everyRow} go={go} />
      ) : variant ? (
        <Groups hub={hub} rows={everyRow} by={variant} />
      ) : (
        <>
          {onePage && (s.tile || s.kind || s.q) ? (
            <p data-testid="posture-workloads-page-filters" className="mb-1 text-xs text-[var(--color-text-dim)]">
              The tile, kind and name filters keep the workloads of this page of 100; Next page reads the next 100.
            </p>
          ) : null}
          <DataTable
            testId="posture-workloads"
            rows={rows}
            columns={WORKLOAD_COLUMNS}
            rowKey={(r) => workloadId(r.subject)}
            sort={sort}
            serverSort={SERVER_SORTS}
            group={s.group}
            cols={colsOf(s)}
            onTable={(c) => go(c)}
            onRow={(r) => go({ wl: workloadId(r.subject), tile: '', open: '' })}
            nextCursor={subjects.data?.nextCursor}
            paged={!!s.page}
            onPage={(page) => go({ page })}
            exportName="posture-workloads"
            empty={!subjects.data ? 'Reading the workloads…' : onePage ? 'No workload of this page matches the filters.' : 'No workload of this scope matches the filters.'}
          />
        </>
      )}
    </div>
  )
}

function overallReason(p: PostureRow): string {
  return p.axes.find((a) => a.value === null && a.reason)?.reason ?? 'No axis of this scope is measured.'
}

const nullIfUnscanned = (r: SubjectRow, n: number) => (r.vulnerabilities.scanned ? n : null)

const WORKLOAD_COLUMNS: Column<SubjectRow>[] = [
  { id: 'name', label: 'Workload', value: (r) => `${r.subject.kind} ${r.subject.namespace}/${r.subject.name}` },
  { id: 'score', label: 'Score', value: (r) => r.score, render: (r) => <ScoreCell value={r.score} level={r.level} reason="no result" /> },
  { id: 'fail', label: 'Failing checks', value: (r) => r.counts.fail },
  { id: 'mandatory', label: 'Mandatory failing', value: (r) => r.mandatoryFailing },
  { id: 'critical', label: 'Critical', value: (r) => nullIfUnscanned(r, r.vulnerabilities.critical) },
  { id: 'high', label: 'High', value: (r) => nullIfUnscanned(r, r.vulnerabilities.high) },
  { id: 'fixable', label: 'Fixable', value: (r) => nullIfUnscanned(r, r.vulnerabilities.fixable) },
  { id: 'runtime', label: 'Runtime findings', value: (r) => r.runtimeOpen ?? null, render: (r) => r.runtimeOpen ?? <span className="text-[var(--color-text-dim)]" title={r.runtimeReason}>n/a</span> },
  { id: 'exposure', label: 'Exposure', value: (r) => r.exposure },
  { id: 'organization', label: 'Organization', value: (r) => r.organization || null },
  { id: 'application', label: 'Application', value: (r) => r.application || null },
  { id: 'region', label: 'Region', value: (r) => r.subject.cluster },
]

/** The posture card: the axes of each group with value, level, biggest gap and the Sovereign's value; an axis opens its checks. */
function PostureCard({ p, checks, go }: { p: PostureRow; checks: CheckRow[]; go: Hub['go'] }) {
  const groups = [...new Set(p.axes.map((a) => a.group))]
  const check = (id: string) => checks.find((c) => c.id === id)
  return (
    <section data-testid="posture-card" className="mb-4 grid gap-3 md:grid-cols-2">
      {groups.map((g) => (
        <div key={g} data-testid={`posture-group-${g}`} className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg-2)] p-3">
          <h3 className="mb-2 text-sm font-semibold capitalize">{g}</h3>
          {p.axes
            .filter((a) => a.group === g)
            .map((a) => {
              const c = check(a.gap)
              return (
                <button key={a.id} type="button" data-testid={`posture-axis-${a.id}`} onClick={() => go({ axis: a.id }, 'readiness')} className="mb-2 block w-full text-left text-xs">
                  <span className="mr-2 font-medium text-[var(--color-text-strong)]">{a.title || a.id}</span>
                  <ScoreCell value={a.value} level={a.level} reason={a.reason} />
                  {Object.keys(p.comparison ?? {}).length > 0 ? <span className="ml-2 text-[var(--color-text-dim)]">Sovereign {p.comparison[a.id] ?? 'n/a'}</span> : null}
                  <span className="block text-[var(--color-text-dim)]">
                    {a.gap
                      ? `Biggest gap: ${c?.title || a.gap}, ${a.gapLost} weight lost. Fix: ${c?.remediation || 'none given'} (${c?.ownerSide === 'sovereign' ? 'sovereign-admin' : 'Organization'}).`
                      : 'No check of this axis loses weight.'}
                  </span>
                </button>
              )
            })}
        </div>
      ))}
    </section>
  )
}

interface GroupRow {
  key: string
  name: string
  workloads: number
  lowest: number | null
  fail: number
  mandatory: number
  change: Partial<PostureState>
}

/** Applications or Namespaces: every workload of the scope grouped, each group the scope of the hub then (chooseScope). */
function Groups({ hub, rows, by }: { hub: Hub; rows: SubjectRow[]; by: 'applications' | 'namespaces' }) {
  const out = new Map<string, GroupRow>()
  for (const r of rows) {
    const ns = by === 'namespaces'
    if (ns ? !r.subject.namespace : !r.application) continue
    const key = ns ? `${r.subject.cluster}/${r.subject.namespace}` : `${r.organization}/${r.application}`
    const g = out.get(key) ?? {
      key,
      name: ns ? r.subject.namespace : r.application,
      workloads: 0,
      lowest: null,
      fail: 0,
      mandatory: 0,
      change: { ...chooseScope(ns ? 'ns' : 'app', key), view: '' },
    }
    g.workloads++
    g.fail += r.counts.fail
    g.mandatory += r.mandatoryFailing
    if (r.score !== null) g.lowest = g.lowest === null ? r.score : Math.min(g.lowest, r.score)
    out.set(key, g)
  }
  const { state: s, go } = hub
  const columns: Column<GroupRow>[] = [
    { id: 'name', label: by === 'namespaces' ? 'Namespace' : 'Application', value: (g) => g.key },
    { id: 'workloads', label: 'Workloads', value: (g) => g.workloads },
    { id: 'lowest', label: 'Lowest workload score', value: (g) => g.lowest, render: (g) => <ScoreCell value={g.lowest} reason="no result" /> },
    { id: 'fail', label: 'Failing checks', value: (g) => g.fail },
    { id: 'mandatory', label: 'Mandatory failing', value: (g) => g.mandatory },
  ]
  return (
    <DataTable
      testId={`posture-${by}`}
      rows={[...out.values()]}
      columns={columns}
      rowKey={(g) => g.key}
      sort={s.sort}
      group={s.group}
      cols={colsOf(s)}
      onTable={(c) => go(c)}
      onRow={(g) => go(g.change)}
      exportName={`posture-${by}`}
      empty="No workload of this scope has one."
    />
  )
}

/** The map: one box per workload of the scope, coloured by score. The subjects route serves no Pod count, so every box has one size. */
function WorkloadMap({ rows, go }: { rows: SubjectRow[]; go: Hub['go'] }) {
  return (
    <div data-testid="posture-map">
      <p className="mb-2 text-xs text-[var(--color-text-dim)]">Colour by score; one size per box: the Pod count of a workload is not served.</p>
      <div className="flex flex-wrap gap-1">
        {rows.map((r) => (
          <button
            key={workloadId(r.subject)}
            data-testid="posture-map-box"
            data-key={workloadId(r.subject)}
            type="button"
            title={`${r.subject.namespace}/${r.subject.name}: ${r.score ?? 'n/a'}`}
            onClick={() => go({ wl: workloadId(r.subject), view: '' })}
            className="h-12 w-24 truncate rounded px-1 text-[10px] text-white"
            style={{ background: r.score === null ? 'var(--color-text-dim)' : scoreTone(r.score) }}
          >
            {r.subject.name}
          </button>
        ))}
      </div>
    </div>
  )
}

