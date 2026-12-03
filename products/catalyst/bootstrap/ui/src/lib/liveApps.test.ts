/**
 * liveApps.test.ts — the "Committed" rows of a 202 and the "Git apply failed"
 * state of the intent Kustomizations (CTL-360).
 */
import { afterEach, describe, expect, it } from 'vitest'
import {
  applyFailureOf,
  committedStatus,
  pendingApplications,
  recordCommitted,
  reduceIntent,
  resetPending,
  settlePending,
  type CommittedChange,
} from './liveApps'
import { UNCHANGED, type K8sStreamEvent } from './useLiveQuery'

afterEach(() => resetPending())

/** The list one step of reduceIntent returned (it must be one). */
function asList(v: ReturnType<typeof reduceIntent>): Record<string, unknown>[] {
  if (!Array.isArray(v)) throw new Error(`not a list: ${String(v)}`)
  return v
}

/** The 202 body of convention 4.5: the consumer, a backing instance it created, a deleted file and a file of another kind. */
const answer: CommittedChange = {
  changeId: 'chg-7',
  commit: 'abc123',
  state: 'committed',
  repo: 'acme/catalyst-tenant',
  targets: [
    { apiVersion: 'apps.openova.io/v1', kind: 'Application', namespace: 'acme', name: 'blog', path: 'intent/applications/blog.yaml', op: 'upsert' },
    { apiVersion: 'apps.openova.io/v1', kind: 'Application', namespace: 'acme', name: 'blog-db', path: 'intent/applications/blog-db.yaml', op: 'upsert' },
    { apiVersion: 'apps.openova.io/v1', kind: 'Application', namespace: 'acme', name: 'old', path: 'intent/applications/old.yaml', op: 'delete' },
    { apiVersion: 'v1', kind: 'ConfigMap', namespace: 'acme', name: 'cm', path: 'intent/cm.yaml', op: 'upsert' },
  ],
}

function event(kind: string, object: Record<string, unknown>, type: K8sStreamEvent['type'] = 'ADDED'): K8sStreamEvent {
  return { cluster: 'c1', kind, type, object, at: 'now' }
}

describe('recordCommitted — the rows of a 202', () => {
  it('records every Application the change writes, with the request\'s Blueprint and Environment on the one it asked for', () => {
    recordCommitted(answer, { name: 'blog', blueprint: 'bp-wordpress', environment: 'prod' })
    expect(pendingApplications()).toEqual([
      { name: 'blog', namespace: 'acme', blueprint: 'bp-wordpress', environment: 'prod', changeId: 'chg-7' },
      { name: 'blog-db', namespace: 'acme', blueprint: '', environment: '', changeId: 'chg-7' },
    ])
  })

  it('the event of the object settles its row only; another namespace settles nothing', () => {
    recordCommitted(answer, { name: 'blog', blueprint: 'bp-wordpress', environment: 'prod' })
    settlePending(event('application', { metadata: { name: 'blog', namespace: 'other' } }))
    expect(pendingApplications().map((p) => p.name)).toEqual(['blog', 'blog-db'])
    settlePending(event('application', { metadata: { name: 'blog', namespace: 'acme' } }))
    expect(pendingApplications().map((p) => p.name)).toEqual(['blog-db'])
  })

  it('the chip of a pending row is Committed, with the change identifier', () => {
    recordCommitted(answer, { name: 'blog', blueprint: 'bp-wordpress', environment: 'prod' })
    const s = committedStatus(pendingApplications()[0])
    expect(s.state).toBe('Committed')
    expect(s.message).toContain('chg-7')
  })
})

const intent = (org: string, ready: string, message: string) => ({
  metadata: { name: `catalyst-tenant-${org}-intent`, namespace: 'flux-system', labels: { 'catalyst.openova.io/component': 'per-org-intent-reconciler' } },
  status: { lastAttemptedRevision: 'main@sha1:0f3c', conditions: [{ type: 'Ready', status: ready, message }] },
})

describe('the intent Kustomizations — Git apply failed', () => {
  it('Ready=False is a failure of the Organization named by the Kustomization, with its message and revision', () => {
    expect(applyFailureOf(intent('acme', 'False', 'kustomize build failed: x.yaml'))).toEqual({
      org: 'acme',
      message: 'kustomize build failed: x.yaml',
      revision: 'main@sha1:0f3c',
    })
  })

  it('Ready=True and Ready=Unknown are not failures', () => {
    expect(applyFailureOf(intent('acme', 'True', 'Applied revision'))).toBeNull()
    expect(applyFailureOf(intent('acme', 'Unknown', 'Reconciliation in progress'))).toBeNull()
  })

  it('an event of an intent Kustomization replaces its entry; a deletion removes it; any other Kustomization leaves the list as it is', () => {
    const list = [intent('acme', 'True', 'ok'), intent('beta', 'True', 'ok')]
    const failed = asList(reduceIntent(list, event('kustomization', intent('acme', 'False', 'boom'), 'MODIFIED')))
    expect(failed.map((o) => applyFailureOf(o)?.org ?? null).sort()).toEqual(['acme', null])
    const gone = asList(reduceIntent(failed, event('kustomization', intent('beta', 'True', 'ok'), 'DELETED')))
    expect(gone).toHaveLength(1)
    const other = { metadata: { name: 'catalyst-tenant-acme', namespace: 'flux-system', labels: { 'catalyst.openova.io/component': 'per-org-reconciler' } } }
    expect(reduceIntent(gone, event('kustomization', other, 'MODIFIED'))).toBe(UNCHANGED)
    // With no list (its read failed or has not answered) another Kustomization
    // is still no change, never a read; an intent one reads the list again.
    expect(reduceIntent(undefined, event('kustomization', other, 'MODIFIED'))).toBe(UNCHANGED)
    expect(reduceIntent(undefined, event('kustomization', intent('acme', 'False', 'boom'), 'MODIFIED'))).toBeUndefined()
  })
})
