/**
 * VulnerabilitiesView — a screen of the posture hub (CMP-093), Security ›
 * Vulnerabilities: which fix removes the most risk, and what is late?
 *
 * Every figure is route R12 (GET .../compliance/vulnerabilities), which reads
 * the scanner's reports in the cluster of the request only. The screen names
 * that cluster beside its figures, says "not known" for every other region,
 * and reads nothing when the region filter or the scope names another
 * cluster. A count is shown only from an answer in which a measurement ran:
 * while no workload of the scope is scanned, the deadline and fix tiles read
 * n/a with the reason (the scanner's own state on route R18 when it is not
 * reporting), and a workload no report names shows n/a in every count and
 * never a mark of being within its deadline.
 *
 * Tiles: critical past deadline, high past deadline and not scanned filter
 * the workloads (tile=); fix available counts the critical and high
 * vulnerabilities with a fixed version. Views (view=): Workloads, Images,
 * Vulnerabilities. A workload opens its images and their vulnerabilities
 * (open=<workload>).
 */
import { colsOf, toggleTile, type PostureState } from '../state'
import { errorSentence, useClusters, workloadId } from '../api'
import type { Hub } from '../PostureLayout'
import { DataTable } from '../kit/DataTable'
import { Drawer } from '../kit/Drawer'
import { Tile, Tiles } from '../kit/Tile'
import type { Column } from '../kit/table'
import {
  notKnownRegions,
  otherCluster,
  useRequestCluster,
  useVulnView,
  useWorkloadVulns,
  VULN_CHECKS,
  type VulnImageRow,
  type VulnRow,
  type VulnWorkloadRow,
} from './reads'

/** How the screen names route R12 in a sentence. */
const ROUTE = 'the vulnerability route'

const VIEWS: Array<['' | 'images' | 'vulnerabilities', string]> = [
  ['', 'Workloads'],
  ['images', 'Images'],
  ['vulnerabilities', 'Vulnerabilities'],
]

/** "n/a" in grey with the reason; never a full or an empty bar. */
export function NA({ reason }: { reason: string }) {
  return (
    <span data-na="true" title={reason} className="text-[var(--color-text-dim)]">
      n/a
    </span>
  )
}

const workloadName = (r: { subject: VulnWorkloadRow['subject'] }) => `${r.subject.kind} ${r.subject.namespace || '_'}/${r.subject.name}`

/** The deadline answer of a scanned workload from the results of the checks of rule V: past deadline, within deadline, waived, or none ('' : no result). */
function deadlineOf(r: VulnWorkloadRow): string {
  const results = VULN_CHECKS.map((c) => r.results?.[c])
  if (results.includes('fail')) return 'past deadline'
  if (results.every((x) => x === 'pass')) return 'within deadline'
  if (results.includes('waived')) return 'waived'
  return ''
}

const NOT_SCANNED = 'not scanned: no report of the scanner names this workload'

/** A count of a workload: n/a when it is not scanned. */
const count = (id: string, label: string, f: (r: VulnWorkloadRow) => number): Column<VulnWorkloadRow> => ({
  id,
  label,
  value: (r) => (r.scanned ? f(r) : null),
  render: (r) => (r.scanned ? f(r) : <NA reason={NOT_SCANNED} />),
})

const WORKLOAD_COLUMNS: Column<VulnWorkloadRow>[] = [
  { id: 'workload', label: 'Workload', value: workloadName },
  { id: 'region', label: 'Region', value: (r) => r.subject.cluster },
  count('critical', 'Critical', (r) => r.counts.critical),
  count('high', 'High', (r) => r.counts.high),
  count('fixable', 'Fixable', (r) => r.fixable),
  count('criticalOverdue', 'Critical past deadline', (r) => r.criticalOverdue),
  count('highOverdue', 'High past deadline', (r) => r.highOverdue),
  {
    id: 'deadline',
    label: 'Deadline',
    value: (r) => (r.scanned ? deadlineOf(r) || null : null),
    render: (r) => {
      if (!r.scanned) return <NA reason={NOT_SCANNED} />
      const d = deadlineOf(r)
      if (d === 'within deadline') return <span data-tone="good" className="text-[var(--color-success,#22c55e)]">✓ within deadline</span>
      return d || <NA reason="no result of the deadline checks for this workload" />
    },
  },
  { id: 'exposure', label: 'Exposure', value: (r) => r.exposure || null },
  { id: 'organization', label: 'Organization', value: (r) => r.organization || null },
  { id: 'application', label: 'Application', value: (r) => r.application || null },
]

