/**
 * e2e/gate/machines/lib.ts — what the specifications of gate check INF-G12 share (INF-175).
 *
 * INF-G12 is the check of the machine pages of the console: one specification per page, each comparing
 * the page with what the clusters of both regions hold (regionKubectl). Every expected value is computed
 * here from the cluster objects, never read from the page or from the API the page reads. A helper never
 * turns a missing object into an empty answer: a list kubectl cannot read fails the test with kubectl's
 * own message.
 */

import { expect, consoleURL, regionKubectl, type Region } from '../fixtures.ts'
import type { Page } from '@playwright/test'

export const REGIONS: readonly Region[] = ['a', 'b']

export const MACHINES = 'machines.machines.openova.io'
export const MACHINE_SOURCES = 'machinesources.machines.openova.io'
const REPORTS = 'policyreports.wgpolicyk8s.io'
/** The labels the machine controller writes on its reports: the kind of report and the machine it is of. */
const LABEL_REPORT = 'machines.openova.io/report'
const LABEL_MACHINE = 'machines.openova.io/machine'
const TRUNCATED = 'machines.openova.io/results-truncated'
const NONE = '—'

/** One Kubernetes object, as much of it as the specifications read. */
export interface Obj {
  metadata: {
    name: string
    namespace?: string
    labels?: Record<string, string>
    annotations?: Record<string, string>
    creationTimestamp?: string
  }
  spec?: { class?: string; type?: string }
  status?: {
    phase?: string
    ownership?: string
    primaryAddress?: string
    os?: { family?: string; version?: string }
    sbom?: { collectedAt?: string }
    conditions?: Array<{ type?: string; status?: string; reason?: string; message?: string }>
    /** Of a MachineSource (INF-340): its last enumeration and the sweep it holds; the fields the inventory always writes are required. */
    lastEnumeration?: {
      id: string
      finishedAt: string
      complete: boolean
      sightings: number
      created: number
      markedStale: number
      scopes?: Array<{ name: string; readable: boolean; error?: string }>
    }
    held?: { enumerationId: string; wouldMarkStale: number; live: number; since: string }
  }
  summary?: { pass?: number; fail?: number }
  results?: Array<{ result?: string; severity?: string; timestamp?: { seconds?: number } }>
}

/** The objects of one resource in every namespace of a region, optionally of a label selector. */
export async function list(region: Region, resource: string, selector = ''): Promise<Obj[]> {
  const args = ['get', resource, '-A', '-o', 'json', ...(selector ? ['-l', selector] : [])]
  const r = await regionKubectl(region, args, 120_000)
  if (r.code !== 0) throw new Error(`kubectl ${args.join(' ')} (region ${region}) exited ${r.code}: ${r.stderr.trim()}`)
  const items = (JSON.parse(r.stdout) as { items?: unknown }).items
  if (!Array.isArray(items)) throw new Error(`kubectl ${args.join(' ')} (region ${region}) answered no list of items`)
  return items as Obj[]
}

/** A Machine of a region with its hardening and its vulnerability report (none before its first scan). */
export interface Machine {
  region: Region
  obj: Obj
  hardening?: Obj
  vulnerability?: Obj
}

/** The Machine objects of both regions; with reports, each joined with the reports the controller wrote for it. */
export async function machinesOfCandidate(withReports: boolean): Promise<Machine[]> {
  const out: Machine[] = []
  for (const region of REGIONS) {
    const [machines, reports] = await Promise.all([list(region, MACHINES), withReports ? list(region, REPORTS, LABEL_REPORT) : []])
    const byKey = new Map<string, Obj>()
    for (const r of reports) {
      const key = `${r.metadata.labels?.[LABEL_REPORT]}#${r.metadata.namespace}/${r.metadata.labels?.[LABEL_MACHINE]}`
      // Two reports of one kind for one machine leave its column undefined: the clause cannot be judged.
      if (byKey.has(key)) throw new Error(`region ${region}: two machine reports ${key}: ${byKey.get(key)?.metadata.name} and ${r.metadata.name}`)
      byKey.set(key, r)
    }
    for (const m of machines) {
      const at = `${m.metadata.namespace}/${m.metadata.name}`
      out.push({ region, obj: m, hardening: byKey.get(`hardening#${at}`), vulnerability: byKey.get(`vulnerability#${at}`) })
    }
  }
  return out
}

/** The value of a facet of the Machines page for a Machine: its class, ownership or phase. */
export function facetValue(m: Obj, key: string): string {
  return (key === 'class' ? m.spec?.class : key === 'ownership' ? m.status?.ownership : key === 'phase' ? m.status?.phase : undefined) ?? ''
}

