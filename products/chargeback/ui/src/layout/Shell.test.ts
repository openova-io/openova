import { createElement } from 'react'
import { renderToString } from 'react-dom/server'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { describe, expect, it, vi } from 'vitest'
import type { Me, Module } from '../api/types'
import { MODULE_PAGES, Shell, navFor } from './Shell'

// The session the rendered shell reads (BSS-150).
let session: { me: Me | null; loading: boolean; error?: string | null } = { me: null, loading: false }
vi.mock('../auth/session', () => ({
  useSession: () => ({ ...session, refresh: async () => null, logout: async () => {} }),
}))

const ALL: Module[] = ['partners', 'capacity', 'contracts', 'finance', 'einvoice', 'external-billing']

const A = '11111111-1111-1111-1111-111111111111'
const P = '99999999-9999-9999-9999-999999999999'

function labels(me: Me): Record<string, string[]> {
  const out: Record<string, string[]> = {}
  for (const [title, items] of navFor(me)) out[title] = items.map(([, label]) => label)
  return out
}

// The sidebar follows the permissions (DESIGN.md §10.9): the Sovereign lens
// for any Sovereign binding, Access only with settings.manage; the customer
// lens never shows the Sovereign's Bill / Configure pages, and Users only to
// an owner.
describe('Shell navigation per role', () => {
  it('sovereign-admin sees everything, Access included', () => {
    const me: Me = { email: 'ops@nc.example', role: 'operator', permissions: { sovereign: ['metering.read', 'settings.manage', 'billing.collect'] }, roles: [{ role: 'sovereign-admin', scope_kind: 'sovereign' }] }
    const nav = labels(me)
    expect(nav.Analyse).toContain('Overview')
    expect(nav.Bill).toContain('Collections')
    expect(nav.Configure).toContain('Access')
    expect(nav.Configure).toContain('Customers')
  })

  it('finance-viewer sees the Sovereign pages but not Access', () => {
    const me: Me = { email: 'fin@nc.example', role: 'finance-viewer', permissions: { sovereign: ['metering.read', 'audit.read'] }, roles: [{ role: 'finance-viewer', scope_kind: 'sovereign', source: 'group:finance' }], modules: ['finance', 'external-billing'] }
    const nav = labels(me)
    expect(nav.Analyse).toContain('Cost explorer')
    expect(nav.Bill).toContain('Statements')
    expect(nav.Configure).toContain('Price books')
    expect(nav.Configure).not.toContain('Access')
    // The finance handover (DESIGN.md §18) with the outbox the documents
    // leave by (§8.10, #6946) — audit.read opens the group.
    expect(nav.Finance).toEqual(['Journal', 'Reconciliation', 'Period close', 'Account mapping', 'Outbox'])
  })

  // Plan → Capacity (DESIGN.md §11) is a Sovereign page readable by every
  // Sovereign principal — the viewer reads, the admin edits inside — and
  // never part of the customer lens.
  it('Plan → Capacity is on the Sovereign lens for every Sovereign role, between Analyse and Bill', () => {
    const admin: Me = { email: 'ops@nc.example', role: 'operator', permissions: { sovereign: ['metering.read', 'capacity.manage'] }, roles: [{ role: 'sovereign-admin', scope_kind: 'sovereign' }], modules: ['capacity'] }
    const fin: Me = { email: 'fin@nc.example', role: 'finance-viewer', permissions: { sovereign: ['metering.read'] }, roles: [{ role: 'finance-viewer', scope_kind: 'sovereign' }], modules: ['capacity'] }
    for (const me of [admin, fin]) {
      expect(labels(me).Plan).toEqual(['Capacity'])
      expect(navFor(me).map(([title]) => title)).toEqual(['Analyse', 'Plan', 'Bill', 'Configure'])
    }
    const owner: Me = { email: 'owner@acme.example', role: 'customer-admin', customer_id: A, permissions: { [`customer:${A}`]: ['metering.read', 'customer.self.manage'] }, roles: [{ role: 'customer-owner', scope_kind: 'customer', customer_id: A }] }
    expect(labels(owner).Plan).toBeUndefined()
    for (const group of Object.values(labels(owner))) expect(group).not.toContain('Capacity')
  })

  it('customer-owner sees its own pages, Users and Account included, and none of the operator pages', () => {
    const me: Me = { email: 'owner@acme.example', role: 'customer-admin', customer_id: A, permissions: { [`customer:${A}`]: ['metering.read', 'account.topup', 'customer.self.manage'] }, roles: [{ role: 'customer-owner', scope_kind: 'customer', customer_id: A }], scopes: [`customer:${A}`] }
    const nav = labels(me)
    expect(nav.Analyse).toEqual(['Overview', 'Cost explorer', 'Resources', 'Cost centres'])
    expect(nav.Bill).toEqual(['Statements', 'Account', 'Payment methods', 'Budgets', 'Reports'])
    // DESIGN.md §21 — the account's own Notifications tab: which messages
    // it receives, and what happened to each one.
    expect(nav.Configure).toEqual(['Cost sources', 'Discounts', 'Users', 'Notifications'])
    for (const group of Object.values(nav)) {
      expect(group).not.toContain('Collections')
      expect(group).not.toContain('Customers')
      expect(group).not.toContain('Price books')
      expect(group).not.toContain('Access')
    }
  })

  it('customer-viewer has no Users page', () => {
    const me: Me = { email: 'v@acme.example', role: 'customer-viewer', customer_id: A, permissions: { [`customer:${A}`]: ['metering.read'] }, roles: [{ role: 'customer-viewer', scope_kind: 'customer', customer_id: A }], scopes: [`customer:${A}`] }
    const nav = labels(me)
    // A viewer reads its Notifications tab and is offered no switch on it.
    expect(nav.Configure).toEqual(['Cost sources', 'Discounts', 'Notifications'])
    expect(nav.Bill).toContain('Account')
  })

  // The partner lens (DESIGN.md §13.5): its customers AND their cost
  // analysis, its statements, its account, its margin and its users — and
  // none of the Sovereign's pages, nor a customer's.
  it('partner-owner sees its own pages only', () => {
    const me: Me = {
      email: 'ap@resell.example',
      role: 'partner-owner',
      permissions: { [`partner:${P}`]: ['metering.read', 'account.topup', 'partner.self.manage'] },
      roles: [{ role: 'partner-owner', scope_kind: 'partner', partner_id: P, partner_name: 'Resell Co', customer_ids: [A] }],
      scopes: [`partner:${P}`],
      modules: ['partners'],
    }
    const nav = labels(me)
    // The founder's reason for resellers: "so the resellers could see the
    // cost analysis of their customers" — the operator's Analyse group, over
    // the partner's own customers.
    expect(nav.Analyse).toEqual(['My customers', 'Cost explorer', 'Resources', 'Anomalies', 'Recommendations'])
    expect(nav.Bill).toEqual(['Statements', 'Account', 'Margin'])
    expect(nav.Configure).toEqual(['Retail prices', 'Users'])
    for (const group of Object.values(nav)) {
      expect(group).not.toContain('Partners')
      expect(group).not.toContain('Price books')
      expect(group).not.toContain('Customers')
      expect(group).not.toContain('Collections')
      expect(group).not.toContain('Access')
    }
  })

  it('partner-viewer reads and gets neither the retail rule nor the users', () => {
    const me: Me = {
      email: 'v@resell.example',
      role: 'partner-viewer',
      permissions: { [`partner:${P}`]: ['metering.read'] },
      roles: [{ role: 'partner-viewer', scope_kind: 'partner', partner_id: P, customer_ids: [A] }],
      scopes: [`partner:${P}`],
      modules: ['partners'],
    }
    const nav = labels(me)
    // A viewer reads the same analysis; only the Configure group is gone.
    expect(nav.Analyse).toEqual(['My customers', 'Cost explorer', 'Resources', 'Anomalies', 'Recommendations'])
    expect(nav.Bill).toEqual(['Statements', 'Account', 'Margin'])
    expect(nav.Configure).toBeUndefined()
  })

  it('a sovereign-admin keeps Partners under Configure', () => {
    const me: Me = { email: 'ops@nc.example', role: 'operator', permissions: { sovereign: ['metering.read', 'partners.manage', 'settings.manage'] }, roles: [{ role: 'sovereign-admin', scope_kind: 'sovereign' }], modules: ['partners'] }
    expect(labels(me).Configure).toContain('Partners')
  })

  it('a pre-binding /me document still lands on the right lens', () => {
    expect(labels({ email: 'ops@nc.example', role: 'operator' }).Configure).toContain('Access')
    expect(labels({ email: 'adm@acme.example', role: 'customer-admin', customer_id: A }).Configure).toContain('Users')
    expect(labels({ email: 'v@acme.example', role: 'customer-viewer', customer_id: A }).Configure).not.toContain('Users')
  })
})

