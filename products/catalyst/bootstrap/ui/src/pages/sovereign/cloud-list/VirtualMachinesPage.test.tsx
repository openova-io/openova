/**
 * VirtualMachinesPage.test.tsx — INF-260: the Virtual machines page.
 *
 *   - The list: one row per VirtualMachine with its Organization, flavor,
 *     image, power state asked / reported, address (the VirtualMachine's or
 *     the Machine's), ownership (the Machine's) and conditions. The Machine is
 *     the one whose spec.externalID is the VirtualMachine's uid, named as the
 *     inventory names it; a Machine that only shares the name is not taken.
 *   - Operations shows the last patch, the last scan, the open findings and
 *     the links to the machine's reports; YAML shows YAML.
 *   - Every read, edit and uninstall of the Application names its namespace.
 *   - A power state the cloud reports other than the asked one carries the
 *     drift marker; a matching or absent one carries none.
 *   - Remove is disabled while deletion protection is on, and the detail says
 *     the two steps, with no button that lifts the protection; an
 *     unprotected machine's Remove is enabled.
 *   - Stop, Start and Resize edit the Application through its edit route with
 *     the whole parameters; Remove asks first and uninstalls the Application;
 *     nothing is written to the cluster.
 *   - Create opens the install dialog of bp-virtual-machine.
 *   - A list the API refuses shows the error, never an empty list.
 *   - The kind catalogue holds the entry `virtual-machines` (compute, primary).
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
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

import { VirtualMachinesPage } from './VirtualMachinesPage'
import { KINDS, KIND_TO_REGISTRY } from './kinds'

const NS = 'acme'
const vm = (name: string, spec: object, status: object, keep = false, uid?: string) => ({
  apiVersion: 'compose.openova.io/v1alpha1',
  kind: 'VirtualMachine',
  metadata: { name, namespace: NS, uid, annotations: keep ? { 'helm.sh/resource-policy': 'keep' } : {} },
  spec: { flavor: 's3.medium', image: 'ubuntu-24.04', ...spec },
  status,
})

// The inventory names a Machine `<source>-<first 10 hex of sha256(spec.externalID)>`
// (internal/machines/inventory/rules.go) and writes it in its MachineSource's
// namespace: the built-in source `declared` of catalyst-infra, whose externalID
// is the VirtualMachine's uid. sha256('3f2b8c1e-7d4a-4e5b-9c6d-0a1b2c3d4e5f')
// starts 0fcbaa8037. The reports are PolicyReports in the Machine's namespace,
// labelled with the Machine's name.
const DB2_UID = '3f2b8c1e-7d4a-4e5b-9c6d-0a1b2c3d4e5f'
const MACHINE = 'declared-0fcbaa8037'
const INFRA = 'catalyst-infra'
const inventory = [
  {
    metadata: { name: MACHINE, namespace: INFRA },
    spec: { class: 'virtual-machine', externalID: DB2_UID, sourceRef: { name: 'declared' } },
    status: { ownership: 'declared', primaryAddress: '10.1.0.9', sbom: { collectedAt: '2026-12-01T08:00:00Z' }, conditions: [{ type: 'Patched', status: 'True', lastTransitionTime: '2026-11-30T06:15:00Z' }] },
  },
  // A Machine that carries db-2's name and namespace but another identity: a join by name would take it.
  { metadata: { name: 'db-2', namespace: NS }, spec: { class: 'virtual-machine', externalID: 'another-uid' }, status: { ownership: 'discovered', primaryAddress: '10.9.9.9' } },
]
const report = (kind: string, results: object[]) => ({
  metadata: { name: `${kind}-${MACHINE}`, namespace: INFRA, labels: { 'machines.openova.io/machine': MACHINE, 'machines.openova.io/report': kind } },
  results,
})
const reports = [
  report('vulnerability', [
    { result: 'fail', severity: 'critical' },
    { result: 'fail', severity: 'high' },
    { result: 'fail', severity: 'high' },
    { result: 'pass', severity: 'critical' },
    { result: 'fail', severity: 'medium' },
  ]),
  report('hardening', [{ result: 'pass', timestamp: { seconds: Date.parse('2026-12-02T09:30:00Z') / 1000 } }]),
]
const ready = [
  { type: 'Ready', status: 'True' },
  { type: 'Synced', status: 'True' },
]

let vms: unknown[] = []
let vmStatus = 200
const writes: Array<{ method: string; path: string; namespace: string | null; body: unknown }> = []
const reads: Array<{ path: string; namespace: string | null }> = []

function installFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(typeof input === 'string' ? input : input.toString(), 'http://x')
      const method = (init?.method ?? 'GET').toUpperCase()
      const namespace = url.searchParams.get('namespace')
      if (url.pathname.includes('/applications/')) {
        if (method === 'GET') {
          reads.push({ path: url.pathname, namespace })
          return new Response(JSON.stringify({ name: 'web-1', parameters: { flavor: 's3.medium', image: 'ubuntu-24.04', deletionProtection: false } }), { status: 200 })
        }
        writes.push({ method, path: url.pathname, namespace, body: init?.body ? JSON.parse(String(init.body)) : undefined })
        return new Response(JSON.stringify({ status: 'updated' }), { status: 200 })
      }
      const kind = url.pathname.split(`/v1/sovereigns/${DEP}/k8s/`)[1] ?? ''
      if (method !== 'GET') writes.push({ method, path: url.pathname, namespace, body: undefined })
      const items = (list: unknown[]) => new Response(JSON.stringify({ kind, items: list }), { status: 200 })
      if (kind === 'virtualmachine') return vmStatus === 200 ? items(vms) : new Response('k8scache: kind "virtualmachine" not registered', { status: vmStatus })
      if (kind === 'machine') return items(inventory)
      if (kind === 'policyreport') return items(reports)
      return new Response('{}', { status: 404 })
    }),
  )
}

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <VirtualMachinesPage />
    </QueryClientProvider>,
  )
}

const cells = (name: string) => within(screen.getByTestId(`vm-row-${name}`)).getAllByRole('cell').map((c) => c.textContent)

let undo: () => void
beforeEach(() => {
  undo = FakeEventSource.install()
  vmStatus = 200
  writes.length = 0
  reads.length = 0
  vms = [
    vm('web-1', { powerState: 'Running' }, { powerState: 'ACTIVE', privateAddress: '10.1.0.4', conditions: ready }),
    vm('db-2', { powerState: 'Running' }, { powerState: 'SHUTOFF', conditions: [{ type: 'Ready', status: 'False', reason: 'Unavailable' }] }, true, DB2_UID),
    vm('new-3', {}, {}),
  ]
  installFetch()
})
afterEach(() => {
  cleanup()
  undo()
  resetLiveStreams()
  vi.unstubAllGlobals()
})

describe('VirtualMachinesPage', () => {
  it('lists every virtual machine with its columns', async () => {
    renderPage()
    await screen.findByTestId('vm-row-web-1')
    expect(cells('web-1')).toEqual(['web-1', NS, 's3.medium', 'ubuntu-24.04', 'Running / ACTIVE', '10.1.0.4', '—', 'Ready, Synced'])
    expect(cells('db-2')).toEqual(['db-2', NS, 's3.medium', 'ubuntu-24.04', 'Running / SHUTOFFdiffers', '10.1.0.9', 'declared', 'Ready: False (Unavailable)'])
    expect(cells('new-3')).toEqual(['new-3', NS, 's3.medium', 'ubuntu-24.04', 'Running / —', '—', '—', '—'])
    expect(screen.queryByText(/region|placement/i)).toBeNull()
  })

  it('marks a drifted power state and only that one', async () => {
    renderPage()
    await screen.findByTestId('vm-row-db-2')
    expect(screen.getByTestId('vm-drift-db-2')).toBeTruthy()
    expect(screen.queryByTestId('vm-drift-web-1')).toBeNull()
    expect(screen.queryByTestId('vm-drift-new-3')).toBeNull()
  })

  it('disables Remove while deletion protection is on and says the two steps', async () => {
    renderPage()
    fireEvent.click(await screen.findByTestId('vm-row-db-2'))
    expect((screen.getByTestId('vm-action-remove') as HTMLButtonElement).disabled).toBe(true)
    expect(screen.getByTestId('vm-remove-steps').textContent).toMatch(/two steps: first lift the protection.*deletionProtection to false.*then.*Remove uninstalls the Application/)
    expect(screen.queryByTestId('vm-action-unprotect')).toBeNull()
    fireEvent.click(screen.getByTestId('vm-detail-close'))
    fireEvent.click(screen.getByTestId('vm-row-web-1'))
    expect((screen.getByTestId('vm-action-remove') as HTMLButtonElement).disabled).toBe(false)
    expect(screen.queryByTestId('vm-remove-steps')).toBeNull()
  })

  it('stops, starts, resizes and removes a machine through the Application routes with the whole parameters', async () => {
    vms.push(vm('off-4', { powerState: 'Stopped' }, { powerState: 'SHUTOFF' }))
    const confirm = vi.fn(() => true)
    vi.stubGlobal('confirm', confirm)
    renderPage()
    fireEvent.click(await screen.findByTestId('vm-row-web-1'))
    expect((screen.getByTestId('vm-action-start') as HTMLButtonElement).disabled).toBe(true)
    fireEvent.click(screen.getByTestId('vm-action-stop'))
    await screen.findByTestId('vm-action-message')
    expect(writes).toHaveLength(1)
    expect(writes[0].method).toBe('PUT')
    expect(writes[0].path).toContain('/applications/web-1')
    expect(writes[0].body).toEqual({ parameters: { flavor: 's3.medium', image: 'ubuntu-24.04', deletionProtection: false, powerState: 'Stopped' } })

    expect((screen.getByTestId('vm-action-resize') as HTMLButtonElement).disabled).toBe(true)
    fireEvent.change(screen.getByTestId('vm-resize-flavor'), { target: { value: 's3.large' } })
    fireEvent.click(screen.getByTestId('vm-action-resize'))
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1].method).toBe('PUT')
    expect(writes[1].path).toContain('/applications/web-1')
    expect(writes[1].body).toEqual({ parameters: { flavor: 's3.large', image: 'ubuntu-24.04', deletionProtection: false } })

    await waitFor(() => expect((screen.getByTestId('vm-action-remove') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('vm-action-remove'))
    await waitFor(() => expect(writes).toHaveLength(3))
    expect(confirm).toHaveBeenCalledTimes(1)
    expect(writes[2].method).toBe('DELETE')
    expect(writes[2].path).toContain('/applications/web-1')

    fireEvent.click(screen.getByTestId('vm-detail-close'))
    fireEvent.click(screen.getByTestId('vm-row-off-4'))
    expect((screen.getByTestId('vm-action-stop') as HTMLButtonElement).disabled).toBe(true)
    await waitFor(() => expect((screen.getByTestId('vm-action-start') as HTMLButtonElement).disabled).toBe(false))
    fireEvent.click(screen.getByTestId('vm-action-start'))
    await waitFor(() => expect(writes).toHaveLength(4))
    expect(writes[3].method).toBe('PUT')
    expect(writes[3].path).toContain('/applications/off-4')
    expect(writes[3].body).toEqual({ parameters: { flavor: 's3.medium', image: 'ubuntu-24.04', deletionProtection: false, powerState: 'Running' } })

    // Every read, edit and uninstall names the machine's namespace.
    expect(writes.map((w) => `${w.method} ${w.namespace}`)).toEqual([`PUT ${NS}`, `PUT ${NS}`, `DELETE ${NS}`, `PUT ${NS}`])
    expect(reads).toHaveLength(3)
    expect(reads.map((r) => r.namespace)).toEqual([NS, NS, NS])
  })

  it('shows the tabs Overview, Operations and YAML', async () => {
    renderPage()
    fireEvent.click(await screen.findByTestId('vm-row-db-2'))
    expect(screen.getByTestId('vm-overview-observed').textContent).toBe('SHUTOFF (differs from the asked state)')
    fireEvent.click(screen.getByTestId('vm-tab-operations'))
    const ops = screen.getByTestId('vm-operations').textContent ?? ''
    expect(ops).toContain('Last patch2026-11-30 06:15 UTC')
    expect(ops).toContain('Last scan2026-12-02 09:30 UTC')
    expect(ops).toContain('Open critical and high1 critical, 2 high')
    expect(ops).not.toContain('The machine has no report yet.')
    expect(screen.getByTestId('vm-report-vulnerability').getAttribute('href')).toBe(`/cloud/resource/policyreport/${INFRA}/vulnerability-${MACHINE}/overview`)
    expect(screen.getByTestId('vm-report-hardening').getAttribute('href')).toBe(`/cloud/resource/policyreport/${INFRA}/hardening-${MACHINE}/overview`)
    fireEvent.click(screen.getByTestId('vm-tab-yaml'))
    const yaml = screen.getByTestId('vm-yaml').textContent ?? ''
    expect(yaml).toContain('kind: VirtualMachine')
    expect(yaml).toContain('  name: db-2')
    expect(yaml).not.toContain('"kind"')

    fireEvent.click(screen.getByTestId('vm-detail-close'))
    fireEvent.click(screen.getByTestId('vm-row-web-1'))
    fireEvent.click(screen.getByTestId('vm-tab-operations'))
    expect(screen.getByTestId('vm-operations').textContent).toContain('The machine has no report yet.')
  })

  it('opens the install dialog of bp-virtual-machine on Create', async () => {
    renderPage()
    await screen.findByTestId('vm-row-web-1')
    expect(screen.getByTestId('vm-create').getAttribute('href')).toBe('/install/bp-virtual-machine')
  })

  it('shows the error of a refused list, never an empty list', async () => {
    vmStatus = 404
    renderPage()
    await waitFor(() => expect(screen.getByTestId('vm-error').textContent).toContain('virtualmachine: HTTP 404'))
    expect(screen.queryByTestId('vm-empty')).toBeNull()
  })

  it('has the kind catalogue entry virtual-machines, compute and primary', () => {
    const k = KINDS.find((x) => x.id === 'virtual-machines')
    expect(k).toMatchObject({ category: 'compute', primary: true, hasData: true, Component: VirtualMachinesPage })
    expect(KIND_TO_REGISTRY['virtual-machines']).toBe('virtualmachine')
  })
})
