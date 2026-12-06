/**
 * decisions.test.ts — the rules of the decisions of the posture hub
 * (CMP-082) apart from the screens: what a session may do with a decision in
 * every combination, who gives verdicts by /whoami, the waivers block of a
 * model, the fields of a request and their boundaries, the sentences of a
 * refused write, and the decisions the filters of the bar keep; the rules
 * of a remediation request (CMP-085).
 */
import { describe, expect, it } from 'vitest'
import type { DecisionRow } from './api'
import { readState } from './state'
import {
  actionsFor,
  approverOf,
  dateLimits,
  DAY_MS,
  dueAtOf,
  expiringSoon,
  fieldOf,
  fixOf,
  fixSentence,
  fixText,
  fieldSentence,
  filtersNotApplied,
  keptDecisions,
  policyFor,
  policyOf,
  stateLabel,
  stateLine,
  typeLabel,
  validate,
  writeSentence,
  WriteError,
} from './decisions'

const ME = 'me@example.org'
const OTHER = 'other@example.org'

const row = (over: Partial<DecisionRow> = {}): DecisionRow => ({
  name: 'cd-1', decision: 'waive', state: 'pending', organization: 'acme', target: { check: 'replicas', namespace: 'acme', kind: 'Deployment', name: 'web' },
  reason: { code: 'fix-scheduled', text: 'A second replica ships next week.' }, requestedBy: { email: OTHER, name: 'Other' }, requestedAt: '2026-12-01T09:00:00Z',
  expiresAt: '2026-12-31T00:00:00Z', approvals: [], revoked: null, subjectsCovered: 1, changeId: 'CH1', cluster: 'c1', ...over,
})

describe('actionsFor — every combination of state, requester, approver and a verdict already given', () => {
  // The cells of each state, in the order (requester, approver, verdict given by me): nnn nny nyn nyy ynn yny yyn yyy.
  // A state the rules of routes R10 and R11 do not name (the empty and an unknown one) is refused in every cell.
  const TABLE: Record<string, string[]> = {
    pending: ['', '', 'approve reject revoke', 'revoke', 'withdraw', 'withdraw', 'withdraw', 'withdraw'],
    active: ['', '', 'revoke', 'revoke', '', '', 'revoke', 'revoke'],
    rejected: ['', '', '', '', '', '', '', ''],
    expired: ['', '', '', '', '', '', '', ''],
    revoked: ['', '', '', '', '', '', '', ''],
    '': ['', '', '', '', '', '', '', ''],
    resolved: ['', '', '', '', '', '', '', ''],
    // A remediation request (CMP-085): its requester or an approver resolves it by hand while it is open or overdue.
    open: ['', '', 'resolve', 'resolve', 'resolve', 'resolve', 'resolve', 'resolve'],
    overdue: ['', '', 'resolve', 'resolve', 'resolve', 'resolve', 'resolve', 'resolve'],
  }
  const cells = Object.entries(TABLE).flatMap(([state, want]) =>
    [0, 1, 2, 3, 4, 5, 6, 7].map((i) => ({ state, requester: i >= 4, approver: (i & 2) !== 0, decided: (i & 1) !== 0, want: want[i] })),
  )
  it.each(cells)('$state requester=$requester approver=$approver decided=$decided: [$want]', ({ state, requester, approver, decided, want }) => {
    const d = row({ state, requestedBy: { email: requester ? 'Me@Example.org' : OTHER, name: 'x' }, approvals: decided ? [{ by: { email: ME.toUpperCase(), name: 'Me' }, at: 'x', verdict: 'approve' }] : [] })
    expect(actionsFor(d, { email: ME, approver }).join(' ')).toBe(want)
  })
})

describe('approverOf — the rule of the decision routes, read from /whoami', () => {
  it.each([
    [{ tier: 'admin' }, true],
    [{ tier: 'Owner ' }, true],
    [{ tier: 'operator' }, false],
    [{ tier: '' }, false],
    [{ tier: 'viewer', realm_access: { roles: ['catalyst-admin'] } }, true],
    [{ realm_access: { roles: ['catalyst-owner'] } }, true],
    [{ realm_access: { roles: ['catalyst-operator', 'catalyst-viewer'] } }, false],
    [{ tier: 'admin', orgScoped: true }, false],
    [{ orgScoped: true, realm_access: { roles: ['catalyst-owner'] } }, false],
  ])('%j gives verdicts: %s', (w, want) => expect(approverOf(w)).toBe(want))
})

