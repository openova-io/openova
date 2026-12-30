/**
 * MachinesPage — the machines of the Sovereign (INF-170).
 *
 * The page reads three lists of the informer cache through the generic route
 * GET /api/v1/sovereigns/{id}/k8s/{kind} and the state stream keeps them
 * current (useLiveQuery): an event of a Machine, a MachineSource or a machine
 * report reads them again once; the event of any other PolicyReport is
 * ignored. While the stream is down the hook falls back to its own slow read.
 *
 *   - Machine (machines.openova.io): one row each.
 *   - PolicyReport with the label machines.openova.io/report: the hardening
 *     and vulnerability reports the machine controller writes, in the
 *     machine's namespace, labelled machines.openova.io/machine=<machine>.
 *   - MachineSource: a source whose condition StaleHold is True holds its
 *     sweep; the page shows a banner with the source's message. Below the
 *     banners the sources panel (MachineSourcesPanel, INF-340) shows each
 *     source's last enumeration, its unreadable scopes and a held sweep.
 *
 * The health filter keeps the unmanaged Machines (status.ownership), the stale
 * ones (status.phase) or the quarantined ones (condition Quarantined True). A
 * quarantined row names the reason and that runs are blocked: no run is
 * created for a quarantined Machine. The page carries no button: it neither
 * clears a quarantine nor releases a hold.
 *
 * Open critical and high findings count the results of the vulnerability
 * report that are open (fail); "—" when the machine has no such report.
 * The hardening score is pass / (pass + fail) of the hardening report's
 * summary, which counts every rule (the results are cut at 200); "—" when
 * there is no report or no rule passed or failed. The last scan is the newer
 * of the machine's bill of materials (status.sbom.collectedAt) and the
 * hardening report. A read that fails shows the error, never an empty list.
 */

import { useMemo, useState } from 'react'
import { useCloud } from '../CloudPage'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import { UNCHANGED, useLiveQuery, type K8sStreamEvent } from '@/lib/useLiveQuery'
import { resourceDetailHref } from './resource.api'
import { regionLabel } from './k8sColumns'
import { MachineSourcesPanel, type HeldSweep, type LastEnumeration } from './MachineSourcesPanel'

const LABEL_REPORT = 'machines.openova.io/report'
const LABEL_MACHINE = 'machines.openova.io/machine'
const KINDS = ['machine', 'machinesource', 'policyreport'] as const
const FACETS = [
  { key: 'class', label: 'Class', values: ['node', 'virtual-machine', 'host', 'appliance'] },
  { key: 'ownership', label: 'Ownership', values: ['declared', 'adopted', 'unmanaged'] },
  { key: 'phase', label: 'Phase', values: ['Active', 'Stale', 'Retired'] },
] as const
type FacetKey = (typeof FACETS)[number]['key']
const HEALTH = ['unmanaged', 'stale', 'quarantined'] as const
type Health = (typeof HEALTH)[number]

interface Item {
  metadata?: { name?: string; namespace?: string; labels?: Record<string, string>; annotations?: Record<string, string> }
  spec?: { class?: string; type?: string }
  status?: {
    phase?: string
    ownership?: string
    primaryAddress?: string
    os?: { family?: string; version?: string }
    sbom?: { collectedAt?: string }
    conditions?: Array<{ type?: string; status?: string; reason?: string; message?: string }>
    lastEnumeration?: LastEnumeration
    held?: HeldSweep
  }
  summary?: { pass?: number; fail?: number }
  results?: Array<{ result?: string; severity?: string; timestamp?: { seconds?: number } }>
  cluster?: string
}

interface MachinesData {
  machines: Item[]
  sources: Item[]
  reports: Item[]
}

async function list(sovereignId: string, kind: string, labelSelector = ''): Promise<Item[]> {
  const out: Item[] = []
  let cont = ''
  do {
    const qs = new URLSearchParams({ limit: '5000' })
    if (labelSelector) qs.set('labelSelector', labelSelector)
    if (cont) qs.set('continue', cont)
    const r = await authedFetch(`${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/k8s/${kind}?${qs.toString()}`, {
      headers: { Accept: 'application/json' },
    })
    if (!r.ok) throw new Error(`${kind}: HTTP ${r.status} ${(await r.text()).trim()}`)
    const body = (await r.json()) as { items?: Item[]; continue?: string }
    if (!Array.isArray(body.items)) throw new Error(`${kind}: the answer has no list items`)
    out.push(...body.items)
    cont = body.continue ?? ''
  } while (cont)
  return out
}

async function fetchMachines(sovereignId: string): Promise<MachinesData> {
  const [machines, sources, reports] = await Promise.all([
    list(sovereignId, 'machine'),
    list(sovereignId, 'machinesource'),
    list(sovereignId, 'policyreport', LABEL_REPORT),
  ])
  return { machines, sources, reports }
}

