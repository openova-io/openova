/**
 * SBOMTab.test.tsx — the vulnerability tab of a Pod (CMP-093) on route R12 at
 * the scope of the Pod's top owner, checked by its rendered text: the counts
 * of a scanned workload, 0 from a scanned workload with none, n/a for a
 * workload no report names, a workload that is not a subject, an owner that
 * cannot be read, and a read of R12 that fails.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { RouterProvider, createMemoryHistory, createRootRoute, createRouter } from '@tanstack/react-router'
import { SBOMTab } from './SBOMTab'
import { POSTURE, SUBJECTS } from '@/pages/sovereign/posture/fixture'
import type { ResourceTreeNode } from './resource.api'

// The helpers the tests of the Security screens share (Answer to cells) are repeated in each of those test files
// and, up to serve, in SBOMTab.test.tsx: a module under src/pages that only tests import is an orphan to
// src/pages/orphaned-page-components.test.ts.
type Answer = { status: number; body?: unknown } | 'pending'
type Routes = Record<string, Answer | ((u: URL) => Answer)>

/** R1 of the Sovereign: the request reads cluster c1; the Sovereign has the regions c1 and c2. */
const POSTURE_TWO_REGIONS = {
  ...POSTURE,
  regions: [
    { cluster: 'c1', state: 'delivered', reason: '' },
    { cluster: 'c2', state: 'delivered', reason: '' },
  ],
}

const producer = (producer: string, state: string, reason = '') => ({ producer, state, ready: true, version: 'v1', lastReport: '2026-12-05T10:00:00Z', reason })

/** R18 with the scanner of c1 in the state given. */
const clustersWith = (scanner: string, reason = '') => ({
  items: [
    { cluster: 'c1', state: 'delivered', reason: '', producers: [producer('engine', 'reporting'), producer('scanner', scanner, reason)], lockViolations: 0, lockReason: '', conformance: { group: 'Platform conformance', state: 'reporting', reason: '', counts: null, results: null }, exemptions: [] },
    { cluster: 'c2', state: 'delivered', reason: '', producers: [producer('engine', 'reporting'), producer('scanner', 'reporting')], lockViolations: 0, lockReason: '', conformance: { group: 'Platform conformance', state: 'reporting', reason: '', counts: null, results: null }, exemptions: [] },
  ],
})

/** The routes every screen of the hub reads. */
const HUB_ROUTES: Routes = {
  '/compliance/posture': { status: 200, body: POSTURE_TWO_REGIONS },
  '/compliance/subjects': { status: 200, body: { items: SUBJECTS, nextCursor: '' } },
  '/compliance/clusters': { status: 200, body: clustersWith('reporting') },
}

/** Puts a fetch in place that answers the paths of routes (after /api/v1/sovereigns/d1), records every URL asked for, and answers 404 with no body for any other. */
function serve(routes: Routes): string[] {
  const asked: string[] = []
  vi.stubGlobal('fetch', async (input: RequestInfo | URL) => {
    const u = new URL(String(input instanceof Request ? input.url : input), 'http://console.test')
    asked.push(u.pathname + u.search)
    const r = routes[u.pathname.replace(/^.*\/v1\/sovereigns\/d1/, '')]
    const a = typeof r === 'function' ? r(u) : (r ?? { status: 404 })
    if (a === 'pending') return new Promise<Response>(() => {})
    return new Response(a.body === undefined ? '404 page not found' : JSON.stringify(a.body), {
      status: a.status,
      headers: { 'Content-Type': a.body === undefined ? 'text/plain' : 'application/json' },
    })
  })
  return asked
}

const node = (kind: string, name: string, owners: ResourceTreeNode[] = []): ResourceTreeNode => ({ kind, ns: 'acme', name, ready: true, owners })
const POD_TREE = node('pod', 'web-7d9f-x2', [node('replicaset', 'web-7d9f', [node('deployment', 'web')])])
const WL = 'c1/acme/deployment/web'

const row = (scanned: boolean, critical: number, high: number) => ({
  subject: { cluster: 'c1', namespace: 'acme', kind: 'Deployment', name: 'web' }, organization: 'acme', application: 'web', exposure: 'production', scanned,
  counts: { critical, high, medium: 1, low: 0, unknown: 0 }, criticalOverdue: 1, highOverdue: 0, overdue: 1, fixable: 2, results: {},
})
const IMAGES = [{ image: 'harbor.local/acme/web:1.2', digest: 'sha256:01', workloads: 1, counts: { critical: 2, high: 1, medium: 1, low: 0, unknown: 0 }, overdue: 1, fixable: 2 }]
const VULNS = [{ id: 'CVE-2026-0001', severity: 'critical', title: 't', primaryLink: '', score: 9, publishedDate: '', fixedVersion: '3.0.9', workloads: 1, images: 1, overdue: 1 }]