/** The values of spec.class, status.ownership and status.phase that the Machine schema of region a allows. */
export async function facetValues(): Promise<Record<'class' | 'ownership' | 'phase', string[]>> {
  const r = await regionKubectl('a', ['get', 'crd', MACHINES, '-o', 'json'], 120_000)
  if (r.code !== 0) throw new Error(`kubectl get crd ${MACHINES} (region a) exited ${r.code}: ${r.stderr.trim()}`)
  type Props = Record<string, { enum?: string[]; properties?: Props }>
  const crd = JSON.parse(r.stdout) as { spec?: { versions?: Array<{ storage?: boolean; schema?: { openAPIV3Schema?: { properties?: Props } } }> } }
  const top = crd.spec?.versions?.find((v) => v.storage)?.schema?.openAPIV3Schema?.properties ?? {}
  const out = {
    class: top.spec?.properties?.class?.enum ?? [],
    ownership: top.status?.properties?.ownership?.enum ?? [],
    phase: top.status?.properties?.phase?.enum ?? [],
  }
  for (const [k, v] of Object.entries(out)) expect(v.length, `the Machine schema lists the values of ${k}`).toBeGreaterThan(1)
  return out
}

/** The newer of the machine's bill of materials and its hardening report, in minutes, UTC. */
function lastScan(m: Machine): string {
  const times = [Date.parse(m.obj.status?.sbom?.collectedAt ?? '')]
  for (const r of m.hardening?.results ?? []) times.push((r.timestamp?.seconds ?? NaN) * 1000)
  const known = times.filter((t) => Number.isFinite(t))
  return known.length === 0 ? NONE : `${new Date(Math.max(...known)).toISOString().slice(0, 16).replace('T', ' ')} UTC`
}

/** The open (failed) critical and high findings of the vulnerability report; a lower bound when the report was cut inside them. */
function findings(m: Machine): string {
  const r = m.vulnerability
  if (!r) return NONE
  const results = r.results ?? []
  const open = (x: (typeof results)[number]) => x.result === 'fail' && (x.severity === 'critical' || x.severity === 'high')
  const count = (s: string) => results.filter((x) => open(x) && x.severity === s).length
  const cut = r.metadata.annotations?.[TRUNCATED] === 'true' && results.length > 0 && open(results[results.length - 1])
  return `${cut ? 'at least ' : ''}${count('critical')} critical, ${count('high')} high`
}

/** The hardening score: pass / (pass + fail) of the hardening report's summary, in whole percent. */
function score(m: Machine): string {
  const pass = m.hardening?.summary?.pass ?? 0
  const fail = m.hardening?.summary?.fail ?? 0
  return pass + fail === 0 ? NONE : `${Math.round((100 * pass) / (pass + fail))} %`
}

/** The cells a row of the Machines page must show for a Machine, the region column left out. */
export function expectedCells(m: Machine): string[] {
  const s = m.obj.status ?? {}
  const os = [s.os?.family, s.os?.version].filter(Boolean).join(' ')
  return [m.obj.metadata.name, m.obj.spec?.class || NONE, s.ownership || NONE, s.phase || NONE, os || NONE, s.primaryAddress || NONE, lastScan(m), findings(m), score(m)]
}

/** The cells of the rows the Machines page shows, the region column left out. */
export async function pageRows(page: Page): Promise<string[][]> {
  return page
    .locator('[data-testid^="machines-row-"]')
    .evaluateAll((els) => els.map((e) => Array.from(e.querySelectorAll('td'), (td) => (td.textContent ?? '').trim()).slice(0, 9)))
}

/** '' when two lists of rows hold the same rows as many times each; else what is missing and what is extra. */
export function rowDiff(want: string[][], got: string[][]): string {
  const left = got.map((r) => r.join(' | '))
  const missing: string[] = []
  for (const r of want.map((x) => x.join(' | '))) {
    const i = left.indexOf(r)
    if (i < 0) missing.push(r)
    else left.splice(i, 1)
  }
  if (missing.length === 0 && left.length === 0) return ''
  return `${want.length} rows wanted, ${got.length} shown; missing: [${missing.slice(0, 5).join('] [')}]; not wanted: [${left.slice(0, 5).join('] [')}]`
}

/** Opens the Machines page of the cloud view and waits until it shows its table (a read error fails here). */
export async function openMachines(page: Page): Promise<void> {
  await page.goto(consoleURL('/cloud?view=list&kind=machines'))
  await expect(page.getByTestId('cloud-list-view-active-machines')).toBeVisible({ timeout: 60_000 })
  const table = page.getByTestId('machines-table')
  await expect(table.or(page.getByTestId('machines-error')), 'the Machines page shows its table or its read error').toBeVisible({ timeout: 90_000 })
  await expect(page.getByTestId('machines-error'), 'the Machines page reads its lists').toHaveCount(0)
  await expect(table, 'the Machines page lists machines').toBeVisible({ timeout: 90_000 })
}