describe('the waivers block of a model', () => {
  it('reads the block and the waivable flag of each check, a check that does not say is waivable', () => {
    const p = policyOf('c1', { waivers: { requiredApprovals: 2, maxDays: 30, reasonCodes: ['a', 'b'] }, checks: [{ id: 'x' }, { id: 'y', waivable: false }, { id: 'z', waivable: true }] })
    expect(p).toEqual({ cluster: 'c1', configured: true, requiredApprovals: 2, maxDays: 30, reasonCodes: ['a', 'b'], waivable: { x: true, y: false, z: true } })
  })
  it.each([[undefined], [{ requiredApprovals: 0, maxDays: 30, reasonCodes: ['a'] }], [{ requiredApprovals: 1, maxDays: 0, reasonCodes: ['a'] }]])('a model without a usable block %j is not configured and offers no code', (waivers) => {
    const p = policyOf('c1', { waivers, checks: [] })
    expect([p.configured, p.reasonCodes, p.maxDays]).toEqual([false, [], 0])
  })
  it('the policy of a region is known, not known with its reason, or still read', () => {
    const data = { requestCluster: 'c1', byCluster: { c1: policyOf('c1', { waivers: { requiredApprovals: 1, maxDays: 9, reasonCodes: ['a'] } }), c3: policyOf('c3', {}) } }
    expect(policyFor({ data, error: null })?.policy?.maxDays).toBe(9)
    expect(policyFor({ data, error: null }, 'c2')).toEqual({ policy: null, reason: 'the compliance model of region c2 is not in the cache of catalyst-api.' })
    expect(policyFor({ data, error: null }, 'c3')).toEqual({ policy: null, reason: 'the compliance model of region c3 has no waivers block, so no waiver is requested or given.' })
    expect(policyFor({ data: { requestCluster: '', byCluster: {} }, error: null })).toEqual({ policy: null, reason: 'catalyst-api names no region of its own.' })
    expect(policyFor({ error: new Error('HTTP 500') })?.reason).toBe('the compliance model is not read: The route answered HTTP 500.')
    expect(policyFor({ error: null })).toBeUndefined()
  })
})

describe('the fields of a request and their boundaries', () => {
  const now = Date.parse('2026-12-05T10:00:00Z')
  const lim = dateLimits(now, 90)
  const codes = ['fix-scheduled', 'accepted-risk']
  const ok = { code: 'fix-scheduled', text: 'x'.repeat(20), expiry: '2026-12-06' }
  it('the days run from the next day to the day maxDays later, both in UTC', () => {
    expect(lim).toEqual({ min: '2026-12-06', max: '2027-03-05' })
    expect(dateLimits(Date.parse('2026-12-05T23:59:59Z'), 1)).toEqual({ min: '2026-12-06', max: '2026-12-06' })
  })
  it.each([
    [ok, {}],
    [{ ...ok, code: '' }, { code: 'Choose a reason code.' }],
    [{ ...ok, code: 'because' }, { code: 'The reason code because is not one of the model: fix-scheduled, accepted-risk.' }],
    [{ ...ok, text: ` ${'x'.repeat(19)}  ` }, { text: 'The reason has 20 characters or more; it has 19.' }],
    [{ ...ok, text: 'é'.repeat(20) }, {}],
    [{ ...ok, text: 'x'.repeat(2000) }, {}],
    [{ ...ok, text: 'x'.repeat(2001) }, { text: 'The reason has at most 2000 characters; it has 2001.' }],
    [{ ...ok, expiry: '' }, { expiry: 'Choose the day the waiver ends, from 2026-12-06 to 2027-03-05.' }],
    [{ ...ok, expiry: '2026-12-05' }, { expiry: 'The waiver ends from 2026-12-06 to 2027-03-05; 2026-12-05 is outside.' }],
    [{ ...ok, expiry: '2027-03-05' }, {}],
    [{ ...ok, expiry: '2027-03-06' }, { expiry: 'The waiver ends from 2026-12-06 to 2027-03-05; 2027-03-06 is outside.' }],
    [{ code: '', text: '', expiry: '' }, { code: 'Choose a reason code.', text: 'The reason has 20 characters or more; it has 0.', expiry: 'Choose the day the waiver ends, from 2026-12-06 to 2027-03-05.' }],
  ])('%j: %j', (d, want) => expect(validate(d, codes, lim)).toEqual(want))
})

