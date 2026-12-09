/**
 * fixture.ts — the compliance routes of one Sovereign as the tests of the
 * posture hub read them (CMP-052): cluster c1 with web and db of the
 * Organization acme and coredns of kube-system. The same answers serve the
 * routes of the Organization of the session (/v1/org/compliance, CMP-141),
 * which add the waiver policy and send no comparison with the Sovereign.
 * installFetch answers each route, records every URL asked for, and answers
 * 404 with no body for a route it does not know (the runtime view is such a
 * route).
 */
import { vi } from 'vitest'

const counts = (pass: number, fail: number, notMeasured = 0) => ({ pass, fail, warn: 0, na: 0, waived: 0, exempt: 0, notMeasured })
const ref = (namespace: string, kind: string, name: string) => ({ cluster: 'c1', namespace, kind, name })

export const POSTURE = {
  scope: 'sovereign', id: '', cluster: 'c1', overall: 71, level: 'L3', partial: false, capped: false, modelVersion: '1.0.0',
  subjects: 3, subjectsFailing: 2, counts: counts(9, 2, 4),
  comparison: { reliability: 83, capacity: 100, exposure: 50, runtime: null },
  axes: [
    { id: 'reliability', title: 'Reliability', group: 'run', value: 83, level: 'L4', subjects: 3, notMeasured: 0, gap: 'replicas', gapLost: 2, reason: '' },
    { id: 'capacity', title: 'Capacity', group: 'run', value: 100, level: 'L5', subjects: 2, notMeasured: 1, gap: '', gapLost: 0, reason: '' },
    { id: 'exposure', title: 'Exposure', group: 'security', value: 50, level: 'L2', subjects: 2, notMeasured: 1, gap: 'nodeport', gapLost: 8, reason: '' },
    { id: 'runtime', title: 'Runtime', group: 'security', value: null, level: '', subjects: 0, notMeasured: 0, gap: '', gapLost: 0, reason: 'No runtime data.' },
  ],
}

const check = (id: string, title: string, axis: string, fail: number, extra: object = {}) => ({
  id, title, axis, source: 'kyverno', severity: 'high', weight: 4, mandatory: false, mode: 'audit', ownerSide: 'organization',
  remediation: `fix ${id}`, counts: counts(2, fail), passRate: fail ? 66 : 100, ...extra,
})

export const CHECKS = [
  check('replicas', 'Two replicas', 'reliability', 1),
  check('probes', 'Probes present', 'reliability', 0),
  check('requests', 'Requests set', 'capacity', 0),
  check('hpa', 'Autoscaler', 'capacity', 0, { weight: 0 }),
  check('nodeport', 'No node port', 'exposure', 1, { mandatory: true, mode: 'enforce', remediation: 'use a gateway route' }),
]

const subject = (namespace: string, kind: string, name: string, score: number | null, mandatoryFailing: number, criticalOverdue: number) => ({
  subject: ref(namespace, kind, name), organization: namespace === 'acme' ? 'acme' : '', environment: '', application: namespace === 'acme' ? name : '',
  exposure: 'production', score, level: score === null ? '' : 'L3', capped: false, counts: counts(3, mandatoryFailing ? 1 : 0),
  mandatoryFailing, vulnerabilities: { critical: criticalOverdue, high: 1, criticalOverdue, fixable: 1, scanned: true },
})

export const SUBJECTS = [subject('acme', 'Deployment', 'web', 62, 1, 0), subject('acme', 'StatefulSet', 'db', 88, 0, 2), subject('kube-system', 'Deployment', 'coredns', null, 0, 0)]

const finding = (c: string, result: string, message: string) => ({
  check: c, result, reportedResult: result, subject: ref('acme', 'Deployment', 'web'), organization: 'acme', application: 'web', message,
  evidence: message ? { apiVersion: 'wgpolicyk8s.io/v1alpha2', kind: 'PolicyReport', namespace: 'acme', name: 'r' } : null,
  remediation: `fix ${c}`, ownerSide: 'organization', observedAt: message ? '2026-11-20T09:00:04Z' : null,
})

export const WEB = {
  subject: SUBJECTS[0],
  findings: [finding('replicas', 'fail', 'one replica'), finding('probes', 'pass', 'probes set'), finding('requests', 'pass', 'requests set'), finding('hpa', 'not-measured', ''), finding('nodeport', 'pass', 'no node port')],
  decisions: [],
}

