/**
 * decisionServer.ts — the decision routes of one Sovereign as the tests of
 * screen S10 and the waiver dialogs read them (CMP-082): a server that keeps
 * the decisions, answers routes R8 to R11, R5 of the workload web, /whoami
 * for each session and the compliance model of region c1, by the rules of
 * the API; every other route is the answer of fixture.ts.
 *
 * A write is committed, not applied: it changes what the routes answer only
 * when the test calls apply(), as the regions do when they apply a commit,
 * and apply() sends one change frame on every open compliance stream only
 * when something changed. A write the API refuses changes nothing and sends
 * no frame.
 *
 * A remediation request (CMP-085) is open, overdue from its dueAt on by this
 * server's clock (now), or resolved: by a person with a reason (revoked), or
 * measured gone while its check is in fixed, the checks whose finding on web
 * no longer fails; it opens again when the check leaves fixed. Its refusals
 * are those of route R9 and R11 in the order the API checks them.
 */
import { vi } from 'vitest'
import { FakeEventSource } from './fakeEventSource'
import { installFetch, WEB } from '@/pages/sovereign/posture/fixture'

export interface Session {
  email: string
  name: string
  tier: string
  orgScoped?: boolean
}

export const ALICE: Session = { email: 'alice@example.org', name: 'Alice Roe', tier: 'admin' }
export const BOB: Session = { email: 'bob@example.org', name: 'Bob Said', tier: 'admin' }
export const VIEWER: Session = { email: 'vera@example.org', name: 'Vera', tier: 'viewer' }

export const REASON_CODES = ['false-positive', 'compensating-control', 'fix-scheduled', 'vendor-dependency', 'accepted-risk']

/** The spec of the model of region c1: one approval, at most 90 days, and the check nodeport not waivable. */
export const MODEL_SPEC = {
  waivers: { requiredApprovals: 1, maxDays: 90, reasonCodes: REASON_CODES },
  checks: [{ id: 'replicas' }, { id: 'probes' }, { id: 'requests' }, { id: 'hpa' }, { id: 'nodeport', waivable: false }],
}

interface Spec {
  decision: string
  organization: string
  target: { check: string; namespace: string; kind?: string; name?: string }
  reason: { code: string; text: string }
  requestedBy: { email: string; name: string }
  requestedAt: string
  expiresAt?: string
  dueAt?: string
  approvals: Array<{ by: { email: string; name: string }; at: string; verdict: string; note?: string }>
  revoked: { by: { email: string; name: string }; at: string; note?: string } | null
}

export interface Held {
  name: string
  cluster: string
  changeId: string
  spec: Spec
}

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
const same = (a: string, b: string) => a.toLowerCase() === b.toLowerCase()
const approver = (s: Session) => !s.orgScoped && (s.tier === 'admin' || s.tier === 'owner')

export class DecisionServer {
  /** The decisions the regions applied. */
  held: Held[] = []
  /** The writes committed and not yet applied. */
  private queue: Array<() => void> = []
  /** Every request: the session, the method and the path with its query. */
  requests: Array<{ who: string; method: string; url: string }> = []
  /** Routes that answer an error instead: the path's end (e.g. '/decisions', '/approvals', 'whoami'), a part of the query, and the answer; status 0 is a request that never reaches the API. */
  failing: Array<{ end: string; method?: string; query?: string; status: number; body?: unknown }> = []
  /** Routes that never answer: the end of the path with its query. */
  pending: string[] = []
  model: unknown = MODEL_SPEC
  /** The checks whose finding on web is measured gone in region c1: they pass, and a remediation request of one is resolved. */
  fixed = new Set<string>()
  frames = 0
  private seq = 0
  private fallback: typeof fetch
  now = () => Date.now()

  constructor() {
    installFetch()
    this.fallback = globalThis.fetch
  }

  stateOf(h: Held): string {
    const s = h.spec
    if (s.decision === 'remediate') {
      if (s.revoked || this.fixed.has(s.target.check)) return 'resolved'
      return !s.dueAt || Date.parse(s.dueAt) <= this.now() ? 'overdue' : 'open'
    }
    if (s.revoked) return 'revoked'
    if (s.approvals.some((a) => a.verdict === 'reject')) return 'rejected'
    if (Date.parse(s.expiresAt ?? '') <= this.now()) return 'expired'
    const ok = new Set(s.approvals.filter((a) => a.verdict === 'approve' && !same(a.by.email, s.requestedBy.email)).map((a) => a.by.email.toLowerCase()))
    return ok.size < 1 ? 'pending' : 'active'
  }