// BSS-150: the menu is built from the modules GET /api/v1/me lists. An entry
// of a module shows while the module is on and never otherwise; nothing else
// in the menu moves; every module page named in MODULE_PAGES is an entry.
describe('Shell navigation follows the provider modules', () => {
  const admin = (modules?: Module[]): Me => ({
    email: 'ops@nc.example',
    role: 'operator',
    permissions: { sovereign: ['metering.read', 'audit.read', 'settings.manage', 'customers.manage'] },
    roles: [{ role: 'sovereign-admin', scope_kind: 'sovereign' }],
    ...(modules ? { modules } : {}),
  })
  const owner = (modules?: Module[]): Me => ({
    email: 'ap@resell.example',
    role: 'partner-owner',
    permissions: { [`partner:${P}`]: ['metering.read', 'partner.self.manage'] },
    roles: [{ role: 'partner-owner', scope_kind: 'partner', partner_id: P, customer_ids: [A] }],
    scopes: [`partner:${P}`],
    ...(modules ? { modules } : {}),
  })
  const entries: Record<Module, string[]> = {
    partners: ['Partners'],
    capacity: ['Capacity'],
    contracts: ['Contracts'],
    finance: ['Journal', 'Reconciliation', 'Period close', 'Account mapping'],
    einvoice: [],
    'external-billing': ['Outbox'],
  }
  const flat = (me: Me) => Object.values(labels(me)).flat()

  it('shows the entries of a module that is on, and of no module that is off', () => {
    for (const m of ALL) {
      const on = flat(admin([m]))
      const off = flat(admin(ALL.filter((x) => x !== m)))
      for (const e of entries[m]) {
        expect(on, `${m} on`).toContain(e)
        expect(off, `${m} off`).not.toContain(e)
      }
    }
    expect(flat(owner(['partners']))).toEqual(['My customers', 'Cost explorer', 'Resources', 'Anomalies', 'Recommendations', 'Statements', 'Account', 'Margin', 'Retail prices', 'Users'])
    expect(flat(owner([]))).toEqual(['Cost explorer', 'Resources', 'Anomalies', 'Recommendations', 'Statements'])
  })

  it('keeps every other entry whatever the modules are, and shows no module entry when the engine listed none', () => {
    const always = flat(admin([]))
    expect(always).toEqual(['Overview', 'Cost explorer', 'Resources', 'Anomalies', 'Recommendations', 'Statements', 'Collections', 'Budgets', 'Reports', 'Customers', 'Leads', 'Price books', 'Discounts', 'Allocation', 'Billing', 'Tax', 'Notifications', 'Access'])
    expect(flat(admin(undefined))).toEqual(always)
    expect(flat(admin(ALL)).filter((e) => !always.includes(e))).toEqual(['Capacity', 'Journal', 'Reconciliation', 'Period close', 'Account mapping', 'Outbox', 'Partners', 'Contracts'])
  })

  it('names in MODULE_PAGES only pages that are menu entries', () => {
    const tos = new Set([...navFor(admin(ALL)), ...navFor(owner(ALL))].flatMap(([, items]) => items.map(([to]) => to)))
    for (const page of Object.keys(MODULE_PAGES)) expect(tos.has(page), page).toBe(true)
  })
})

