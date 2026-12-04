/**
 * liveCloud.test.ts — CTL-376: what an event of the state stream or a jobs
 * hint does to the reads of the reconciler graph, a resource's events, a
 * reconciler's controller log tail and the readiness chip. A reducer answers
 * undefined (read again) or UNCHANGED (nothing happens); an event it does
 * not know is UNCHANGED, never undefined.
 */
import { describe, expect, it } from 'vitest'
import { UNCHANGED, type JobsHint, type K8sStreamEvent } from '@/lib/useLiveQuery'
import type { ReconciliationDAG } from '@/lib/reconciliation.api'
import { CLOUD_PAGE_K8S_KINDS } from '@/pages/sovereign/cloud-list/kinds'
import {
  READINESS_KINDS,
  RECONCILER_GRAPH_KINDS,
  censusFollowUpMs,
  isReadinessHint,
  isReconcileLeafHint,
  reduceObjectOf,
  reduceReadiness,
  reduceReconcilers,
  streamKindOf,
} from './liveCloud'

const ready = (status: string, message: string, reason = 'Reconciled') => ({ conditions: [{ type: 'Ready', status, reason, message }] })

const ev = (kind: string, type: K8sStreamEvent['type'], namespace: string, name: string, rest: Record<string, unknown> = {}): K8sStreamEvent => ({
  cluster: 'c1',
  kind,
  type,
  object: { metadata: { name, namespace }, ...rest },
  at: 'now',
})

const dag = (): ReconciliationDAG => ({
  nodes: [
    { id: 'kustomization/bootstrap-kit', label: 'bootstrap-kit', kind: 'Kustomization', state: 'Reconciled' },
    { id: 'bp-keycloak', label: 'bp-keycloak', kind: 'HelmRelease', state: 'Reconciled', message: 'Helm upgrade succeeded' },
    { id: 'bp-harbor', label: 'bp-harbor', kind: 'HelmRelease', state: 'Suspended', message: 'Helm install succeeded' },
    { id: 'bp-gitea', label: 'bp-gitea', kind: 'HelmRelease', state: 'Reconciling', message: 'install retries exhausted' },
    { id: 'bp-grafana', label: 'bp-grafana', kind: 'HelmRelease', state: 'Drifted', message: 'health check failed' },
    { id: 'application/acme/blog', label: 'blog', kind: 'Application', state: 'Reconciled', message: 'ready' },
    { id: 'cluster/shop/pg', label: 'pg', kind: 'Cluster', state: 'Reconciled', message: 'Cluster in healthy state' },
    { id: 'organization//acme', label: 'acme', kind: 'Organization', state: 'Reconciling', message: 'no Ready condition reported' },
  ],
  reconciled: 4,
  total: 8,
  watching: false,
  notYetTracked: [],
})

/** A HelmRelease whose retries ran out: Stalled=True beside a Ready condition that stays as it was. */
const stalled = (status: string, message: string, reason: string) => ({
  conditions: [...ready(status, message, reason).conditions, { type: 'Stalled', status: 'True', reason: 'RetriesExceeded', message: 'Failed to install after 3 attempt(s)' }],
})

const hint = (kind: JobsHint['kind'], jobName: string): JobsHint => ({ deploymentId: 'd1', jobId: `d1:${jobName}`, executionId: '', kind, seq: 1 })