  row(h: Held) {
    return { name: h.name, decision: h.spec.decision, state: this.stateOf(h), organization: h.spec.organization, target: h.spec.target, reason: h.spec.reason,
      requestedBy: h.spec.requestedBy, requestedAt: h.spec.requestedAt, expiresAt: h.spec.expiresAt ?? null, dueAt: h.spec.dueAt ?? null, approvals: h.spec.approvals, revoked: h.spec.revoked,
      subjectsCovered: 1, changeId: h.changeId, cluster: h.cluster }
  }

  /** A decision already applied, as a test sets it up. */
  add(name: string, by: Session, over: Partial<Spec> = {}, cluster = 'c1'): Held {
    const h: Held = { name, cluster, changeId: `CH-${name}`, spec: {
      decision: 'waive', organization: 'acme', target: { check: 'replicas', namespace: 'acme', kind: 'Deployment', name: 'web' },
      reason: { code: 'fix-scheduled', text: 'A second replica ships with the next release.' }, requestedBy: { email: by.email, name: by.name },
      requestedAt: new Date(this.now() - 3_600_000).toISOString(), expiresAt: new Date(this.now() + 30 * 86_400_000).toISOString(), approvals: [], revoked: null, ...over } }
    this.held.push(h)
    return h
  }

  /** The regions apply every committed write; one change frame goes out when something changed. */
  apply(): number {
    const n = this.queue.length
    for (const f of this.queue.splice(0)) f()
    if (n > 0) this.push()
    return n
  }

  /** A change frame of kind decision on every open compliance stream, naming the workload web and its scopes. */
  push(): void {
    this.frames++
    const frame = { seq: ++this.seq, cluster: 'c1', kinds: ['decision'], scopes: [
      { scope: 'workload', id: 'c1/acme/Deployment/web' }, { scope: 'namespace', id: 'c1/acme' }, { scope: 'organization', id: 'acme' }, { scope: 'sovereign', id: '' }] }
    for (const es of FakeEventSource.live().filter((e) => e.url.includes('/compliance/stream'))) es.emit('change', frame)
  }

  /** The requests of one session to a path ending with end (the query left out), of a method. */
  count(who: string, end: string, method = 'GET'): number {
    return this.requests.filter((r) => r.who === who && r.method === method && r.url.split('?')[0].endsWith(end)).length
  }

