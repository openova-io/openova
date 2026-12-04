/**
 * state.test.ts — the address of the posture hub (CMP-052): what readState
 * reads, what writeState writes, the scope the filters select and what a
 * choice of a scope filter leaves behind, and the rows the tile filters and
 * the scope filters keep.
 */
import { describe, expect, it } from 'vitest'
import { chooseScope, keptRows, patch, readState, scopeOf, toggleTile, writeState } from './state'
import type { SubjectRow } from './api'

describe('posture state — the address', () => {
  it('reads every key of the hub from a query string and from the router object; another key is dropped', () => {
    const s = readState('?tile=mandatory&wl=c1/acme/Deployment/web&q=+web+&other=x')
    expect([s.tile, s.wl, s.q, s.org]).toEqual(['mandatory', 'c1/acme/Deployment/web', 'web', ''])
    expect('other' in s).toBe(false)
    // The router parses "42" and "true" as a number and a boolean: they read as their text.
    const o = readState({ q: 42, org: 'acme', open: true, page: { not: 'text' } })
    expect([o.q, o.org, o.open, o.page]).toEqual(['42', 'acme', 'true', ''])
  })

  it('writes only the keys that are set, in one order, so that reading it back gives the same state', () => {
    const s = { ...readState(''), wl: 'c1/acme/Deployment/web', tile: 'mandatory', org: 'acme', cols: 'score,name' }
    const w = writeState(s)
    expect(Object.keys(w)).toEqual(['org', 'tile', 'wl', 'cols'])
    expect(readState(new URLSearchParams(w))).toEqual(s)
  })

  it('a change of a filter returns to the first page; a change of the drawer, the columns, the grouping or the list variant keeps it', () => {
    const s = { ...readState(''), page: 'abc' }
    expect(patch(s, { org: 'acme' }).page).toBe('')
    expect(patch(s, { sort: '-score' }).page).toBe('')
    expect(patch(s, { open: 'probes', cols: 'score', group: 'region', view: 'map' }).page).toBe('abc')
    expect(patch(s, { page: 'next' }).page).toBe('next')
  })

  it('a tile sets its filter on the first click and clears it on the second', () => {
    const s = readState('')
    expect(toggleTile(s, 'mandatory')).toEqual({ tile: 'mandatory' })
    expect(toggleTile({ ...s, tile: 'mandatory' }, 'mandatory')).toEqual({ tile: '' })
  })
})

describe('posture state — the scope the routes read', () => {
  const s = readState('')
  it('the narrowest filter wins, an Application before a namespace; a choice of a scope filter leaves behind those the reads would not honour beside it', () => {
    expect(scopeOf(s, 'c1')).toEqual({ scope: 'sovereign', id: '' })
    expect(scopeOf({ ...s, org: 'acme' }, 'c1')).toEqual({ scope: 'organization', id: 'acme' })
    expect(scopeOf({ ...s, org: 'acme', env: 'acme-prod' }, 'c1')).toEqual({ scope: 'environment', id: 'acme-prod' })
    expect(scopeOf({ ...s, org: 'acme', app: 'web' }, 'c1')).toEqual({ scope: 'application', id: 'acme/web' })
    expect(scopeOf({ ...s, org: 'acme', ns: 'acme' }, 'c1')).toEqual({ scope: 'namespace', id: 'c1/acme' })
    expect(scopeOf({ ...s, org: 'acme', app: 'web', region: 'c1', ns: 'kube-system' }, 'c1')).toEqual({ scope: 'application', id: 'acme/web' })
    expect(scopeOf({ ...s, org: 'acme', ns: 'acme', wl: 'c1/acme/Deployment/web' }, 'c1')).toEqual({ scope: 'workload', id: 'c1/acme/Deployment/web' })
    // An Application, then a namespace: the namespace is the scope and the bar keeps no Application or Organization beside it.
    const app = patch(s, chooseScope('app', 'acme/web'))
    expect([app.org, app.app, scopeOf(app, 'c1')]).toEqual(['acme', 'web', { scope: 'application', id: 'acme/web' }])
    const ns = patch(app, chooseScope('ns', 'c1/kube-system'))
    expect([ns.org, ns.env, ns.app, ns.region, ns.ns]).toEqual(['', '', '', 'c1', 'kube-system'])
    expect(scopeOf(ns, '')).toEqual({ scope: 'namespace', id: 'c1/kube-system' })
    // An Application chosen in a namespace (a row of the Applications view) leaves the namespace and keeps the region.
    const back = patch(ns, chooseScope('app', 'acme/web'))
    expect([back.org, back.app, back.region, back.ns, scopeOf(back, '')]).toEqual(['acme', 'web', 'c1', '', { scope: 'application', id: 'acme/web' }])
    // An Organization leaves every narrower scope filter, an Environment the Application and the namespace; clearing the Organization clears its Application.
    expect(chooseScope('org', 'beta')).toEqual({ org: 'beta', env: '', app: '', ns: '' })
    expect(chooseScope('env', 'acme-prod')).toEqual({ env: 'acme-prod', app: '', ns: '' })
    expect(chooseScope('org', '')).toEqual({ org: '', app: '' })
    expect([chooseScope('env', ''), chooseScope('app', ''), chooseScope('ns', '')]).toEqual([{ env: '' }, { app: '' }, { ns: '' }])
  })

  it('a namespace is named in the region of the bar, else in the cluster given; with neither it is not known yet', () => {
    expect(scopeOf({ ...s, ns: 'acme', region: 'c2' }, 'c1')).toEqual({ scope: 'namespace', id: 'c2/acme' })
    expect(scopeOf({ ...s, ns: 'acme' }, '')).toBeNull()
  })
})

const row = (name: string, kind: string, mandatoryFailing: number, criticalOverdue: number): SubjectRow => ({
  subject: { cluster: 'c1', namespace: 'acme', kind, name },
  organization: 'acme',
  environment: '',
  application: name,
  exposure: 'other',
  score: 50,
  level: 'L2',
  capped: false,
  counts: { pass: 1, fail: 1, warn: 0, na: 0, waived: 0, exempt: 0, notMeasured: 0 },
  mandatoryFailing,
  vulnerabilities: { critical: criticalOverdue, high: 0, criticalOverdue, fixable: 0, scanned: true },
})

describe('posture state — the rows the tiles and the bar keep', () => {
  const rows = [row('web', 'Deployment', 1, 0), row('db', 'StatefulSet', 0, 2), row('web-worker', 'Deployment', 0, 0)]
  const names = (s: Partial<ReturnType<typeof readState>>) => keptRows(rows, { ...readState(''), ...s }).map((r) => r.subject.name)
  it('keeps the rows of the tile filter, the kind, the free text and each scope filter of the bar', () => {
    expect(names({})).toEqual(['web', 'db', 'web-worker'])
    expect(names({ tile: 'mandatory' })).toEqual(['web'])
    expect(names({ tile: 'critical-overdue' })).toEqual(['db'])
    expect(names({ kind: 'deployment' })).toEqual(['web', 'web-worker'])
    expect(names({ q: 'WORK' })).toEqual(['web-worker'])
    expect(names({ org: 'acme', app: 'db' })).toEqual(['db'])
    expect(names({ org: 'other' })).toEqual([])
    expect(names({ env: 'acme-prod' })).toEqual([])
    expect(names({ ns: 'acme' })).toEqual(['web', 'db', 'web-worker'])
    // An address written by hand with an Application and a namespace it is not in lists nothing, never the rows of one of them.
    expect(names({ org: 'acme', app: 'web', region: 'c1', ns: 'kube-system' })).toEqual([])
  })
})