describe('liveCloud — the reconciler graph', () => {
  it('reads nothing for an event that shows a node as it is: the periodic status rewrite of an Application, an HelmRelease as shown', () => {
    expect(reduceReconcilers(dag(), ev('application', 'MODIFIED', 'acme', 'blog', { status: { ...ready('True', 'ready'), lastReconciledAt: 't2' } }))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak', { status: ready('True', 'Helm upgrade succeeded') }))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-harbor', { spec: { suspend: true }, status: ready('False', 'Helm install succeeded') }))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-gitea', { status: ready('False', 'install retries exhausted', 'InstallFailed') }))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-grafana', { status: ready('False', 'health check failed', 'HealthCheckFailed') }))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('cnpgcluster', 'MODIFIED', 'shop', 'pg', { status: { phase: 'Cluster in healthy state' } }))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('organization', 'MODIFIED', '', 'acme', { status: {} }))).toBe(UNCHANGED)
  })

  it('reads the graph once a node would show another state or message (a release that stalls with the same Ready condition), or is new, or goes away, or while it holds no value', () => {
    const read = (e: K8sStreamEvent) => expect(reduceReconcilers(dag(), e)).toBeUndefined()
    read(ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-gitea', { status: stalled('False', 'install retries exhausted', 'InstallFailed') }))
    read(ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-grafana', { status: stalled('False', 'health check failed', 'HealthCheckFailed') }))
    read(ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-grafana', { status: ready('False', 'health check failed', 'RetriesExceeded') }))
    expect(reduceReconcilers(undefined, ev('application', 'ADDED', 'acme', 'blog'))).toBeUndefined()
    expect(reduceReconcilers(undefined, ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak'))).toBeUndefined()
    read(ev('application', 'MODIFIED', 'acme', 'blog', { status: ready('False', 'install failed', 'Stalled') }))
    read(ev('application', 'MODIFIED', 'acme', 'blog', { status: ready('True', 'ready again') }))
    read(ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak', { status: ready('Unknown', 'Reconciliation in progress') }))
    read(ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak', { status: ready('True', 'Helm upgrade succeeded for 1.2') }))
    read(ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak', { spec: { suspend: true }, status: ready('True', 'Helm upgrade succeeded') }))
    read(ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-harbor', { status: ready('True', 'Helm install succeeded') }))
    read(ev('cnpgcluster', 'MODIFIED', 'shop', 'pg', { status: { phase: 'Failing over' } }))
    read(ev('certificate', 'ADDED', 'shop', 'tls', { status: ready('True', 'issued') }))
    read(ev('application', 'DELETED', 'acme', 'blog'))
  })

  it('leaves it UNCHANGED for an object the graph does not show, also while it holds no value, and a change of an object it does not hold', () => {
    expect(reduceReconcilers(dag(), ev('helmrelease', 'ADDED', 'acme', 'bp-wordpress'))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('helmrelease', 'MODIFIED', 'flux-system', 'cilium'))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('kustomization', 'MODIFIED', 'flux-system', 'bootstrap-kit'))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('pod', 'ADDED', 'shop', 'web-1'))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('certificate', 'MODIFIED', 'shop', 'tls', { status: ready('False', 'x') }))).toBe(UNCHANGED)
    expect(reduceReconcilers(dag(), ev('certificate', 'DELETED', 'shop', 'tls'))).toBe(UNCHANGED)
    expect(reduceReconcilers(undefined, ev('pod', 'ADDED', 'shop', 'web-1'))).toBe(UNCHANGED)
    expect(reduceReconcilers(undefined, ev('helmrelease', 'MODIFIED', 'flux-system', 'cilium'))).toBe(UNCHANGED)
  })

  it('reads on a hint of a Kustomization reconcile leaf of the jobs store, not on another job or a log line', () => {
    expect(isReconcileLeafHint(hint('job-upserted', 'reconcile-bootstrap-kit'))).toBe(true)
    expect(isReconcileLeafHint(hint('job-upserted', 'install-keycloak'))).toBe(false)
    expect(isReconcileLeafHint(hint('log-appended', 'reconcile-bootstrap-kit'))).toBe(false)
    expect(RECONCILER_GRAPH_KINDS).toEqual(['helmrelease', 'certificate', 'cnpgcluster', 'externalsecret', 'application', 'environment', 'organization', 'continuum'])
  })
})

describe('liveCloud — the events of a resource and the log tail of a reconciler', () => {
  it('reads again for any event of its object, and for nothing else', () => {
    const r = reduceObjectOf<unknown>('kustomization', 'flux-system', 'apps')
    expect(r([], ev('kustomization', 'MODIFIED', 'flux-system', 'apps'))).toBeUndefined()
    expect(r(undefined, ev('kustomization', 'DELETED', 'flux-system', 'apps'))).toBeUndefined()
    expect(r([], ev('kustomization', 'MODIFIED', 'flux-system', 'infra'))).toBe(UNCHANGED)
    expect(r([], ev('kustomization', 'MODIFIED', 'tenant', 'apps'))).toBe(UNCHANGED)
    expect(r([], ev('helmrelease', 'MODIFIED', 'flux-system', 'apps'))).toBe(UNCHANGED)
    expect(reduceObjectOf<unknown>('node', '', 'n1')([], ev('node', 'MODIFIED', '', 'n1'))).toBeUndefined()
  })

  it('asks the state stream for exactly the kinds the Cloud page streams, and for no other', () => {
    expect(streamKindOf('Kustomization')).toBe('kustomization')
    expect(streamKindOf('deployment')).toBe('deployment')
    expect(['HelmRepository', 'OCIRepository', 'HelmChart', 'event', 'endpoints', ''].map(streamKindOf)).toEqual(['', '', '', '', '', ''])
    for (const k of [...RECONCILER_GRAPH_KINDS, ...READINESS_KINDS, 'kustomization', 'gitrepository', 'helmrelease']) {
      expect(CLOUD_PAGE_K8S_KINDS).toContain(k)
    }
    expect(CLOUD_PAGE_K8S_KINDS.map(streamKindOf)).toEqual(CLOUD_PAGE_K8S_KINDS)
    expect(['CronJob', 'Secret', 'Machine', 'StorageClass', 'PolicyReport', 'CNPGDatabase', 'UserAccess'].map(streamKindOf)).toEqual(['cronjob', 'secret', 'machine', 'storageclass', 'policyreport', 'cnpgdatabase', 'useraccess'])
  })
})

describe('liveCloud — the readiness chip', () => {
  it('reads on a HelmRelease event once it holds a snapshot, on a hint of a job that changed only, and once more after a census the server held', () => {
    expect(reduceReadiness({ status: 'ready' }, ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak'))).toBeUndefined()
    expect(reduceReadiness(null, ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak'))).toBe(UNCHANGED)
    expect(reduceReadiness(undefined, ev('helmrelease', 'MODIFIED', 'flux-system', 'bp-keycloak'))).toBe(UNCHANGED)
    expect(reduceReadiness({ status: 'ready' }, ev('pod', 'MODIFIED', 'shop', 'web-1'))).toBe(UNCHANGED)
    expect(isReadinessHint(hint('job-upserted', 'cutover-step-01'))).toBe(true)
    expect(isReadinessHint(hint('log-appended', 'cutover-step-01'))).toBe(false)
    expect(isReadinessHint(hint('execution-started', 'cutover-step-01'))).toBe(false)
    expect([{ regionCensusSource: 'live-list' }, { regionCensusSource: 'phase1-snapshot' }].map(censusFollowUpMs)).toEqual([31_000, 31_000])
    expect([{ regionCensusSource: 'live-watchers' }, { status: 'ready' }, null, undefined].map(censusFollowUpMs)).toEqual([0, 0, 0, 0])
  })
})
