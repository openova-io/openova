/**
 * frameworks.ts — the reads of screen S9 of the posture hub (CMP-123),
 * Frameworks, shared by the list (FrameworksTab) and one framework
 * (FrameworkDetail).
 *
 * Route R15, /frameworks and /frameworks/{fid}, judges the cluster of the
 * request only (a region filter or a scope that names another cluster reads
 * nothing and says so), and a benchmark framework (native) at the scope of the
 * Sovereign only. The server hides draft frameworks: the screen asks for them
 * (drafts=true) only when /whoami names a sovereign-admin's session. A check
 * of a control opens the workloads that fail or warn on it, read from route R3
 * on the same cluster: a mapped control fails on either result.
 */
import { errorSentence, getJSON, getText, SOVEREIGN, url, useRoute, type FindingRow, type Page, type Scope } from './api'
import { meSentence, useMe } from './decisions'
import type { Hub } from './PostureLayout'
import type { PostureState } from './state'
import { allPages, notKnownRegions, otherCluster, useRequestCluster, type ControlRow, type FrameworkRow } from './security/reads'

/** One check of a control of a mapped framework on route R15: fail counts its fail and warn results. */
export interface FrameworkCheck {
  id: string
  fail: number
  pass: number
  notMeasured: number
}

/** One control of route R15 for one framework; a control of a native framework has no check. */
export interface FrameworkControl extends ControlRow {
  checks: FrameworkCheck[]
}

export interface FrameworkAnswer {
  framework: FrameworkRow
  controls: FrameworkControl[]
}

/** How the sentences of the screen name route R15. */
export const ROUTE = 'the frameworks route'

/** The keys of a framework's view, left behind when another framework or the list opens. */
export const LEAVE: Partial<PostureState> = { open: '', sort: '', group: '', cols: '' }

/** Where route R15 answers for the view, and whether the session asks for drafts. */
export interface Where {
  cluster: string
  /** Why R15 has no answer for the view ('' when it answers). */
  gap: string
  drafts: boolean
  /** Why drafts are not asked for although the session may be a sovereign-admin's: /whoami failed. */
  draftsNote: string
  /** The cluster and the session are known and the view is the cluster's: R15 may be read. */
  ready: boolean
  others: Array<{ cluster: string; sentence: string }>
}

export function useWhere(hub: Hub): Where {
  const req = useRequestCluster(hub.sov)
  const me = useMe()
  const gap = req.error
    ? `Not known: the cluster ${ROUTE} reads is not read — ${errorSentence(req.error)}`
    : !req.pending && !req.cluster
      ? `Not known: the posture route names no cluster of the request, and ${ROUTE} reads that cluster only.`
      : otherCluster(req.cluster, hub.region, hub.scope, ROUTE)
  return {
    cluster: req.cluster,
    gap,
    drafts: me.data?.approver === true,
    draftsNote: me.error ? `Draft frameworks are not asked for: the session is not read — ${meSentence(me.error)}` : '',
    ready: !!req.cluster && !gap && (!!me.data || !!me.error),
    others: notKnownRegions(req.cluster, req.regions, hub.region, ROUTE),
  }
}

/** R15: the frameworks the request may see (enabled false: reads nothing). */
export function useFrameworks(sov: string, scope: Scope, drafts: boolean, enabled: boolean) {
  return useRoute(sov, ['frameworks', drafts], enabled ? scope : null, async () =>
    (await getJSON<{ items: FrameworkRow[] }>(url(sov, '/frameworks', scope ?? SOVEREIGN, '', { drafts: drafts ? 'true' : '' }))).items,
  scope)
}

/** R15: one framework with its controls (enabled false or no fid: reads nothing). */
export function useFramework(sov: string, scope: Scope, fid: string, drafts: boolean, enabled: boolean) {
  return useRoute(sov, ['framework', fid, drafts], enabled && fid ? scope : null, () =>
    getJSON<FrameworkAnswer>(url(sov, `/frameworks/${encodeURIComponent(fid)}`, scope ?? SOVEREIGN, '', { drafts: drafts ? 'true' : '' })),
  scope)
}

/** R17: framework fid judged over the scope as an OSCAL 1.1.2 assessment-results document, the bytes the route writes (drafts as R15 is asked). */
export function oscalResults(sov: string, scope: Scope, fid: string, drafts: boolean): Promise<string> {
  return getText(url(sov, '/export/oscal', scope ?? SOVEREIGN, '', { document: 'assessment-results', framework: fid, drafts: drafts ? 'true' : '' }))
}

/** R3 on the cluster R15 reads: the workloads whose result of one check is fail, and those whose result is warn ('' check: reads nothing). */
export function useFailOrWarn(sov: string, scope: Scope, cluster: string, check: string) {
  return useRoute(sov, ['framework-failing', cluster, check], check && cluster ? scope : null, async () => {
    const read = (result: 'fail' | 'warn') =>
      allPages<FindingRow>((cursor) => getJSON<Page<FindingRow>>(url(sov, '/findings', scope ?? SOVEREIGN, cluster, { check, result, cursor, limit: 500 })), 'findings')
    const [fail, warn] = await Promise.all([read('fail'), read('warn')])
    return { fail, warn }
  }, scope)
}

/** What judges a framework: the scanner's benchmark report (native) or the checks of the model (mapped). */
export const typeText = (row: FrameworkRow) => (row.type === 'native' ? "Judged by the scanner's benchmark report of the cluster." : 'Mapped to the checks of the compliance model.')