const IMAGE_COLUMNS: Column<VulnImageRow>[] = [
  { id: 'image', label: 'Image', value: (r) => r.image },
  { id: 'digest', label: 'Digest', value: (r) => (r.digest ? r.digest.slice(0, 19) : null) },
  { id: 'workloads', label: 'Workloads', value: (r) => r.workloads },
  { id: 'critical', label: 'Critical', value: (r) => r.counts.critical },
  { id: 'high', label: 'High', value: (r) => r.counts.high },
  { id: 'fixable', label: 'Fixable', value: (r) => r.fixable },
  { id: 'overdue', label: 'Past deadline', value: (r) => r.overdue },
]

const VULN_COLUMNS: Column<VulnRow>[] = [
  {
    id: 'id',
    label: 'Identifier',
    value: (r) => r.id,
    render: (r) => (r.primaryLink ? <a href={r.primaryLink} target="_blank" rel="noreferrer" onClick={(e) => e.stopPropagation()}>{r.id}</a> : r.id),
  },
  { id: 'severity', label: 'Severity', value: (r) => r.severity },
  { id: 'title', label: 'Title', value: (r) => r.title || null },
  { id: 'workloads', label: 'Workloads', value: (r) => r.workloads },
  { id: 'images', label: 'Images', value: (r) => r.images },
  { id: 'overdue', label: 'Past deadline on', value: (r) => r.overdue },
  { id: 'fixedVersion', label: 'Fixed version', value: (r) => r.fixedVersion || 'none' },
  { id: 'published', label: 'Published', value: (r) => r.publishedDate || 'not known' },
]

/** The workloads the table lists: the tile filter, then the kind and the free text of the filter bar. */
function keptRows(rows: VulnWorkloadRow[], s: PostureState): VulnWorkloadRow[] {
  const q = s.q.toLowerCase()
  return rows.filter(
    (r) =>
      (s.tile !== 'critical-overdue' || (r.scanned && r.criticalOverdue > 0)) &&
      (s.tile !== 'high-overdue' || (r.scanned && r.highOverdue > 0)) &&
      (s.tile !== 'not-scanned' || !r.scanned) &&
      (!s.kind || r.subject.kind.toLowerCase() === s.kind.toLowerCase()) &&
      (!q || r.subject.name.toLowerCase().includes(q)),
  )
}