const inDays = (d: number) => new Date(Date.now() + d * 86_400_000).toISOString()
export const DECISIONS = [
  { name: 'cd-1', decision: 'waive', state: 'pending', organization: 'acme', expiresAt: inDays(30) },
  { name: 'cd-2', decision: 'waive', state: 'active', organization: 'acme', expiresAt: inDays(3) },
  { name: 'cd-3', decision: 'waive', state: 'active', organization: 'other', expiresAt: inDays(60) },
]

/** n workloads w0, w1, … of the Organization acme: the first 100 of the namespace and Application early, the others of late. */
export const manySubjects = (n: number) =>
  Array.from({ length: n }, (_, i) => ({ ...subject(i < 100 ? 'early' : 'late', 'Deployment', `w${i}`, 50, 0, 0), organization: 'acme', application: i < 100 ? 'early' : 'late' }))

/** The subjects the route serves (SUBJECTS unless given), at most pageSize a page; the routes whose answer never comes; those that answer 500. */
export interface FixtureOptions {
  subjects?: unknown[]
  pageSize?: number
  pending?: string[]
  failing?: string[]
}

type Answer = { status: number; body?: unknown }

/** The waiver policy of c1 as the routes of an Organization serve it (CMP-141): c1 configured, c2 not. */
export const ORG_POLICY = {
  cluster: 'c1',
  items: [
    { cluster: 'c1', configured: true, requiredApprovals: 2, maxDays: 45, reasonCodes: ['vendor-fix-pending', 'compensating-control'], waivable: { replicas: true, nodeport: false } },
    { cluster: 'c2', configured: false, requiredApprovals: 7, maxDays: 9, reasonCodes: ['ignored'], waivable: null },
  ],
}

/** The answer of a URL of the compliance routes of Sovereign d1 or of the Organization of the session; null for a route the fixture does not serve. */
function answer(u: URL, o: FixtureOptions): Answer | null {
  const path = u.pathname.replace(/^.*\/v1\/(sovereigns\/d1|org)\/compliance/, '')
  if (path === '/decisions/policy') return u.pathname.includes('/v1/org/') ? { status: 200, body: ORG_POLICY } : null
  // Under the routes of an Organization the server sends no comparison with the Sovereign.
  if (path === '/posture') return { status: 200, body: { ...POSTURE, ...(u.searchParams.has('scope') ? { scope: u.searchParams.get('scope') } : {}), id: u.searchParams.get('scopeId') ?? '', ...(u.pathname.includes('/v1/org/') ? { comparison: {} } : {}) } }
  if (path === '/checks') return { status: 200, body: { items: CHECKS.filter((c) => !u.searchParams.get('axis') || c.axis === u.searchParams.get('axis')) } }
  if (path === '/subjects') {
    const all = o.subjects ?? SUBJECTS
    const from = Number(u.searchParams.get('cursor') || 0)
    const to = Math.min(all.length, from + Math.min(Number(u.searchParams.get('limit') || 50), o.pageSize ?? 500))
    return { status: 200, body: { items: all.slice(from, to), nextCursor: to < all.length ? String(to) : '' } }
  }
  if (path === '/subjects/c1/acme/Deployment/web' || path === '/subjects/c1/acme/deployment/web') return { status: 200, body: WEB }
  if (path.startsWith('/subjects/')) return { status: 404, body: { error: 'scope-not-found', detail: 'no subject belongs to the scope' } }
  if (path === '/findings') return { status: 200, body: { items: WEB.findings.filter((f) => f.result === u.searchParams.get('result') && (!u.searchParams.get('check') || f.check === u.searchParams.get('check'))), nextCursor: '' } }
  if (path === '/vulnerabilities') return { status: 200, body: { items: [], nextCursor: '', summary: { criticalOverdue: 2, highOverdue: 0, fixable: 3, notScanned: 0 } } }
  if (path === '/resilience') return { status: 200, body: { items: [], summary: { schedules: 0, schedulesFailing: 0, unread: ['schedule'] } } }
  if (path === '/decisions') return { status: 200, body: { items: DECISIONS } }
  return null
}

/** Puts a fetch in place that answers the routes and records the URLs asked for. */
export function installFetch(o: FixtureOptions = {}): string[] {
  const asked: string[] = []
  vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    asked.push(u.pathname + u.search)
    if (o.pending?.some((p) => u.pathname.endsWith(p))) return new Promise<Response>(() => {})
    const a = o.failing?.some((p) => u.pathname.endsWith(p)) ? { status: 500, body: { error: 'internal', detail: 'no answer' } } : (answer(u, o) ?? { status: 404 })
    return new Response(a.body === undefined ? '404 page not found' : JSON.stringify(a.body), { status: a.status, headers: { 'Content-Type': a.body === undefined ? 'text/plain' : 'application/json' } })
  })
  return asked
}
