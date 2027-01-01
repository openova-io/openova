/**
 * continuumDashboard.model — pure readers for the topology-transition
 * dashboard (ADR-0015 D8). Every value is read verbatim from the Continuum
 * CR's own status; see ContinuumDashboard.tsx.
 */
import type { K8sObject } from '@/widgets/architecture-graph/useK8sCacheStream'

export const TRANSITION_PHASES = ['traffic-off', 'data-primary', 'peers', 'traffic-on'] as const

export interface Activity {
  id: string
  phase?: string
  member?: string
  state?: string
  startedAt?: string
  finishedAt?: string
  message?: string
}

export interface TransitionRecord {
  id?: string
  group?: string
  from?: string
  to?: string
  startedAt?: string
  outcome?: string
  message?: string
  lossMode?: boolean
}

/** Would the member's database survive the loss of a region, since when, and why. */
export interface RegionLoss {
  state: 'Covered' | 'Not covered' | 'Not known'
  since?: string
  message?: string
}

export interface ContinuumMember {
  namespace: string
  name: string
  application: string
  region?: string
  desired?: string
  committed?: string
  leaseHolder?: string
  ready: { state: string; reason?: string; message?: string }
  /** Absent for a member that has no database in two regions. */
  regionLoss?: RegionLoss
  transition?: TransitionRecord
  activity: Activity[]
}

export interface ContinuumGroup {
  id: string
  members: ContinuumMember[]
  transition?: TransitionRecord
  leaseHolder?: string
}

function rec(v: unknown): Record<string, unknown> {
  return v && typeof v === 'object' ? (v as Record<string, unknown>) : {}
}

function str(v: unknown): string | undefined {
  return typeof v === 'string' && v !== '' ? v : undefined
}

/** The object's own Ready condition, verbatim (the D7 statusOf contract). */
export function readyOf(o: K8sObject): { state: string; reason?: string; message?: string } {
  const conds = rec(o.status)['conditions']
  if (Array.isArray(conds)) {
    for (const c of conds) {
      const m = rec(c)
      if (m['type'] !== 'Ready') continue
      const state = m['status'] === 'True' ? 'Ready' : m['status'] === 'False' ? 'NotReady' : 'Unknown'
      return { state, reason: str(m['reason']), message: str(m['message']) }
    }
  }
  return { state: 'Unknown' }
}

/**
 * The condition RegionLossCovered, wherever the controller wrote it. A database
 * in two regions whose Continuum does not carry it is not known, never covered.
 */
export function regionLossOf(o: K8sObject): RegionLoss | undefined {
  const spec = rec(o.spec)
  const regions = spec['regions']
  const conds = rec(o.status)['conditions']
  const c = rec(Array.isArray(conds) ? conds.find((x) => rec(x)['type'] === 'RegionLossCovered') : undefined)
  const database = rec(spec['transition'])['stateful'] === true && Array.isArray(regions) && regions.length > 1
  if (!c['status'] && !database) return undefined
  return {
    state: c['status'] === 'True' ? 'Covered' : c['status'] === 'False' ? 'Not covered' : 'Not known',
    since: str(c['lastTransitionTime']),
    message: str(c['message']) ?? (c['status'] ? undefined : 'the Continuum has not reported it'),
  }
}

const LOSS_RANK = { Covered: 0, 'Not known': 1, 'Not covered': 2 } as const

/** The worse of two regions' answers; of two equal ones, the one that stands longer. */
function worse(a?: RegionLoss, b?: RegionLoss): RegionLoss | undefined {
  if (!a || !b) return a ?? b
  if (a.state !== b.state) return LOSS_RANK[a.state] > LOSS_RANK[b.state] ? a : b
  return (b.since ?? '') < (a.since ?? '') ? b : a
}

/**
 * The installation's answer: covered only while every protected database is.
 * Undefined where no database is protected.
 */