let tree: Answer
let workload: Answer
let asked: string[]
const summary = { criticalOverdue: 1, highOverdue: 0, fixable: 2, notScanned: 0 }
const routes = (): Routes => ({
  ...HUB_ROUTES,
  '/k8s/pod/acme/web-7d9f-x2/tree': () => tree,
  '/compliance/vulnerabilities': (u) => {
    if (u.searchParams.get('scopeId') !== WL) return { status: 404, body: { error: 'scope-not-found', detail: 'no subject belongs to the scope' } }
    const view = u.searchParams.get('view')
    if (view === 'workloads') return workload
    return { status: 200, body: { items: view === 'images' ? IMAGES : VULNS, nextCursor: '', summary } }
  },
})

beforeEach(() => {
  tree = { status: 200, body: POD_TREE }
  workload = { status: 200, body: { items: [row(true, 2, 1)], nextCursor: '', summary } }
  asked = serve(routes())
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function renderTab() {
  const root = createRootRoute({ component: () => <SBOMTab sovereignId="d1" namespace="acme" podName="web-7d9f-x2" /> })
  const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ['/'] }) })
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}

const text = (id: string) => screen.getAllByTestId(id).map((r) => Array.from(r.children).map((c) => c.textContent).join(' | '))

describe('Pod vulnerability tab', () => {
  it('reads route R12 at the scope of the Pod\x27s top owner and renders the counts, the images and the vulnerabilities', async () => {
    renderTab()
    await waitFor(() => expect(screen.getByTestId('sbom-tab-totals').textContent).toBe('Critical 2High 1Medium 1Low 0Unknown 0Fixable 2Past deadline 1'))
    expect(screen.getByTestId('sbom-tab-subtitle').textContent).toBe('Of the workload Deployment acme/web, which this Pod belongs to, read from the cluster c1: the vulnerability route reads that cluster only.')
    await waitFor(() => expect(text('sbom-tab-image')).toEqual(['harbor.local/acme/web:1.2 | 2 | 1 | 2 | 1']))
    await waitFor(() => expect(text('sbom-tab-vuln')).toEqual(['CVE-2026-0001 | critical | 3.0.9 | not known | yes']))
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/vulnerabilities?scope=workload&scopeId=c1%2Facme%2Fdeployment%2Fweb&view=workloads&limit=500')
    expect(asked.filter((a) => a.includes('/sbom'))).toEqual([])
    expect(screen.getByTestId('sbom-tab-no-bom').textContent).toBe('The bill of materials of the images is not shown: no route of the API serves it.')
  })

  it('a scanned workload with no vulnerability reads 0, not n/a', async () => {
    workload = { status: 200, body: { items: [{ ...row(true, 0, 0), counts: { critical: 0, high: 0, medium: 0, low: 0, unknown: 0 }, overdue: 0, fixable: 0 }], nextCursor: '', summary } }
    renderTab()
    await waitFor(() => expect(screen.getByTestId('sbom-tab-totals').textContent).toBe('Critical 0High 0Medium 0Low 0Unknown 0Fixable 0Past deadline 0'))
  })

  it('a workload no report names reads n/a with the reason and reads none of its views', async () => {
    workload = { status: 200, body: { items: [row(false, 0, 0)], nextCursor: '', summary } }
    renderTab()
    await waitFor(() => expect(screen.getByTestId('sbom-tab-not-scanned').textContent).toBe('n/a — not scanned: no report of the scanner names Deployment acme/web, so this Pod has no vulnerability count.'))
    expect(screen.queryByTestId('sbom-tab-totals')).toBeNull()
    expect(asked.filter((a) => a.includes('view=images') || a.includes('view=vulnerabilities'))).toEqual([])
  })

  it('a workload that is not a subject of the model says so', async () => {
    tree = { status: 200, body: node('pod', 'web-7d9f-x2', [node('job', 'migrate')]) }
    renderTab()
    await waitFor(() => expect(screen.getByTestId('sbom-tab-error').textContent).toBe('The workload job acme/migrate is not a subject of the compliance model, so its vulnerabilities are not counted.'))
  })

  it('an owner that cannot be read says so', async () => {
    tree = { status: 503, body: { error: 'cluster-unavailable', detail: 'no cache' } }
    renderTab()
    await waitFor(() => expect(screen.getByTestId('sbom-tab-error').textContent).toBe('The workload this Pod belongs to is not known: HTTP 503: {"error":"cluster-unavailable","detail":"no cache"}.'))
  })

  it('a read of R12 that fails shows its sentence', async () => {
    workload = { status: 503, body: { error: 'model-not-loaded', detail: 'model not loaded' } }
    renderTab()
    await waitFor(() => expect(screen.getByTestId('sbom-tab-error').textContent).toBe('The route answered HTTP 503 model-not-loaded: model not loaded.'))
  })

  it('a bare Pod is its own workload: R12 is read at the scope of the Pod', async () => {
    tree = { status: 200, body: node('pod', 'web-7d9f-x2') }
    renderTab()
    await waitFor(() => expect(screen.getByTestId('sbom-tab-error').textContent).toBe('The workload pod acme/web-7d9f-x2 is not a subject of the compliance model, so its vulnerabilities are not counted.'))
    expect(asked).toContain('/api/v1/sovereigns/d1/compliance/vulnerabilities?scope=workload&scopeId=c1%2Facme%2Fpod%2Fweb-7d9f-x2&view=workloads&limit=500')
  })
})