export function VulnerabilitiesView({ hub }: { hub: Hub }) {
  const { sov, state: s, scope, region, go } = hub
  const req = useRequestCluster(sov)
  const gap = otherCluster(req.cluster, region, scope, ROUTE)
  const readScope = req.cluster && !gap ? scope : null
  const view = VIEWS.find(([v]) => v === s.view)?.[0] ?? ''
  const workloads = useVulnView<VulnWorkloadRow>(sov, readScope, 'workloads')
  const images = useVulnView<VulnImageRow>(sov, view === 'images' ? readScope : null, 'images')
  const vulns = useVulnView<VulnRow>(sov, view === 'vulnerabilities' ? readScope : null, 'vulnerabilities')
  const clusters = useClusters(sov)
  const scanner = clusters.data?.items.find((c) => c.cluster === req.cluster)?.producers.find((p) => p.producer === 'scanner')

  // Why no figure is shown: the cluster of the route is not known, the view is of another cluster, or the read failed.
  const blocked = req.error
    ? `The cluster the vulnerability route reads is not known: ${errorSentence(req.error)}`
    : gap || (workloads.error ? errorSentence(workloads.error) : '')
  const all = workloads.data?.items
  const sum = workloads.data?.summary
  const scanned = all ? all.filter((r) => r.scanned).length : 0
  const noScan =
    all && scanned === 0
      ? scanner && (scanner.state === 'not-reporting' || scanner.state === 'not-known') && scanner.reason
        ? `No workload of this scope is scanned: ${scanner.reason}.`
        : 'No workload of this scope has a report of the scanner yet.'
      : ''
  // A deadline or fix count is a number only when the measurement ran: one or more workloads of the scope are scanned.
  const fromScan = (n: number | undefined) => (blocked ? null : !sum ? undefined : noScan ? null : n)
  const reason = blocked || noScan
  const where = req.cluster ? `in ${req.cluster}` : undefined
  const hint = scanner?.state === 'stale' ? `stale: ${scanner.reason}` : all ? `${where}, over ${scanned} scanned workloads` : where
  const rows = keptRows(all ?? [], s)
  const opened = all?.find((r) => workloadId(r.subject) === s.open)
  const others = notKnownRegions(req.cluster, req.regions, region, ROUTE)

  return (
    <div data-testid="posture-vulnerabilities">
      <Tiles>
        <Tile
          id="vuln-critical-overdue"
          label="Critical past deadline"
          value={fromScan(sum?.criticalOverdue)}
          reason={reason}
          hint={hint}
          active={s.tile === 'critical-overdue'}
          onToggle={() => go({ ...toggleTile(s, 'critical-overdue'), view: '' })}
        />
        <Tile
          id="vuln-high-overdue"
          label="High past deadline"
          value={fromScan(sum?.highOverdue)}
          reason={reason}
          hint={hint}
          active={s.tile === 'high-overdue'}
          onToggle={() => go({ ...toggleTile(s, 'high-overdue'), view: '' })}
        />
        <Tile id="vuln-fixable" label="Fix available" value={fromScan(sum?.fixable)} reason={reason} hint="critical and high with a fixed version" />
        <Tile
          id="vuln-not-scanned"
          label="Not scanned"
          value={blocked ? null : sum ? sum.notScanned : undefined}
          reason={blocked}
          hint={where}
          active={s.tile === 'not-scanned'}
          onToggle={() => go({ ...toggleTile(s, 'not-scanned'), view: '' })}
        />
      </Tiles>
      {blocked ? (
        <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{blocked}</p>
      ) : (
        <>
          <p data-testid="posture-vuln-cluster" className="mb-1 text-xs text-[var(--color-text-dim)]">
            {req.cluster ? `Figures of the cluster ${req.cluster}: ${ROUTE} reads that cluster only.` : 'Reading which cluster the vulnerability route reads…'}
          </p>
          {others.length > 0 ? (
            <ul data-testid="posture-vuln-other-regions" className="mb-2 text-xs text-[var(--color-text-dim)]">
              {others.map((o) => (
                <li key={o.cluster} data-testid="posture-vuln-other-region">
                  <span className="font-medium">{o.cluster}</span>: {o.sentence}
                </li>
              ))}
            </ul>
          ) : null}
          {noScan ? <p data-testid="posture-vuln-not-scanned" className="mb-2 text-xs text-[var(--color-text-dim)]">{noScan}</p> : null}
          <div role="tablist" className="mb-2 flex gap-2 text-xs">
            {VIEWS.map(([v, label]) => (
              <button key={label} type="button" role="tab" aria-selected={view === v} data-testid={`posture-vuln-view-${v || 'workloads'}`} onClick={() => go({ view: v, group: '', sort: '', cols: '', open: '' })}>
                {label}
              </button>
            ))}
          </div>
          {view === '' ? (
            <DataTable
              testId="posture-vuln-workloads"
              rows={rows}
              columns={WORKLOAD_COLUMNS}
              rowKey={(r) => workloadId(r.subject)}
              sort={s.sort}
              group={s.group}
              cols={colsOf(s)}
              onTable={(c) => go(c)}
              onRow={(r) => go({ open: workloadId(r.subject) })}
              exportName="posture-vulnerabilities-workloads"
              empty={all ? 'No workload of this view matches the filters.' : 'Reading the workloads…'}
            />
          ) : (
            <ListView
              testId={view === 'images' ? 'posture-vuln-images' : 'posture-vuln-list'}
              q={view === 'images' ? images : vulns}
              columns={(view === 'images' ? IMAGE_COLUMNS : VULN_COLUMNS) as Column<VulnImageRow | VulnRow>[]}
              rowKey={(r) => ('image' in r ? `${r.image}@${r.digest}` : `${r.severity}|${r.id}`)}
              s={s}
              go={go}
              noScan={noScan}
              scanned={scanned}
              what={view === 'images' ? 'image' : 'vulnerability'}
            />
          )}
          {view === 'images' ? (
            <p data-testid="posture-vuln-images-note" className="mt-2 text-xs text-[var(--color-text-dim)]">
              The vulnerability route lists no vulnerabilities by image: open a workload to read the vulnerabilities of its images.
            </p>
          ) : null}
        </>
      )}
      {s.open ? (
        <Drawer title={opened ? workloadName(opened) : s.open} onClose={() => go({ open: '' })}>
          {!opened ? (
            <p data-testid="posture-vuln-gone" className="text-xs">{all ? 'This workload is no longer in this view.' : blocked || 'Reading the workloads…'}</p>
          ) : (
            <WorkloadVulns sov={sov} row={opened} cluster={req.cluster} onNarrow={() => go({ wl: workloadId(opened.subject), open: '', tile: '' })} />
          )}
        </Drawer>
      ) : null}
    </div>
  )
}