export function installationRegionLoss(groups: ContinuumGroup[]): RegionLoss | undefined {
  const all = groups.flatMap((g) => g.members).flatMap((m) => (m.regionLoss ? [{ name: `${m.namespace}/${m.application}`, loss: m.regionLoss }] : []))
  if (all.length === 0) return undefined
  const names = (s: RegionLoss['state']) => all.filter((x) => x.loss.state === s).map((x) => x.name)
  const not = names('Not covered')
  const unknown = names('Not known')
  const parts = [
    not.length ? `${not.length} of ${all.length} databases not covered: ${not.join(', ')}` : '',
    unknown.length ? `${unknown.length} of ${all.length} databases not known: ${unknown.join(', ')}` : '',
  ].filter(Boolean)
  const state = not.length ? 'Not covered' : unknown.length ? 'Not known' : 'Covered'
  // The installation is uncovered since its first database is, and covered since its last one is.
  const times = all.filter((x) => x.loss.state === state).flatMap((x) => x.loss.since ?? []).sort()
  return {
    state,
    since: state === 'Covered' ? times.at(-1) : times[0],
    message: parts.join('; ') || `all ${all.length} protected databases have a copy in the peer region that every write waits for`,
  }
}

export function memberOf(o: K8sObject): ContinuumMember {
  const spec = rec(o.spec)
  const status = rec(o.status)
  const appRef = str(spec['applicationRef']) ?? ''
  const application = appRef.includes('/') ? appRef.split('/', 2)[1] : appRef
  const acts = Array.isArray(status['activity']) ? (status['activity'] as unknown[]) : []
  return {
    namespace: o.metadata?.namespace ?? '',
    name: o.metadata?.name ?? '',
    application,
    region: o.clusterId,
    desired: str(status['desiredPrimaryRegion']) ?? str(spec['desiredPrimaryRegion']),
    committed: str(status['primaryRegion']),
    leaseHolder: str(status['leaseHolder']),
    ready: readyOf(o),
    regionLoss: regionLossOf(o),
    transition: status['transition'] ? (rec(status['transition']) as TransitionRecord) : undefined,
    activity: acts.map((a) => rec(a) as unknown as Activity).filter((a) => typeof a.id === 'string'),
  }
}

/** a carries a more recent transition record than b (record > none, then startedAt, then entries). */
function newer(a: ContinuumMember, b: ContinuumMember): boolean {
  const ra = a.transition?.id ? 1 : 0
  const rb = b.transition?.id ? 1 : 0
  if (ra !== rb) return ra > rb
  const sa = a.transition?.startedAt ?? ''
  const sb = b.transition?.startedAt ?? ''
  if (sa !== sb) return sa > sb
  return a.activity.length > b.activity.length
}

/**
 * groupContinuums folds the per-region copies of every Continuum into one
 * member (the copy carrying the most recent transition record wins — every
 * region mirrors the same record from Git; the worst answer on the loss of a
 * region is kept whichever copy wins) and groups members by
 * status.transition.group.
 */
export function groupContinuums(objs: K8sObject[]): ContinuumGroup[] {
  const byMember = new Map<string, ContinuumMember>()
  for (const o of objs) {
    const m = memberOf(o)
    const key = `${m.namespace}/${m.name}`
    const prev = byMember.get(key)
    const win = !prev || newer(m, prev) ? m : prev
    byMember.set(key, { ...win, regionLoss: worse(prev?.regionLoss, m.regionLoss) })
  }
  const groups = new Map<string, ContinuumGroup>()
  for (const m of byMember.values()) {
    const id = m.transition?.group ?? `${m.namespace}/${m.name}`
    const g = groups.get(id) ?? { id, members: [] }
    g.members.push(m)
    if (m.transition?.id && (!g.transition?.startedAt || (m.transition.startedAt ?? '') > g.transition.startedAt)) {
      g.transition = m.transition
    }
    if (m.leaseHolder) g.leaseHolder = m.leaseHolder
    if (!g.transition && m.transition) g.transition = m.transition
    groups.set(id, g)
  }
  const out = [...groups.values()]
  for (const g of out) g.members.sort((a, b) => a.name.localeCompare(b.name))
  out.sort((a, b) => a.id.localeCompare(b.id))
  return out
}

/** The member's entry for one phase, verbatim. */
export function phaseEntry(m: ContinuumMember, phase: string): Activity | undefined {
  return m.activity.find((a) => a.phase === phase)
}
