/**
 * MachinesPage.test.tsx — INF-170: the Machines page of the cloud view.
 *
 *   - Three fixture machines render with their class, ownership, phase,
 *     operating system, address, last scan, open critical and high findings
 *     (from the vulnerability report; a dash without one) and hardening score
 *     (pass / (pass + fail) of the hardening report), and a row links to the
 *     generic resource detail page.
 *   - A MachineSource whose condition StaleHold is True raises the hold
 *     banner with its message; a source that holds nothing raises none.
 *   - The facets class, ownership and phase keep only the matching rows.
 *   - The page reads once and is pushed: a Machine event reads it again once,
 *     the event of a PolicyReport that is not a machine report reads nothing.
 *   - A list the API refuses shows the error, never an empty list.
 *   - The kind catalogue holds the entry `machines` (compute, not primary).
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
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

import { MachinesPage } from './MachinesPage'
import { KINDS, KIND_TO_REGISTRY } from './kinds'

const NS = 'catalyst-infra'
const at = (iso: string) => ({ seconds: Date.parse(iso) / 1000, nanos: 0 })
const machine = (name: string, cls: string, ownership: string, phase: string, extra: object = {}) => ({
  metadata: { name, namespace: NS },
  spec: { sourceRef: { name: 'nodes' }, externalId: name, class: cls },
  status: { phase, ownership, ...extra },
})
const report = (machineName: string, kind: string, body: object, annotations?: object) => ({
  metadata: { name: `machine-${machineName}-${kind}`, namespace: NS, annotations, labels: { 'machines.openova.io/machine': machineName, 'machines.openova.io/report': kind } },
  ...body,
})
const vuln = (result: string, severity?: string) => ({ source: 'machine-vulnerability', policy: 'CVE-1', rule: 'pkg', result, severity, timestamp: at('2026-12-03T01:00:00Z') })
const holdSource = (name: string, status: string) => ({
  metadata: { name, namespace: NS },
  status: { conditions: [{ type: 'StaleHold', status, reason: 'TooManyMissing', message: '10 of 12 active machines are missing', lastTransitionTime: '2026-12-03T00:00:00Z' }] },
})

let machines: unknown[] = []
let reports: unknown[] = []
let machineStatus = 200
const reads: Record<string, number> = {}
const selectors: string[] = []

function installFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(typeof input === 'string' ? input : input.toString(), 'http://x')
      const kind = url.pathname.split(`/v1/sovereigns/${DEP}/k8s/`)[1] ?? ''
      reads[kind] = (reads[kind] ?? 0) + 1
      const items = (list: unknown[]) => new Response(JSON.stringify({ kind, items: list }), { status: 200 })
      if (kind === 'machine') return machineStatus === 200 ? items(machines) : new Response('k8scache: kind "machine" not registered', { status: machineStatus })
      if (kind === 'machinesource') return items([holdSource('nodes', 'True'), holdSource('declared', 'False')])
      if (kind === 'policyreport') {
        selectors.push(url.searchParams.get('labelSelector') ?? '')
        return items(reports)
      }
      return new Response('{}', { status: 404 })
    }),
  )
}

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <MachinesPage />
    </QueryClientProvider>,
  )
}

const cells = (name: string) => within(screen.getByTestId(`machines-row-${name}`)).getAllByRole('cell').map((c) => c.textContent)

let undo: () => void
beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  undo = FakeEventSource.install()
  machineStatus = 200
  for (const k of Object.keys(reads)) delete reads[k]
  selectors.length = 0
  machines = [
    machine('node-a', 'node', 'adopted', 'Active', { primaryAddress: '10.0.0.1', os: { family: 'ubuntu', version: '24.04' }, sbom: { key: 'k', sha256: 's', collectedAt: '2026-12-01T10:00:00Z' } }),
    machine('vm-b', 'virtual-machine', 'declared', 'Stale', { primaryAddress: '' }),
    machine('host-c', 'host', 'unmanaged', 'Active', { primaryAddress: '10.0.0.3', os: { family: 'rhel', version: '9.4' }, sbom: { key: 'k', sha256: 's', collectedAt: '2026-12-03T05:30:00Z' } }),
  ]
  reports = [
    report('node-a', 'hardening', { summary: { pass: 3, fail: 1, skip: 2 }, results: [{ result: 'fail', timestamp: at('2026-12-02T08:00:00Z') }] }),
    report('node-a', 'vulnerability', { results: [vuln('pass'), vuln('fail', 'critical'), vuln('fail', 'critical'), vuln('fail', 'high'), vuln('fail', 'medium'), vuln('pass', 'critical')] }),
    report('host-c', 'hardening', { summary: { pass: 0, fail: 0, skip: 5 }, results: [] }),
    report('host-c', 'vulnerability', { results: [vuln('pass'), vuln('fail', 'critical'), vuln('fail', 'high')] }, { 'machines.openova.io/results-truncated': 'true' }),
  ]
  installFetch()
})

afterEach(() => {
  cleanup()
  resetLiveStreams()
  undo()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('INF-170 — the Machines page', () => {
  it('renders the three machines with their columns, a link to the detail page and the hold banner', async () => {
    renderPage()
    await screen.findByTestId('machines-table')
    expect(cells('node-a')).toEqual(['node-a', 'node', 'adopted', 'Active', 'ubuntu 24.04', '10.0.0.1', '2026-12-02 08:00 UTC', '2 critical, 1 high', '75 %'])
    expect(cells('vm-b')).toEqual(['vm-b', 'virtual-machine', 'declared', 'Stale', '—', '—', '—', '—', '—'])
    expect(cells('host-c')).toEqual(['host-c', 'host', 'unmanaged', 'Active', 'rhel 9.4', '10.0.0.3', '2026-12-03 05:30 UTC', 'at least 1 critical, 1 high', '—'])
    expect(within(screen.getByTestId('machines-row-node-a')).getByRole('link', { name: 'node-a' }).getAttribute('href')).toBe('/cloud/resource/machine/catalyst-infra/node-a/overview')
    const banners = screen.getAllByTestId('machines-hold-banner')
    expect(banners.map((b) => b.textContent)).toEqual(['Source catalyst-infra/nodes holds its sweep: 10 of 12 active machines are missing'])
    expect(selectors).toEqual(['machines.openova.io/report'])
  })

  it('the facets class, ownership and phase keep only the matching machines', async () => {
    renderPage()
    await screen.findByTestId('machines-table')
    const rows = () => screen.getAllByTestId(/^machines-row-/).map((r) => r.getAttribute('data-testid'))
    const options = within(screen.getByTestId('machines-facet-class')).getAllByRole('option').map((o) => o.textContent)
    expect(options).toEqual(['All (3)', 'node (1)', 'virtual-machine (1)', 'host (1)', 'appliance (0)'])
    fireEvent.change(screen.getByTestId('machines-facet-phase'), { target: { value: 'Stale' } })
    expect(rows()).toEqual(['machines-row-vm-b'])
    fireEvent.change(screen.getByTestId('machines-facet-phase'), { target: { value: 'Active' } })
    fireEvent.change(screen.getByTestId('machines-facet-ownership'), { target: { value: 'unmanaged' } })
    expect(rows()).toEqual(['machines-row-host-c'])
    fireEvent.change(screen.getByTestId('machines-facet-class'), { target: { value: 'node' } })
    expect(screen.getByTestId('machines-empty').textContent).toBe('No machine matches the filters.')
  })

  it('is pushed: a Machine event reads once more, another report reads nothing, no read on a clock', async () => {
    renderPage()
    await screen.findByTestId('machines-row-node-a')
    await vi.waitFor(() => expect(FakeEventSource.live().filter((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`))).toHaveLength(1))
    const es = FakeEventSource.live().find((e) => e.url.includes(`/sovereigns/${DEP}/k8s/stream`)) as FakeEventSource
    expect(new URL(es.url, 'http://x').searchParams.get('kinds')?.split(',')).toEqual(['machine', 'machinesource', 'policyreport'])
    act(() => es.open())
    await act(async () => vi.advanceTimersByTimeAsync(120_000))
    expect(reads.machine).toBe(1)
    act(() => es.emit('message', { cluster: DEP, kind: 'policyreport', type: 'MODIFIED', object: { metadata: { name: 'pol-x', namespace: 'apps', labels: { app: 'kyverno' } } }, at: 'now' }))
    await act(async () => vi.advanceTimersByTimeAsync(300))
    expect(reads.machine).toBe(1)
    machines = [...machines, machine('node-d', 'node', 'adopted', 'Active')]
    act(() => es.emit('message', { cluster: DEP, kind: 'machine', type: 'ADDED', object: machines[3], at: 'now' }))
    await act(async () => vi.advanceTimersByTimeAsync(300))
    await screen.findByTestId('machines-row-node-d')
    expect([reads.machine, reads.machinesource, reads.policyreport]).toEqual([2, 2, 2])
  })

  it('a list the API refuses shows the error and no machine list', async () => {
    machineStatus = 404
    renderPage()
    expect((await screen.findByTestId('machines-error')).textContent).toBe('The machines cannot be read: machine: HTTP 404 k8scache: kind "machine" not registered')
    expect(screen.queryByTestId('machines-table')).toBeNull()
    expect(screen.queryByTestId('machines-empty')).toBeNull()
  })

  it('the kind catalogue holds the Machines entry and its chip counts the machine kind', () => {
    const entry = KINDS.find((k) => k.id === 'machines')
    expect(entry && [entry.label, entry.category, entry.primary, entry.Component]).toEqual(['Machines', 'compute', false, MachinesPage])
    expect(KIND_TO_REGISTRY.machines).toBe('machine')
  })
})
