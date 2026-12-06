/**
 * reads.ts — the reads of the Security screens of the posture hub (CMP-093):
 * Vulnerabilities, Hardening and Network and secrets, and the
 * Pod vulnerability tab of a resource. Every read is a query of useRoute
 * (api.ts): the compliance stream pushes it, and it polls only while the
 * stream is down.
 *
 * Which region each route answers for:
 *
 *   R2 /checks, R3 /findings   every region of the request, or the one region= names (CMP-150)
 *   R12 /vulnerabilities       the cluster of the request only: region= may name no other
 *   R15 /frameworks            the cluster of the request only, and a benchmark at the scope sovereign only
 *
 * The cluster of the request is the cluster of route R1 read with no region
 * (usePosture with the Sovereign scope): a screen names it beside every figure
 * of R12 or R15, and says "not known" for every other region; it never sums or
 * copies a figure of that cluster under another region's name.
 */
import {
  getJSON,
  ListLimit,
  SOVEREIGN,
  url,
  usePosture,
  useRoute,
  base,
  type CheckRow,
  type Counts,
  type FindingRow,
  type Page,
  type RegionAnswer,
  type Result,
  type Scope,
  type SubjectRef,
  type VulnSummary,
} from '../api'

/** Vulnerabilities by severity, as route R12 counts them. */
export interface SeverityCounts {
  critical: number
  high: number
  medium: number
  low: number
  unknown: number
}

/** One row of the view workloads of R12: a workload of a scanned kind; scanned is false when no report of the scanner names it. */
export interface VulnWorkloadRow {
  subject: SubjectRef
  organization: string
  application: string
  exposure: string
  scanned: boolean
  counts: SeverityCounts
  criticalOverdue: number
  highOverdue: number
  overdue: number
  fixable: number
  /** The effective result of each check of rule V of the model on the workload. */
  results: Record<string, Result>
}

/** One row of the view images of R12. */
export interface VulnImageRow {
  image: string
  digest: string
  workloads: number
  counts: SeverityCounts
  overdue: number
  fixable: number
}

/** One row of the view vulnerabilities of R12. */
export interface VulnRow {
  id: string
  severity: string
  title: string
  primaryLink: string
  score: number
  publishedDate: string
  fixedVersion: string
  workloads: number
  images: number
  /** The workloads on which it is past its deadline. */
  overdue: number
}

export type VulnView = 'workloads' | 'images' | 'vulnerabilities'

/** The checks of rule V in the model. */
export const VULN_CHECKS = ['vuln-critical-within-deadline', 'vuln-high-within-deadline'] as const

/** The most pages of 500 rows one read of every page follows. */
const ALL_PAGES = 200

/** Every page of a paged route: an error that names the limit when there are more. */
export async function allPages<T>(read: (cursor: string) => Promise<Page<T>>, what: string): Promise<T[]> {
  const items: T[] = []
  let cursor = ''
  for (let n = 0; n < ALL_PAGES; n++) {
    const p = await read(cursor)
    items.push(...p.items)
    if (!(cursor = p.nextCursor)) return items
  }
  throw new ListLimit(`This scope holds more than ${(ALL_PAGES * 500).toLocaleString('en')} ${what}; narrow it to list them all.`)
}

/** R12: every row of one view and the summary of the scope (null scope: reads nothing). */
export function useVulnView<R>(sov: string, scope: Scope, view: VulnView) {
  return useRoute(sov, ['security-vulnerabilities', view], scope, async () => {
    const last: { summary?: VulnSummary } = {}
    const items = await allPages<R>(async (cursor) => {
      const p = await getJSON<Page<R> & { summary: VulnSummary }>(url(sov, '/vulnerabilities', scope ?? SOVEREIGN, '', { view, cursor, limit: 500 }))
      last.summary = p.summary
      return p
    }, view)
    // The summary is the scope's whatever the page: the last page read gives it.
    return { items, summary: last.summary as VulnSummary }
  }, scope)
}

/** R12 at the scope of one workload: its images and its vulnerabilities ('' reads nothing). */
export function useWorkloadVulns(sov: string, wl: string) {
  const scope: Scope = wl ? { scope: 'workload', id: wl } : null
  const images = useVulnView<VulnImageRow>(sov, scope, 'images')
  const vulns = useVulnView<VulnRow>(sov, scope, 'vulnerabilities')
  return { images, vulns }
}