/** Reads again on a machine, source or machine-report event; ignores every other report. */
function reduceMachines(_current: MachinesData | undefined, ev: K8sStreamEvent): typeof UNCHANGED | undefined {
  if (ev.kind !== 'policyreport') return undefined
  const labels = ((ev.object['metadata'] ?? {}) as Item['metadata'])?.labels ?? {}
  return LABEL_REPORT in labels ? undefined : UNCHANGED
}

const keyOf = (cluster: string | undefined, ns: string | undefined, name: string | undefined) => `${cluster ?? ''}|${ns ?? ''}|${name ?? ''}`

function facetValue(m: Item, key: FacetKey): string {
  return (key === 'class' ? m.spec?.class : m.status?.[key]) ?? ''
}

/** The condition Quarantined of a Machine when it is True. */
function quarantine(m: Item) {
  return m.status?.conditions?.find((c) => c.type === 'Quarantined' && c.status === 'True')
}

function isHealth(m: Item, h: Health): boolean {
  if (h === 'unmanaged') return m.status?.ownership === 'unmanaged'
  if (h === 'stale') return m.status?.phase === 'Stale'
  return quarantine(m) !== undefined
}

/** The quarantine cell: the reason, that runs are blocked, and the controller's message. */
function quarantineText(m: Item): string {
  const q = quarantine(m)
  return q ? `Quarantined (${q.reason ?? ''}): runs are blocked. ${q.message ?? ''}`.trim() : '—'
}

function findings(report: Item | undefined): string {
  if (!report) return '—'
  const results = report.results ?? []
  const open = (r: (typeof results)[number]) => r.result === 'fail' && (r.severity === 'critical' || r.severity === 'high')
  const count = (s: string) => results.filter((r) => open(r) && r.severity === s).length
  // The report keeps the worst 200 results: when the cut fell inside the
  // critical and high ones, the counts are a lower bound.
  const cut = report.metadata?.annotations?.['machines.openova.io/results-truncated'] === 'true' && results.length > 0 && open(results[results.length - 1])
  return `${cut ? 'at least ' : ''}${count('critical')} critical, ${count('high')} high`
}

function score(report: Item | undefined): string {
  const pass = report?.summary?.pass ?? 0
  const fail = report?.summary?.fail ?? 0
  return pass + fail === 0 ? '—' : `${Math.round((100 * pass) / (pass + fail))} %`
}

function lastScan(m: Item, hardening: Item | undefined): string {
  const times = [Date.parse(m.status?.sbom?.collectedAt ?? '')]
  for (const r of hardening?.results ?? []) times.push((r.timestamp?.seconds ?? NaN) * 1000)
  const newest = Math.max(...times.filter((t) => Number.isFinite(t)))
  return Number.isFinite(newest) ? `${new Date(newest).toISOString().slice(0, 16).replace('T', ' ')} UTC` : '—'
}