/** The Images or the Vulnerabilities view: every row of the view of R12, or n/a while no workload is scanned. */
function ListView<R>(p: {
  testId: string
  q: { data?: { items: R[] }; error: Error | null }
  columns: Column<R>[]
  rowKey: (r: R) => string
  s: PostureState
  go: Hub['go']
  noScan: string
  scanned: number
  what: string
}) {
  if (p.q.error) return <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(p.q.error)}</p>
  return (
    <DataTable
      testId={p.testId}
      rows={p.noScan ? [] : (p.q.data?.items ?? [])}
      columns={p.columns}
      rowKey={p.rowKey}
      sort={p.s.sort}
      group={p.s.group}
      cols={colsOf(p.s)}
      onTable={(c) => p.go(c)}
      exportName={`posture-vulnerabilities-${p.what}`}
      empty={p.noScan ? `Not known: ${p.noScan}` : p.q.data ? `No ${p.what} in the images of the ${p.scanned} scanned workloads of this scope.` : 'Reading the vulnerabilities…'}
    />
  )
}

/** The drawer of a workload: its images and its vulnerabilities, from R12 at the scope of the workload. */
function WorkloadVulns({ sov, row, cluster, onNarrow }: { sov: string; row: VulnWorkloadRow; cluster: string; onNarrow: () => void }) {
  const { images, vulns } = useWorkloadVulns(sov, row.scanned ? workloadId(row.subject) : '')
  return (
    <div data-testid="posture-vuln-drawer" className="space-y-3 text-xs">
      <p>Read from the cluster {cluster}, {row.exposure ? `exposure ${row.exposure}` : 'no exposure named'}.</p>
      {!row.scanned ? (
        <p data-testid="posture-vuln-drawer-not-scanned">Not scanned: no report of the scanner names this workload, so it has no vulnerability count.</p>
      ) : (
        <>
          <h4 className="font-semibold">Images</h4>
          {images.error ? (
            <p data-testid="posture-vuln-drawer-error">{errorSentence(images.error)}</p>
          ) : !images.data ? (
            <p>Reading the images…</p>
          ) : images.data.items.length === 0 ? (
            <p data-testid="posture-vuln-drawer-no-images">No image of this workload has a vulnerability.</p>
          ) : (
            <table data-testid="posture-vuln-drawer-images" className="w-full">
              <thead>
                <tr className="text-left">
                  <th>Image</th>
                  <th>Critical</th>
                  <th>High</th>
                  <th>Fixable</th>
                  <th>Past deadline</th>
                </tr>
              </thead>
              <tbody>
                {images.data.items.map((i) => (
                  <tr key={`${i.image}@${i.digest}`} data-testid="posture-vuln-drawer-image">
                    <td className="font-mono">{i.image}</td>
                    <td>{i.counts.critical}</td>
                    <td>{i.counts.high}</td>
                    <td>{i.fixable}</td>
                    <td>{i.overdue}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          <h4 className="font-semibold">Vulnerabilities</h4>
          {vulns.error ? (
            <p data-testid="posture-vuln-drawer-error">{errorSentence(vulns.error)}</p>
          ) : !vulns.data ? (
            <p>Reading the vulnerabilities…</p>
          ) : vulns.data.items.length === 0 ? (
            <p data-testid="posture-vuln-drawer-none">No vulnerability in the images of this workload.</p>
          ) : (
            <table data-testid="posture-vuln-drawer-vulns" className="w-full">
              <thead>
                <tr className="text-left">
                  <th>Identifier</th>
                  <th>Severity</th>
                  <th>Fixed version</th>
                  <th>Published</th>
                  <th>Past deadline</th>
                </tr>
              </thead>
              <tbody>
                {vulns.data.items.map((v) => (
                  <tr key={`${v.severity}|${v.id}`} data-testid="posture-vuln-drawer-vuln">
                    <td>{v.id}</td>
                    <td>{v.severity}</td>
                    <td>{v.fixedVersion || 'none'}</td>
                    <td>{v.publishedDate || 'not known'}</td>
                    <td>{v.overdue > 0 ? 'yes' : 'no'}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </>
      )}
      <button type="button" data-testid="posture-vuln-narrow" onClick={onNarrow}>
        Narrow the hub to this workload
      </button>
    </div>
  )
}