/** The cluster of the request (the cluster R12 and R15 read) and the regions of the Sovereign, from R1 read with no region. */
export function useRequestCluster(sov: string) {
  const q = usePosture(sov, SOVEREIGN, '')
  return { cluster: q.data?.cluster ?? '', regions: q.data?.regions ?? [], error: q.error, pending: !q.data && !q.error }
}

/** The cluster a workload or a namespace scope names; '' for a scope that spans regions. */
export function scopeCluster(scope: Scope): string {
  if (!scope || (scope.scope !== 'workload' && scope.scope !== 'namespace')) return ''
  return scope.id.split('/')[0] ?? ''
}

/**
 * Why a route that reads the cluster of the request only has no answer for
 * the view: the region filter or the scope names another cluster. '' when it
 * answers. what names the route in the sentence.
 */
export function otherCluster(own: string, region: string, scope: Scope, what: string): string {
  const named = region || scopeCluster(scope)
  return own && named && named !== own ? `Not known for ${named}: ${what} reads the cluster ${own} only.` : ''
}

/** The regions of the Sovereign other than the cluster of the request, each not known with its sentence, when the view holds every region. */
export function notKnownRegions(own: string, regions: RegionAnswer[], region: string, what: string): Array<{ cluster: string; sentence: string }> {
  if (!own || region) return []
  return regions.filter((r) => r.cluster !== own).map((r) => ({ cluster: r.cluster, sentence: `not known — ${what} reads the cluster ${own} only.` }))
}

/** R2 with the regions of its figures: every check of the model counted over the scope (null scope: reads nothing). */
export function useCheckAnswer(sov: string, scope: Scope, region: string) {
  return useRoute(sov, ['security-checks', region], scope, () => getJSON<{ items: CheckRow[]; regions?: RegionAnswer[] }>(url(sov, '/checks', scope ?? SOVEREIGN, region)), scope)
}

/** R3: every failing finding of one check over the scope ('' check: reads nothing). */
export function useFailing(sov: string, scope: Scope, region: string, check: string) {
  return useRoute(sov, ['security-failing', region, check], check ? scope : null, () =>
    allPages<FindingRow>((cursor) => getJSON<Page<FindingRow>>(url(sov, '/findings', scope ?? SOVEREIGN, region, { check, result: 'fail', cursor, limit: 500 })), 'findings'),
  scope)
}

/** Whether a check has a measured result anywhere in the scope: a pass, a fail, a warn or a waived result. */
export function measured(c: Counts): boolean {
  return c.pass + c.fail + c.warn + c.waived > 0
}

/** The failing count of a check, or null when no result of it is measured (the reason says why). */
export function failingOf(c: CheckRow | undefined, id: string): { value: number | null; reason: string } {
  if (!c) return { value: null, reason: `The compliance model has no check ${id}.` }
  if (!measured(c.counts)) return { value: null, reason: `No result of ${c.title} is measured in this scope: ${c.counts.notMeasured} not measured.` }
  return { value: c.counts.fail, reason: '' }
}

/** One framework row of route R15. */
export interface FrameworkRow {
  id: string
  title: string
  type: 'mapped' | 'native'
  draft: boolean
  score: number | null
  coverage: number | null
  controls: { pass: number; fail: number; notMeasured: number }
  notAssessed: number
  reason?: string
}

/** One control of a framework on route R15. */
export interface ControlRow {
  id: string
  title: string
  status: Result
}

/** The benchmark frameworks (native) of the model with their controls. */
export interface Benchmark {
  framework: FrameworkRow
  controls: ControlRow[]
}

/** R15: the benchmark frameworks of the cluster of the request, each with its controls (enabled false: reads nothing). */
export function useBenchmarks(sov: string, enabled: boolean) {
  return useRoute(sov, ['security-benchmarks'], enabled ? SOVEREIGN : null, async () => {
    const { items } = await getJSON<{ items: FrameworkRow[] }>(`${base(sov)}/frameworks`)
    const out: Benchmark[] = []
    for (const f of items.filter((x) => x.type === 'native')) {
      const one = await getJSON<{ framework: FrameworkRow; controls: ControlRow[] }>(`${base(sov)}/frameworks/${encodeURIComponent(f.id)}`)
      out.push({ framework: one.framework, controls: one.controls })
    }
    return out
  }, true)
}