describe('the sentences of a refused write: each says nothing changed, and keeps what was typed where it can be sent again', () => {
  it.each([
    [new WriteError(0, 'network', 'Failed to fetch'), 'The write did not reach catalyst-api (Failed to fetch). Nothing was changed. What you typed is kept.'],
    [new WriteError(401, 'unauthorized', 'a session with an e-mail address is required'), 'Your session has expired: sign in again, then send once more. Nothing was changed. What you typed is kept.'],
    [new WriteError(403, 'self-approval', 'x'), 'You asked for this waiver: a second person gives its verdict. Nothing was changed.'],
    [new WriteError(409, 'not-pending', 'the waiver is rejected', '', { state: 'rejected' }), 'Someone else decided this waiver in the meantime: it is now rejected. Nothing was changed. What you typed is kept.'],
    [new WriteError(409, 'already-final', 'the waiver is revoked', '', { state: 'revoked' }), 'The waiver ended in the meantime: it is now revoked. Nothing was changed. What you typed is kept.'],
    [new WriteError(409, 'already-decided', 'x'), 'You gave your verdict on this waiver already. Nothing was changed.'],
    [new WriteError(409, 'conflict', 'x'), 'The waiver changed while this was written: read it again and send once more. Nothing was changed. What you typed is kept.'],
    [new WriteError(404, 'decision-not-found', 'x'), 'The waiver no longer exists. Nothing was changed.'],
    [new WriteError(409, 'duplicate', 'a pending waiver holds the same subjects', '', { existing: 'cd-9' }), 'A pending waiver holds the same subjects: cd-9. Nothing was sent. What you typed is kept.'],
    [new WriteError(503, 'git-unavailable', 'the commit library is not configured'), 'catalyst-api refused the write: HTTP 503 git-unavailable, the commit library is not configured. Nothing was changed. What you typed is kept.'],
    [new WriteError(500, '', ''), 'catalyst-api refused the write: HTTP 500. Nothing was changed. What you typed is kept.'],
  ])('%s', (e, want) => expect(writeSentence(e)).toBe(want))

  it.each([
    [new WriteError(422, 'reason-code-unknown', 'the reason code is one of a, b'), 'code', 'catalyst-api refused it: the reason code is one of a, b.'],
    [new WriteError(422, 'expiry-too-far', 'x', '', { maxDays: 90 }), 'expiry', 'A waiver ends at most 90 days after its request.'],
    [new WriteError(400, 'invalid-parameter', 'the reason has 20 to 2000 characters', 'reason.text'), 'text', 'catalyst-api refused it: the reason has 20 to 2000 characters.'],
    [new WriteError(400, 'invalid-parameter', 'expiresAt is later than now', 'expiresAt'), 'expiry', 'catalyst-api refused it: expiresAt is later than now.'],
  ])('a refusal of route R9 that names a field goes to it: %s', (e, field, sentence) => {
    expect(fieldOf(e)).toBe(field)
    expect(fieldSentence(e)).toBe(sentence)
  })
  it.each([[new WriteError(400, 'invalid-parameter', 'x', 'target.name')], [new WriteError(403, 'forbidden-scope', 'x')], [new Error('x')]])('a refusal of no field is a sentence of the request: %s', (e) => expect(fieldOf(e)).toBe(''))
})

describe('the decisions the filters keep, each for its scope and the region its state was read from', () => {
  const rows = [
    row({ name: 'a', cluster: 'c1' }),
    row({ name: 'b', cluster: 'c2', organization: 'beta', target: { check: 'probes', namespace: 'beta', kind: 'Deployment', name: 'api' } }),
    row({ name: 'c', cluster: 'c1', target: { check: 'replicas', namespace: 'acme' } }),
    row({ name: 'd', cluster: 'c1', organization: '', target: { check: 'replicas', namespace: '' } }),
    row({ name: 'e', cluster: 'c1', target: { check: 'replicas', namespace: 'acme', kind: 'StatefulSet', name: 'db' } }),
  ]
  it.each([
    ['', ['a', 'b', 'c', 'd', 'e'], 0],
    ['org=acme', ['a', 'c', 'e'], 0],
    ['region=c1&ns=acme', ['a', 'c', 'e'], 0],
    ['kind=deployment', ['a', 'b'], 0],
    ['q=API', ['b'], 0],
    ['q=probes', ['b'], 0],
    ['region=c2', ['b'], 4],
    ['region=c3', [], 5],
    ['org=beta&region=c1', [], 1],
    ['wl=c1/acme/Deployment/web', ['a', 'c', 'd'], 0],
    ['wl=c2/beta/Deployment/api', ['b'], 1],
    ['wl=c1/_/Node/n1', ['d'], 0],
  ])('%s keeps %j, leaves %i out for another region', (q, names, other) => {
    const k = keptDecisions(rows, readState(q))
    expect([k.rows.map((d) => d.name), k.otherRegion]).toEqual([names, other])
  })
  it('names the filters of the bar a decision does not answer', () => {
    expect(filtersNotApplied(readState('env=acme-prod&app=web&result=fail&owner=organization&org=acme'))).toEqual(['Environment', 'Application', 'Result', 'Owner side'])
    expect(filtersNotApplied(readState('org=acme&region=c1&ns=acme&kind=Deployment&q=x'))).toEqual([])
  })
})