  /** Puts a fetch in place that answers as the session. */
  install(who: Session): void {
    vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => this.handle(who, input, init))
  }

  async handle(who: Session, input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    const method = (init.method ?? 'GET').toUpperCase()
    this.requests.push({ who: who.email, method, url: u.pathname + u.search })
    if (this.pending.some((p) => (u.pathname + u.search).endsWith(p))) return new Promise<Response>(() => {})
    const f = this.failing.find((x) => u.pathname.endsWith(x.end) && (!x.method || x.method === method) && (x.query === undefined || (x.query === '' ? !u.search : u.search.includes(x.query))))
    if (f?.status === 0) throw new TypeError('Failed to fetch')
    if (f) return f.body === undefined ? new Response('', { status: f.status }) : json(f.status, f.body)
    const path = u.pathname.replace(/^.*\/v1\/sovereigns\/d1\/compliance/, '')
    if (u.pathname.endsWith('/v1/whoami')) {
      return json(200, { email: who.email, sub: who.email, verified: true, tier: who.tier, ...(who.orgScoped ? { orgScoped: true, org: 'acme' } : {}), realm_access: { roles: [`catalyst-${who.tier}`] } })
    }
    if (u.pathname.endsWith('/v1/sovereigns/d1/k8s/compliancemodel')) {
      return json(200, { kind: 'compliancemodel', cluster: 'c1', items: this.model ? [{ apiVersion: 'compliance.openova.io/v1alpha1', kind: 'ComplianceModel', metadata: { name: 'default' }, spec: this.model }] : [] })
    }
    if (path === '/decisions' && method === 'GET') {
      const rows = this.held.map((h) => this.row(h)).filter((r) =>
        u.searchParams.get('mine') === 'true' ? same(r.requestedBy.email, who.email)
          : u.searchParams.get('toDecide') === 'true' ? r.state === 'pending' && approver(who) && !same(r.requestedBy.email, who.email) && !r.approvals.some((a) => same(a.by.email, who.email))
            : true)
      return json(200, { items: rows.sort((a, b) => a.name.localeCompare(b.name)) })
    }
    if (path === '/decisions' && method === 'POST') return this.create(who, JSON.parse(String(init.body)))
    const m = /^\/decisions\/([^/]+)\/(approvals|revocation)$/.exec(path)
    if (m && method === 'POST') return this.change(who, decodeURIComponent(m[1]), m[2], JSON.parse(String(init.body)))
    if (path === '/subjects/c1/acme/Deployment/web') return json(200, this.web())
    if (path === '/findings') {
      const r = await this.fallback(input, init)
      const body = (await r.json()) as { items: Array<{ check: string }>; nextCursor: string }
      return json(200, { ...body, items: body.items.map((f) => ({ ...f, ...this.decisionOf(f.check) })) })
    }
    return this.fallback(input, init)
  }

  /** The waiver a finding row of the check on web names: the active one, else a pending one, else the latest; a remediation request never. */
  private decisionOf(check: string): { decision?: string; decisionState?: string } {
    let best: { decision?: string; decisionState?: string } = {}
    let rank = -1
    for (const h of this.held.filter((x) => x.spec.target.check === check && x.spec.decision !== 'remediate')) {
      const st = this.stateOf(h)
      const r = st === 'active' ? 2 : st === 'pending' ? 1 : 0
      if (r >= rank) [best, rank] = [{ decision: h.name, decisionState: st }, r]
    }
    return best
  }

  /** R5 of web: replicas fails unless an active waiver holds it or it is fixed. */
  web() {
    return {
      ...WEB,
      findings: WEB.findings.map((f) => {
        const d = this.decisionOf(f.check)
        if (this.fixed.has(f.check)) return { ...f, ...d, result: 'pass' }
        return { ...f, ...d, result: f.result === 'fail' && d.decisionState === 'active' ? 'waived' : f.result }
      }),
      decisions: this.held.map((h) => this.row(h)),
    }
  }

  private written(name: string) {
    return json(202, { changeId: `CH-${name}-${this.queue.length}`, commit: `c0ffee${String(this.queue.length).padStart(34, '0')}`, noop: false, state: 'committed', repo: 'openova/fleet',
      targets: [{ apiVersion: 'compliance.openova.io/v1alpha1', kind: 'ComplianceDecision', namespace: '', name, path: `x/${name}.yaml`, op: 'upsert' }] })
  }

  private create(who: Session, b: { decision: string; organization: string; target: Spec['target']; reason: Spec['reason']; expiresAt?: string; dueAt?: string }): Response {
    if (b.decision === 'remediate') return this.createFix(who, b)
    const spec = this.model as typeof MODEL_SPEC
    if (!spec.waivers.reasonCodes.includes(b.reason.code)) return json(422, { error: 'reason-code-unknown', message: `the reason code is one of ${spec.waivers.reasonCodes.join(', ')}` })
    if ([...b.reason.text].length < 20) return json(400, { error: 'invalid-parameter', message: 'the reason has 20 to 2000 characters', parameter: 'reason.text' })
    if (Date.parse(b.expiresAt ?? '') - this.now() > spec.waivers.maxDays * 86_400_000) return json(422, { error: 'expiry-too-far', message: 'a waiver ends at most maxDays after its request', maxDays: spec.waivers.maxDays })
    const live = this.held.find((h) => ['pending', 'active'].includes(this.stateOf(h)) && h.spec.target.check === b.target.check && h.spec.target.namespace === b.target.namespace && h.spec.target.name === b.target.name)
    if (live) return json(409, { error: 'duplicate', message: `a ${this.stateOf(live)} waiver holds the same subjects`, existing: live.name })
    const name = `cd-${String(this.held.length + this.queue.length + 1).padStart(10, '0')}`
    const at = new Date(this.now()).toISOString()
    this.queue.push(() => {
      this.held.push({ name, cluster: 'c1', changeId: `CH-${name}`, spec: { decision: 'waive', organization: b.organization, target: b.target, reason: b.reason,
        requestedBy: { email: who.email, name: who.name }, requestedAt: at, expiresAt: b.expiresAt, approvals: [], revoked: null } })
    })
    return this.written(name)
  }

  /** R9 of a remediation request, its refusals in the order of the API. */
  private createFix(who: Session, b: { organization: string; target: Spec['target']; reason: Spec['reason']; expiresAt?: string; dueAt?: string }): Response {
    if (b.expiresAt !== undefined) return json(400, { error: 'invalid-parameter', message: 'a remediation request has dueAt, never expiresAt', parameter: 'expiresAt' })
    if (!approver(who) && !(who.orgScoped && who.tier === 'org-admin')) {
      return json(403, { error: 'not-requester', message: 'a fix is requested by a sovereign-admin of tier admin or owner, or by an Organization admin inside its own Organization' })
    }
    if (who.orgScoped && b.organization !== 'acme') return json(403, { error: 'forbidden-scope', message: 'an Organization user requests a decision inside its own Organization only' })
    if (b.reason.code !== 'remediation') return json(422, { error: 'reason-code-unknown', message: 'the reason code of a remediation request is remediation' })
    const n = [...b.reason.text].length
    if (n < 20 || n > 2000) return json(400, { error: 'invalid-parameter', message: 'the reason has 20 to 2000 characters', parameter: 'reason.text' })
    if (!b.dueAt) return json(400, { error: 'invalid-parameter', message: 'a remediation request needs dueAt, the day the fix is due', parameter: 'dueAt' })
    const now = new Date(Math.floor(this.now() / 1000) * 1000)
    if (Date.parse(b.dueAt) <= now.getTime()) {
      return json(400, { error: 'invalid-parameter', message: `dueAt is later than now (${now.toISOString().replace('.000Z', 'Z')} on the server's clock, UTC)`, parameter: 'dueAt' })
    }
    const result = this.web().findings.find((f) => f.check === b.target.check)?.result
    if (result !== 'fail' && result !== 'warn') {
      return json(422, { error: 'nothing-to-remediate', message: `no workload inside the target fails or warns on the check ${b.target.check} in c1` })
    }
    const live = this.held.find((h) => h.spec.decision === 'remediate' && ['open', 'overdue'].includes(this.stateOf(h)) && h.spec.target.check === b.target.check &&
      h.spec.target.namespace === b.target.namespace && h.spec.target.name === b.target.name)
    if (live) return json(409, { error: 'duplicate', message: `an ${this.stateOf(live)} remediation request holds the same subjects`, existing: live.name })
    const name = `cd-${String(this.held.length + this.queue.length + 1).padStart(10, '0')}`
    const at = now.toISOString()
    const dueAt = b.dueAt
    this.queue.push(() => {
      this.held.push({ name, cluster: 'c1', changeId: `CH-${name}`, spec: { decision: 'remediate', organization: b.organization, target: b.target, reason: b.reason,
        requestedBy: { email: who.email, name: who.name }, requestedAt: at, dueAt, approvals: [], revoked: null } })
    })
    return this.written(name)
  }

  private change(who: Session, name: string, what: string, b: { verdict?: string; note?: string }): Response {
    const h = this.held.find((x) => x.name === name)
    if (!h) return json(404, { error: 'decision-not-found', message: `no decision has the name ${name}` })
    const st = this.stateOf(h)
    const requester = same(h.spec.requestedBy.email, who.email)
    const by = { email: who.email, name: who.name }
    const at = new Date(this.now()).toISOString()
    if (h.spec.decision === 'remediate') {
      if (what === 'approvals') return json(409, { error: 'no-approval', message: 'a remediation request takes no verdict: it is resolved when its finding is measured gone, or by hand with a reason' })
      if (h.spec.revoked) return json(409, { error: 'already-final', message: 'the remediation request is resolved by hand already', state: 'resolved' })
      if (!approver(who) && !requester) return json(403, { error: 'not-resolver', message: 'a remediation request is resolved by hand by its requester or by a sovereign-admin of tier admin or owner' })
      if ([...(b.note ?? '').trim()].length < 20) return json(400, { error: 'invalid-parameter', message: 'the reason a remediation request is resolved by hand has 20 to 500 characters', parameter: 'note' })
      this.queue.push(() => void (h.spec.revoked = { by, at, note: b.note }))
      return this.written(name)
    }
    if (what === 'approvals') {
      if (!approver(who)) return json(403, { error: 'not-approver', message: 'a verdict is given by a sovereign-admin of tier admin or owner' })
      if (requester) return json(403, { error: 'self-approval', message: 'the requester of a waiver never gives its verdict' })
      if (st !== 'pending') return json(409, { error: 'not-pending', message: `the waiver is ${st}`, state: st })
      if (h.spec.approvals.some((a) => same(a.by.email, who.email))) return json(409, { error: 'already-decided', message: 'this person gave a verdict on the waiver already' })
      this.queue.push(() => void h.spec.approvals.push({ by, at, verdict: b.verdict ?? '', note: b.note }))
    } else {
      if (['revoked', 'rejected', 'expired'].includes(st)) return json(409, { error: 'already-final', message: `the waiver is ${st}`, state: st })
      if (!approver(who) && (!requester || st !== 'pending')) return json(403, { error: 'not-approver', message: 'the requester withdraws a pending waiver; an approver revokes one in any state' })
      this.queue.push(() => void (h.spec.revoked = { by, at, note: b.note }))
    }
    return this.written(name)
  }
}