export function MachinesPage() {
  const { deploymentId } = useCloud()
  const base = DETECTED_MODE.mode === 'sovereign' || !deploymentId ? '/cloud' : `/provision/${deploymentId}/cloud`
  const [filter, setFilter] = useState<Record<FacetKey, string>>({ class: '', ownership: '', phase: '' })
  const [health, setHealth] = useState<Health | ''>('')
  const q = useLiveQuery<MachinesData>({
    queryKey: ['live', 'machines', deploymentId],
    queryFn: () => fetchMachines(deploymentId),
    sovereignId: deploymentId,
    kinds: KINDS,
    enabled: deploymentId !== '',
    reduce: reduceMachines,
    retry: false,
  })

  const view = useMemo(() => {
    const data = q.data
    if (!data) return null
    const reports = new Map<string, Item>()
    for (const r of data.reports) {
      const l = r.metadata?.labels ?? {}
      reports.set(`${l[LABEL_REPORT]}#${keyOf(r.cluster, r.metadata?.namespace, l[LABEL_MACHINE])}`, r)
    }
    const machines = [...data.machines].sort((a, b) =>
      keyOf(a.cluster, a.metadata?.namespace, a.metadata?.name).localeCompare(keyOf(b.cluster, b.metadata?.namespace, b.metadata?.name)),
    )
    const holds = data.sources.filter((s) => (s.status?.conditions ?? []).some((c) => c.type === 'StaleHold' && c.status === 'True'))
    return { machines, sources: data.sources, holds, report: (kind: string, m: Item) => reports.get(`${kind}#${keyOf(m.cluster, m.metadata?.namespace, m.metadata?.name)}`) }
  }, [q.data])

  const shown = (view?.machines ?? []).filter(
    (m) => FACETS.every((f) => !filter[f.key] || facetValue(m, f.key) === filter[f.key]) && (!health || isHealth(m, health)),
  )
  const regions = (view?.machines ?? []).some((m) => m.cluster)
  const box = 'rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)] p-6 text-sm text-[var(--color-text-dim)]'
  const select = 'rounded border border-[var(--color-border)] bg-[var(--color-bg-2)] px-2 py-1 text-[var(--color-text)]'
  const headers = ['Name', 'Class', 'Ownership', 'Phase', 'Operating system', 'Address', 'Last scan', 'Open critical and high', 'Hardening score', 'Quarantine']

  return (
    <div data-testid="cloud-machines-page">
      <div className="mb-4">
        <h2 className="text-lg font-semibold text-[var(--color-text-strong)]">Machines</h2>
        <p className="text-sm text-[var(--color-text-dim)]">Nodes, virtual machines, hosts and appliances the machine inventory sees.</p>
      </div>
      {view?.holds.map((s) => (
        <div key={keyOf(s.cluster, s.metadata?.namespace, s.metadata?.name)} role="alert" data-testid="machines-hold-banner" className="mb-3 rounded-lg border border-[var(--color-warn)] p-3 text-sm text-[var(--color-text)]">
          Source {s.metadata?.namespace}/{s.metadata?.name} holds its sweep:{' '}
          {s.status?.conditions?.find((c) => c.type === 'StaleHold')?.message}
        </div>
      ))}
      {q.error ? (
        <div className={box} role="alert" data-testid="machines-error">
          The machines cannot be read: {q.error.message}
        </div>
      ) : null}
      {!view ? (
        q.error ? null : <div className={box}>Loading machines…</div>
      ) : (
        <>
          <MachineSourcesPanel sources={view.sources} />
          <div className="mb-3 flex flex-wrap gap-4">
            {FACETS.map((f) => (
              <label key={f.key} className="inline-flex items-center gap-2 text-sm text-[var(--color-text-dim)]">
                {f.label}
                <select
                  data-testid={`machines-facet-${f.key}`}
                  className={select}
                  value={filter[f.key]}
                  onChange={(e) => setFilter({ ...filter, [f.key]: e.target.value })}
                >
                  <option value="">All ({view.machines.length})</option>
                  {f.values.map((v) => (
                    <option key={v} value={v}>
                      {v} ({view.machines.filter((m) => facetValue(m, f.key) === v).length})
                    </option>
                  ))}
                </select>
              </label>
            ))}
            <label className="inline-flex items-center gap-2 text-sm text-[var(--color-text-dim)]">
              Health
              <select data-testid="machines-facet-health" className={select} value={health} onChange={(e) => setHealth(e.target.value as Health | '')}>
                <option value="">All ({view.machines.length})</option>
                {HEALTH.map((h) => (
                  <option key={h} value={h}>
                    {h} ({view.machines.filter((m) => isHealth(m, h)).length})
                  </option>
                ))}
              </select>
            </label>
          </div>
          {shown.length === 0 ? (
            <div className={box} data-testid="machines-empty">
              {view.machines.length === 0 ? 'No Machine objects on this Sovereign.' : 'No machine matches the filters.'}
            </div>
          ) : (
            <div className="overflow-x-auto rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)]">
              <table className="w-full border-collapse text-sm" data-testid="machines-table">
                <thead className="text-xs uppercase tracking-wide text-[var(--color-text-dim)]">
                  <tr className="border-b border-[var(--color-border)]">
                    {[...headers, ...(regions ? ['Region'] : [])].map((h) => (
                      <th key={h} className="px-3 py-2 text-left font-medium">
                        {h}
                      </th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {shown.map((m) => {
                    const name = m.metadata?.name ?? ''
                    const href = resourceDetailHref(base, 'machine', m.metadata?.namespace, name)
                    const hardening = view.report('hardening', m)
                    const os = [m.status?.os?.family, m.status?.os?.version].filter(Boolean).join(' ')
                    const cells = [
                      m.spec?.class ?? '—',
                      m.status?.ownership ?? '—',
                      m.status?.phase ?? '—',
                      os || '—',
                      m.status?.primaryAddress || '—',
                      lastScan(m, hardening),
                      findings(view.report('vulnerability', m)),
                      score(hardening),
                      quarantineText(m),
                      ...(regions ? [regionLabel(m.cluster ?? '')] : []),
                    ]
                    return (
                      <tr
                        key={keyOf(m.cluster, m.metadata?.namespace, name)}
                        data-testid={`machines-row-${name}`}
                        className="cursor-pointer border-b border-[var(--color-border)] last:border-0 hover:bg-[var(--color-bg-3)]"
                        onClick={(e) => {
                          if (!(e.target as HTMLElement).closest('a')) window.location.assign(href)
                        }}
                      >
                        <td className="px-3 py-2">
                          <a href={href} className="text-[var(--color-accent)] hover:underline">
                            {name}
                          </a>
                        </td>
                        {cells.map((c, i) => (
                          <td key={i} className="px-3 py-2 text-[var(--color-text)]">
                            {c}
                          </td>
                        ))}
                      </tr>
                    )
                  })}
                </tbody>
              </table>
              <div className="px-3 py-2 text-xs text-[var(--color-text-dim)]">
                {shown.length} of {view.machines.length} machines
              </div>
            </div>
          )}
        </>
      )}
    </div>
  )
}