describe('the state written and the waivers that end soon', () => {
  it('a request revoked by its own requester was withdrawn; by another, revoked', () => {
    const by = (email: string) => ({ by: { email, name: 'x' }, at: 'x' })
    expect(stateLabel(row({ state: 'revoked', revoked: by(OTHER.toUpperCase()) }))).toBe('withdrawn')
    expect(stateLabel(row({ state: 'revoked', revoked: by(ME) }))).toBe('revoked')
    expect(stateLabel(row({ state: 'active' }))).toBe('active')
    expect(stateLabel(row({ state: '' }))).toBe('not known')
  })
  it('an active waiver ends within 14 days, the 14th day included; a pending one or a later end does not', () => {
    const now = Date.parse('2026-12-01T00:00:00Z')
    const at = (ms: number) => new Date(now + ms).toISOString()
    expect(expiringSoon(row({ state: 'active', expiresAt: at(14 * DAY_MS) }), now)).toBe(true)
    expect(expiringSoon(row({ state: 'active', expiresAt: at(14 * DAY_MS + 1000) }), now)).toBe(false)
    expect(expiringSoon(row({ state: 'pending', expiresAt: at(DAY_MS) }), now)).toBe(false)
    expect(expiringSoon(row({ state: 'active', expiresAt: null }), now)).toBe(false)
  })
})

describe('a remediation request (CMP-085): the sentence of a refusal, the state line, the fix cell', () => {
  const fix = (over: Partial<DecisionRow> = {}) => row({ decision: 'remediate', state: 'open', expiresAt: null, dueAt: '2026-12-19T23:59:59Z', ...over })
  it("a refusal is the server's own sentence; a write that did not arrive or a session that expired is said as for a waiver", () => {
    const due = "dueAt is later than now (2026-12-20T00:00:00Z on the server's clock, UTC)"
    expect(fixSentence(new WriteError(400, 'invalid-parameter', due, 'dueAt'))).toBe(`catalyst-api refused it: ${due}. Nothing was changed. What you typed is kept.`)
    expect(fixSentence(new WriteError(0, 'network', 'Failed to fetch'))).toBe(writeSentence(new WriteError(0, 'network', 'Failed to fetch')))
    expect(fixSentence(new WriteError(401, 'unauthorized', 'a session is required'))).toBe('Your session has expired: sign in again, then send once more. Nothing was changed. What you typed is kept.')
    expect(fixSentence(new WriteError(503, 'git-unavailable', ''))).toBe('catalyst-api refused the write: HTTP 503 git-unavailable. Nothing was changed. What you typed is kept.')
  })
  it('the state line says how the state was reached and by which clock', () => {
    expect(stateLine(row())).toBe('pending, read from region c1')
    expect(stateLine(fix())).toBe('open, read from region c1')
    expect(stateLine(fix({ state: 'overdue' }))).toBe('overdue since 2026-12-19T23:59:59Z by the clock of catalyst-api, read from region c1')
    expect(stateLine(fix({ state: 'resolved' }))).toBe('resolved: the finding is measured gone in region c1; the request opens again if it returns')
    expect(stateLine(fix({ state: 'resolved', revoked: { by: { email: ME, name: 'Me' }, at: 'x', note: 'n' } }))).toBe('resolved by hand, read from region c1')
    expect([typeLabel(row()), typeLabel(fix()), typeLabel(row({ decision: 'other' }))]).toEqual(['Waiver', 'Remediation request', 'other'])
  })
  it('the fix cell names the open or overdue request of the check, else offers a request on a failing or warning row only', () => {
    const held = [fix({ name: 'cd-r', state: 'resolved' }), row({ name: 'cd-w' }), fix({ name: 'cd-o', target: { check: 'probes', namespace: 'acme' } }), fix({ name: 'cd-v', state: 'overdue' })]
    expect(fixOf(held, 'replicas')?.name).toBe('cd-v')
    expect(fixOf(held, 'probes')?.name).toBe('cd-o')
    expect(fixOf(held.slice(0, 2), 'replicas')).toBeUndefined()
    expect(['fail', 'warn', 'pass', 'not-measured', 'waived'].map((result) => fixText({ check: 'hpa', result }, undefined))).toEqual(['request fix', 'request fix', null, null, null])
    expect(fixText({ check: 'replicas', result: 'pass' }, fixOf(held, 'replicas'))).toBe('fix overdue, due 2026-12-19')
    expect(dueAtOf('2026-12-19')).toBe('2026-12-19T23:59:59Z')
  })
})