function renderAt(path: string): string {
  const page = createElement('p', null, 'THE PAGE ITSELF')
  return renderToString(
    createElement(
      MemoryRouter,
      { initialEntries: [path] },
      createElement(Routes, null, createElement(Route, { element: createElement(Shell) }, createElement(Route, { path: '/capacity', element: page }), createElement(Route, { path: '/customers', element: page }))),
    ),
  ).replace(/<!-- -->/g, '')
}

// The rendered shell, as TEXT: a module on, a module off, the engine listing
// no module, a malformed setting, and the read of /api/v1/me failing.
describe('Shell renders what /api/v1/me says', () => {
  const sovereign: Me = { email: 'ops@nc.example', role: 'operator', permissions: { sovereign: ['metering.read', 'capacity.manage'] }, roles: [{ role: 'sovereign-admin', scope_kind: 'sovereign' }] }
  const refusal = 'The Capacity module is off because it is switched off in the module setting. A sovereign-admin turns it on under Billing settings.'

  it('a module that is on: its entry is in the menu and its page renders', () => {
    session = { me: { ...sovereign, modules: ['capacity'], module_refusals: {} }, loading: false }
    const html = renderAt('/capacity')
    expect(html).toContain('href="/capacity"')
    expect(html).toMatch(/<\/span>Capacity<\/a>/)
    expect(html).toContain('THE PAGE ITSELF')
    expect(html).not.toContain(refusal)
  })

  it('a module that is off: no entry, and its page opened by address shows the refusal', () => {
    session = { me: { ...sovereign, modules: [], module_refusals: { capacity: refusal } }, loading: false }
    const html = renderAt('/capacity')
    expect(html).not.toContain('href="/capacity"')
    expect(html).toContain(refusal)
    expect(html).not.toContain('THE PAGE ITSELF')
    expect(html).toContain('href="/customers"')
    expect(renderAt('/customers')).toContain('THE PAGE ITSELF')
  })

  it('the engine listed no module: the menu says the modules could not be read, and keeps the rest', () => {
    session = { me: { ...sovereign }, loading: false }
    const html = renderAt('/capacity')
    expect(html).toContain('The provider modules could not be read, so none of their pages is shown. Reload the page to try again.')
    expect(html).not.toContain('href="/capacity"')
    expect(html).not.toContain('THE PAGE ITSELF')
    expect(html).toContain('href="/customers"')
  })

  it('a malformed setting: the menu shows its sentence', () => {
    const malformed = 'The module setting is malformed: it names "billing", which is not a module.'
    session = { me: { ...sovereign, modules: [], module_refusals: { capacity: refusal }, modules_error: malformed }, loading: false }
    expect(renderAt('/customers')).toContain('The module setting is malformed: it names &quot;billing&quot;, which is not a module.')
  })

  it('the read of /api/v1/me failing: the menu says it could not be read, with no entry and no page', () => {
    session = { me: null, loading: false, error: 'HTTP 502' }
    const html = renderAt('/customers')
    expect(html).toContain('The menu could not be read: HTTP 502')
    expect(html).toContain('Try again')
    expect(html).not.toContain('href="/customers"')
    expect(html).not.toContain('THE PAGE ITSELF')
  })
})
