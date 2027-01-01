/**
 * FirewallsPage.test.tsx — NET-259: the firewall state of each Gateway and the
 * sovereign-admin's choice.
 *
 *   - Four Gateways: one with no firewall ("no web application firewall in
 *     the path"), one whose choice is committed and not applied yet, one the
 *     hourly proof found ready, one the proof has not run for ("not proven
 *     yet", even where a Ready condition is set: the page never works ready
 *     out from anything but the proof's own field).
 *   - A reason the status gives is shown beside ready.
 *   - A second write after a 202 is based on the committed document the 202
 *     answered (its If-Match and its starting choice), not on the live read,
 *     which lags behind with the old firewall; the row turns applied only once
 *     the live read carries the change id of the last commit.
 *   - A 409, and the 428 of a removal without a base, answer the committed
 *     document: the page shows it, keeps it as the base, and the next write
 *     carries its revision. One that names the revision the write carried is
 *     an error, never a base to retry on.
 *   - With two regions only the rows of the primary region take a base and
 *     offer a write.
 *   - A removal is its own committed state until the live read drops the
 *     object.
 *   - A 422 shows the field it names.
 *   - Every write goes to the firewall route of the Gateway; nothing is written
 *     to the cluster. A read that fails shows the error, never an empty list.
 *   - The kind catalogue holds the entry `firewalls` (network).
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'

const DEP = '0123456789abcdef'
vi.mock('@/shared/lib/detectMode', () => ({
  DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'hw293.omantel.biz' },
  detectMode: () => ({ mode: 'sovereign', sovereignFQDN: 'hw293.omantel.biz' }),
}))
vi.mock('@/shared/lib/useConsoleScope', () => ({ useConsoleScope: () => ({ orgScoped: false, org: null, loading: false }) }))
vi.mock('../CloudPage', async (importOriginal) => ({ ...(await importOriginal<object>()), useCloud: () => ({ deploymentId: DEP }) }))

import { FirewallsPage } from './FirewallsPage'
import { KINDS, KIND_TO_REGISTRY } from '../cloud-list/kinds'
import { CHANGE_ID_ANNOTATION, NO_FIREWALL } from './firewall'

const NS = 'apps'
const gateway = (name: string) => ({ apiVersion: 'gateway.networking.k8s.io/v1', kind: 'Gateway', metadata: { name, namespace: NS } })
const waf = (gw: string, impl: string, mode: string, level: number, changeId: string, status: object) => ({
  apiVersion: 'compose.openova.io/v1alpha1',
  kind: 'WebApplicationFirewall',
  metadata: { name: gw, namespace: NS, annotations: { [CHANGE_ID_ANNOTATION]: changeId } },
  spec: { gatewayRef: { name: gw }, mode, level, ruleSet: { version: '4.14.0' }, crossplane: { compositionRef: { name: `waf-${impl}` } } },
  status,
})
const PROOF = '2026-12-14T08:00:00Z'
const shopWAF = () => waf('shop', 'coraza', 'block', 2, 'c0', { implementation: 'coraza', effectiveMode: 'block', ready: true, lastProofAt: PROOF })
// A firewall the hourly proof has not run for: no lastProofAt, although ready and a Ready condition are set.
const apiWAF = () => waf('api', 'native', 'detect', 1, 'c0', { implementation: 'native', ready: true, conditions: [{ type: 'Ready', status: 'True' }] })

let gateways: unknown[] = []
let wafs: unknown[] = []
let gatewayStatus = 200
const answers: Array<{ status: number; body: object }> = []
const writes: Array<{ method: string; path: string; ifMatch: string | null; body: unknown }> = []

function installFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(typeof input === 'string' ? input : input.toString(), 'http://x')
      const method = (init?.method ?? 'GET').toUpperCase()
      if (method !== 'GET') {
        writes.push({ method, path: url.pathname, ifMatch: new Headers(init?.headers).get('If-Match'), body: init?.body ? JSON.parse(String(init.body)) : undefined })
        const a = answers.shift() ?? { status: 500, body: { error: 'no answer queued' } }
        return new Response(JSON.stringify(a.body), { status: a.status })
      }
      const kind = url.pathname.split(`/v1/sovereigns/${DEP}/k8s/`)[1] ?? ''
      const items = (list: unknown[]) => new Response(JSON.stringify({ kind, cluster: 'c1', items: list }), { status: 200 })
      if (kind === 'gateway') return gatewayStatus === 200 ? items(gateways) : new Response('k8scache: kind "gateway" not registered', { status: gatewayStatus })
      if (kind === 'webapplicationfirewall') return items(wafs)
      return new Response('{}', { status: 404 })
    }),
  )
}

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <FirewallsPage />
    </QueryClientProvider>,
  )
}

const cells = (name: string) => within(screen.getByTestId(`fw-row-${NS}-${name}`)).getAllByRole('cell').map((c) => c.textContent)
const route = (name: string) => `/api/v1/sovereigns/${DEP}/gateways/${NS}/${name}/firewall`
const ok = (state: string, changeId: string, revision: string, committed: object | null) => ({
  status: state === 'applied' ? 200 : 202,
  body: { changeId, commit: `sha-${changeId}`, noop: false, state, committed, revision },
})

async function stream(): Promise<FakeEventSource> {
  await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`))).toHaveLength(1))
  const es = FakeEventSource.live().find((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`)) as FakeEventSource
  act(() => es.open())
  return es
}

const choose = (impl: string, mode: string, level: number) => {
  fireEvent.change(screen.getByTestId('fw-implementation'), { target: { value: impl } })
  fireEvent.change(screen.getByTestId('fw-mode'), { target: { value: mode } })
  fireEvent.change(screen.getByTestId('fw-level'), { target: { value: String(level) } })
}

let undo: () => void
beforeEach(() => {
  undo = FakeEventSource.install()
  gatewayStatus = 200
  answers.length = 0
  writes.length = 0
  gateways = [gateway('plain'), gateway('pending'), gateway('shop'), gateway('api')]
  wafs = [shopWAF(), apiWAF()]
  installFetch()
})
afterEach(() => {
  cleanup()
  undo()
  resetLiveStreams()
  vi.unstubAllGlobals()
})

describe('FirewallsPage', () => {
  it('shows four Gateways: no firewall, committed not applied, ready, not proven; a second region takes no write', async () => {
    // Two regions answer the Gateways, so the list stamps each with its cluster; the
    // firewalls come from the primary region c1 alone and carry no stamp.
    gateways = [...gateways.map((g) => ({ ...(g as object), cluster: 'c1' })), { ...gateway('pending'), cluster: 'c2' }]
    renderPage()
    await screen.findByTestId(`fw-row-${NS}-plain`)
    fireEvent.click(screen.getByTestId(`fw-edit-${NS}-pending`))
    choose('coraza', 'block', 3)
    answers.push(ok('committed', 'c1', 'r1', { implementation: 'coraza', mode: 'block', level: 3 }))
    fireEvent.click(screen.getByTestId('fw-submit'))
    await waitFor(() => expect(screen.queryByTestId('fw-dialog')).toBeNull())

    expect(cells('plain')).toEqual(['plain', NS, NO_FIREWALL, 'Add'])
    expect(cells('pending')).toEqual(['pending', NS, 'coraza', 'block', '3', 'committed, not applied yet', 'not proven yet', 'not proven yet', 'ChangeRemove'])
    expect(cells('shop')).toEqual(['shop', NS, 'coraza', 'block', '2', 'applied', 'ready', PROOF, 'ChangeRemove'])
    expect(cells('api')).toEqual(['api', NS, 'native', 'detect', '1', 'applied', 'not proven yet', 'not proven yet', 'ChangeRemove'])
    // The Gateway of the same name in c2: the commit of the primary region is not its base, and it offers no write.
    const c2 = within(screen.getByTestId(`fw-row-c2-${NS}-pending`)).getAllByRole('cell').map((c) => c.textContent)
    expect(c2).toEqual(['pending', NS, NO_FIREWALL, 'c2: written from the primary region'])
    expect(screen.queryByTestId(`fw-edit-c2-${NS}-pending`)).toBeNull()
    expect(writes).toEqual([{ method: 'PUT', path: route('pending'), ifMatch: '"absent"', body: { implementation: 'coraza', mode: 'block', level: 3 } }])
  })

  it('shows the reason the status gives beside ready', async () => {
    wafs = [waf('shop', 'native', 'block', 2, 'c0', { implementation: 'native', ready: false, reason: 'the kit opens no listener native needs', lastProofAt: PROOF })]
    renderPage()
    await screen.findByTestId(`fw-row-${NS}-shop`)
    expect(screen.getByTestId(`fw-ready-${NS}-shop`).textContent).toBe('not ready(the kit opens no listener native needs)')
  })

  it('names each edge node with its state at the last proof, and what happens to the requests there', async () => {
    const nodes = [
      { name: 'edge-1', state: 'Running', traffic: 'Judged' },
      { name: 'edge-2', state: 'NotRunning', traffic: 'Passed', detail: '9 of 34 connections let an attack through unjudged' },
      { name: 'edge-3', state: 'NoAnswer', traffic: 'Refused' },
    ]
    wafs = [waf('shop', 'coraza', 'block', 2, 'c0', { implementation: 'coraza', ready: false, reason: 'ProofFailed', lastProofAt: PROOF, nodes }), apiWAF()]
    renderPage()
    const list = await screen.findByTestId(`fw-nodes-${NS}-shop`)
    expect(within(list).getAllByRole('listitem').map((l) => l.textContent)).toEqual([
      'edge-1: filter runs',
      'edge-2: filter does not run, requests pass unjudged',
      'edge-3: does not answer, requests are refused',
    ])
    expect(within(list).getAllByRole('listitem')[1].title).toContain('9 of 34 connections')
    // A firewall without measured nodes shows none, never a state of its own.
    expect(screen.queryByTestId(`fw-nodes-${NS}-api`)).toBeNull()
  })

  it('bases a second write after a 202 on the committed document while the live read lags', async () => {
    // The live read holds the old firewall of `pending` and keeps holding it after the commit.
    wafs = [shopWAF(), apiWAF(), waf('pending', 'native', 'detect', 1, 'c0', { implementation: 'native', ready: true, lastProofAt: PROOF })]
    renderPage()
    const es = await stream()
    await screen.findByTestId(`fw-row-${NS}-pending`)
    expect(cells('pending')).toEqual(['pending', NS, 'native', 'detect', '1', 'applied', 'ready', PROOF, 'ChangeRemove'])

    fireEvent.click(screen.getByTestId(`fw-edit-${NS}-pending`))
    expect((screen.getByTestId('fw-level') as HTMLSelectElement).value).toBe('1')
    choose('coraza', 'block', 3)
    answers.push(ok('committed', 'c1', 'r1', { implementation: 'coraza', mode: 'block', level: 3 }))
    fireEvent.click(screen.getByTestId('fw-submit'))
    await waitFor(() => expect(screen.queryByTestId('fw-dialog')).toBeNull())

    // An event reads again; the read still carries the old firewall (change id c0).
    act(() => es.emit('message', { cluster: DEP, kind: 'webapplicationfirewall', type: 'MODIFIED', object: wafs[2], at: 'now' }))
    await new Promise((r) => setTimeout(r, 400))
    expect(cells('pending')).toEqual(['pending', NS, 'coraza', 'block', '3', 'committed, not applied yet', 'ready', PROOF, 'ChangeRemove'])

    fireEvent.click(screen.getByTestId(`fw-edit-${NS}-pending`))
    // The edit starts from the committed document, not from the live read.
    expect((screen.getByTestId('fw-implementation') as HTMLSelectElement).value).toBe('coraza')
    expect((screen.getByTestId('fw-mode') as HTMLSelectElement).value).toBe('block')
    expect((screen.getByTestId('fw-level') as HTMLSelectElement).value).toBe('3')
    fireEvent.change(screen.getByTestId('fw-level'), { target: { value: '4' } })
    answers.push(ok('committed', 'c2', 'r2', { implementation: 'coraza', mode: 'block', level: 4 }))
    fireEvent.click(screen.getByTestId('fw-submit'))
    await waitFor(() => expect(screen.queryByTestId('fw-dialog')).toBeNull())
    expect(writes.map((w) => [w.method, w.path, w.ifMatch, w.body])).toEqual([
      ['PUT', route('pending'), '"absent"', { implementation: 'coraza', mode: 'block', level: 3 }],
      ['PUT', route('pending'), '"r1"', { implementation: 'coraza', mode: 'block', level: 4 }],
    ])
    expect(cells('pending')[5]).toBe('committed, not applied yet')

    // The region applies the second commit: the row turns applied with the live values.
    wafs = [shopWAF(), apiWAF(), waf('pending', 'coraza', 'block', 4, 'c2', { implementation: 'coraza' })]
    act(() => es.emit('message', { cluster: DEP, kind: 'webapplicationfirewall', type: 'MODIFIED', object: wafs[2], at: 'now' }))
    await waitFor(() => expect(cells('pending')).toEqual(['pending', NS, 'coraza', 'block', '4', 'applied', 'not proven yet', 'not proven yet', 'ChangeRemove']))
  })

  it('keeps the document a 409 answers as the base of the next write', async () => {
    renderPage()
    await screen.findByTestId(`fw-row-${NS}-shop`)
    fireEvent.click(screen.getByTestId(`fw-edit-${NS}-shop`))
    choose('coraza', 'detect', 2)
    answers.push({ status: 409, body: { error: 'conflict', currentRevision: 'r9', committed: { implementation: 'native', mode: 'block', level: 2 } } })
    fireEvent.click(screen.getByTestId('fw-submit'))
    expect((await screen.findByTestId('fw-notice')).textContent).toMatch(/native, block, level 2/)
    expect(screen.getByTestId('fw-dialog')).toBeTruthy()
    answers.push(ok('applied', 'c5', 'r10', { implementation: 'coraza', mode: 'detect', level: 2 }))
    fireEvent.click(screen.getByTestId('fw-submit'))
    await waitFor(() => expect(screen.queryByTestId('fw-dialog')).toBeNull())
    expect(writes.map((w) => [w.method, w.path, w.ifMatch])).toEqual([
      ['PUT', route('shop'), '"absent"'],
      ['PUT', route('shop'), '"r9"'],
    ])
    // Applied: the row shows the live read.
    expect(cells('shop')[5]).toBe('applied')
  })

  it('shows a removal as committed until the live read drops the firewall', async () => {
    renderPage()
    const es = await stream()
    await screen.findByTestId(`fw-row-${NS}-shop`)
    fireEvent.click(screen.getByTestId(`fw-remove-${NS}-shop`))
    // A 428 that names the revision the removal carried is no base to retry on: an error.
    const absent = 'intent: a removal needs If-Match'
    answers.push({ status: 428, body: { error: 'if-match-required', message: absent, currentRevision: 'absent', committed: null } })
    fireEvent.click(screen.getByTestId('fw-submit'))
    expect((await screen.findByTestId('fw-write-error')).textContent).toBe(absent)
    expect(screen.queryByTestId('fw-notice')).toBeNull()
    // A removal without a base: the API answers 428 with the committed file.
    answers.push({ status: 428, body: { error: 'if-match-required', message: 'intent: a removal needs If-Match', currentRevision: 'r9', committed: { implementation: 'coraza', mode: 'block', level: 2 } } })
    fireEvent.click(screen.getByTestId('fw-submit'))
    expect((await screen.findByTestId('fw-notice')).textContent).toMatch(/coraza, block, level 2/)
    answers.push(ok('committed', 'c3', 'absent', null))
    fireEvent.click(screen.getByTestId('fw-submit'))
    await waitFor(() => expect(screen.queryByTestId('fw-dialog')).toBeNull())
    expect(writes.map((w) => [w.method, w.path, w.ifMatch, w.body])).toEqual([
      ['DELETE', route('shop'), '"absent"', undefined],
      ['DELETE', route('shop'), '"absent"', undefined],
      ['DELETE', route('shop'), '"r9"', undefined],
    ])
    expect(cells('shop')).toEqual(['shop', NS, '—', '—', '—', 'removal committed, not applied yet', 'ready', PROOF, 'Add'])

    wafs = [apiWAF()]
    act(() => es.emit('message', { cluster: DEP, kind: 'webapplicationfirewall', type: 'DELETED', object: shopWAF(), at: 'now' }))
    await waitFor(() => expect(cells('shop')).toEqual(['shop', NS, NO_FIREWALL, 'Add']))
  })

  it('shows the field a 422 names and keeps the dialog open', async () => {
    renderPage()
    fireEvent.click(await screen.findByTestId(`fw-edit-${NS}-plain`))
    const message = 'intent: WebApplicationFirewall plain fails its schema: level: Invalid value: 1: must be at least 2'
    answers.push({ status: 422, body: { error: 'schema-invalid', message, fields: [{ path: 'level', message: 'Invalid value: 1: must be at least 2' }] } })
    fireEvent.click(screen.getByTestId('fw-submit'))
    expect((await screen.findByTestId('fw-write-error')).textContent).toBe(`${message} (level)`)
    expect(screen.getByTestId('fw-dialog')).toBeTruthy()
    expect(writes).toEqual([{ method: 'PUT', path: route('plain'), ifMatch: '"absent"', body: { implementation: 'coraza', mode: 'detect', level: 1 } }])
  })

  it('listens to the Gateways and the firewalls on the state stream', async () => {
    renderPage()
    const es = await stream()
    expect(new URL(es.url, 'http://x').searchParams.get('kinds')?.split(',')).toEqual(['gateway', 'webapplicationfirewall'])
  })

  it('a list the API refuses shows the error and no list', async () => {
    gatewayStatus = 404
    renderPage()
    expect((await screen.findByTestId('fw-error')).textContent).toBe('The firewalls cannot be read: gateway: HTTP 404 k8scache: kind "gateway" not registered')
    expect(screen.queryByTestId('fw-table')).toBeNull()
    expect(screen.queryByTestId('fw-empty')).toBeNull()
  })

  it('the kind catalogue holds the entry firewalls in network', () => {
    const entry = KINDS.find((k) => k.id === 'firewalls')
    expect(entry?.category).toBe('network')
    expect(entry?.Component).toBe(FirewallsPage)
    expect(KIND_TO_REGISTRY.firewalls).toBe('webapplicationfirewall')
  })
})
