/**
 * e2e/gate/access/helpers.ts — what the specifications of the access checks share: apply a fixture (as the Flux
 * account, the one writer of targets and grants), read an object as JSON, and, for the checks of a database, an
 * Organization of their own (ACC-659). Each helper fails with kubectl's own message; read answers null and
 * databaseReady an empty field for an object that is not there yet, and both throw on every other error.
 */

import { mkdtempSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import type { Page } from '@playwright/test'
import { consoleURL, expect, regionKubectl, stateOf, test as base, type Region } from '../fixtures.ts'
import { deleteOrg, leftOf, until } from '../organizations/lib.ts'
import { OWNERS, ownerOf } from '../own-organization.ts'

/** As much of an object as the specification reads. */
export interface Obj {
  metadata?: { uid?: string }
  status?: { phase?: string; endReason?: string; conditions?: Array<{ type?: string; status?: string }>; recording?: Recording }
}

/** AccessSession status.recording (ACC-111). */
export interface Recording {
  state?: string
  prefix?: string
  streams?: Array<{ name: string; chunks: number; bytes: number; chain: string }>
  manifestSHA256?: string
  sealedAt?: string
  retainUntil?: string
}

/** kubectl in a region; throws with kubectl's message on a non-zero exit. */
export async function kubectl(region: Region, args: string[]): Promise<string> {
  const r = await regionKubectl(region, args, 120_000)
  if (r.code !== 0) throw new Error(`kubectl ${args.join(' ')} (region ${region}) exited ${r.code}: ${r.stderr.trim()}`)
  return r.stdout
}

/** Applies objects, as the Flux account when asFlux. */
export async function apply(region: Region, objects: object[], asFlux: boolean): Promise<void> {
  const file = join(mkdtempSync(join(tmpdir(), 'acc-g16-')), 'objects.json')
  writeFileSync(file, JSON.stringify({ apiVersion: 'v1', kind: 'List', items: objects }))
  await kubectl(region, [...(asFlux ? ['--as=system:serviceaccount:flux-system:kustomize-controller'] : []), 'apply', '--server-side', '--field-manager=acc-g16', '-f', file])
}

/** One object, or null when it is not found. */
export async function read(region: Region, kind: string, name: string, ns: string): Promise<Obj | null> {
  const r = await regionKubectl(region, ['get', kind, name, '-n', ns, '-o', 'json'])
  if (r.code !== 0 && /NotFound|not found/.test(r.stderr)) return null
  if (r.code !== 0) throw new Error(`kubectl get ${kind} ${name} -n ${ns} exited ${r.code}: ${r.stderr.trim()}`)
  return JSON.parse(r.stdout) as Obj
}

/**
 * Asks the console API for an internal Organization. Only the platform's engine may mark a namespace as one of an
 * Organization (label openova.io/tier), the mark by which its pods reach OpenBao and OpenBao its database; so a check
 * that needs such a namespace takes the one of a real Organization. Its namespace is named by its slug.
 */
export async function askOrganization(page: Page, slug: string): Promise<{ id: string; namespace: string }> {
  const r = await page.request.post(consoleURL('/api/v1/organizations'), { headers: { 'Content-Type': 'application/json' },
    data: { subdomain: slug, admin_email: `${slug}@acceptance.invalid`, kind: 'internal', plan_slug: 'm' }, timeout: 120_000 })
  expect(r.status(), `POST /api/v1/organizations (${slug}): ${(await r.text()).slice(0, 300)}`).toBe(202)
  const v = (await r.json()) as { org_tenant_id?: string; tenant_namespace?: string }
  expect([v.org_tenant_id, v.tenant_namespace], `the id and the tenant namespace of ${slug}`).toEqual([expect.stringMatching(/./), slug])
  return { id: v.org_tenant_id ?? '', namespace: v.tenant_namespace ?? '' }
}

/** Waits until an Organization is done, at most 30 minutes, and reads its marks on its namespace. */
export async function organizationDone(page: Page, region: Region, slug: string, id: string): Promise<void> {
  const state = await until(`the Organization ${slug} done or failed`, async () => {
    const r = await page.request.get(consoleURL(`/api/v1/organizations/${encodeURIComponent(id)}`), { headers: { Accept: 'application/json' }, timeout: 120_000 })
    if (r.status() !== 200) return null
    const v = (await r.json()) as { state?: string; last_error?: string }
    return v.state === 'done' || v.state === 'failed' ? v : null
  }, 30 * 60_000, 10_000)
  expect(state, `the Organization ${slug}`).toMatchObject({ state: 'done' })
  expect((await kubectl(region, ['get', 'namespace', slug, '-o', 'jsonpath={.metadata.labels.openova\\.io/organization} {.metadata.labels.openova\\.io/tier}'])).trim(),
    `the Organization and the tier of the namespace ${slug}`).toBe(`${slug} org`)
}

/** How long a removal is waited for; the self-test sets GATE_REMOVAL_SECONDS. */
export const removalMs = (usual: number) => Number(process.env.GATE_REMOVAL_SECONDS) * 1_000 || usual

/**
 * Removes Organizations the checks created (own-organization.ts): what a check wrote into the namespace (its grants and
 * targets, and the policies and releases of its label), then the Organization through the console API, asked again until
 * nothing of it is left in either region or waitMs has passed. The answer has one line per Organization that is left.
 */
export async function settleOrganizations(api: Pick<Page, 'request'>, slugs: string[], waitMs: number): Promise<string[]> {
  const end = Date.now() + waitMs
  const said = new Map<string, string>()
  const tried = (slug: string, fn: () => Promise<unknown>) =>
    fn().then(() => true, (e: unknown) => { said.set(slug, String(e).split('\n')[0]); return false })
  for (const slug of slugs) {
    const own = ownerOf(slug)
    if (own === null) throw new Error(`${slug} is not the name of an Organization a check created`)
    const remove = (...what: string[]) => kubectl('a', ['--as=system:serviceaccount:flux-system:kustomize-controller', '-n', slug, 'delete', ...what, '--ignore-not-found', '--wait=false'])
    await tried(slug, () => remove('accessgrants,accesstargets', '--all'))
    await tried(slug, () => remove('ciliumnetworkpolicies,helmreleases', '-l', OWNERS[own.owner]))
  }
  let waiting = slugs.map((slug) => ({ slug, left: ['not looked for yet'] }))
  for (;;) {
    for (const o of waiting) {
      // One that was asked for and has no object yet is gone only when the console took its removal.
      const taken = await tried(o.slug, () => deleteOrg(api, o.slug))
      await tried(o.slug, async () => {
        o.left = await leftOf(o.slug)
        if (o.left.length === 0 && !taken) o.left = ['the console did not take its removal']
      })
    }
    waiting = waiting.filter((o) => o.left.length > 0)
    if (waiting.length === 0 || Date.now() > end) break
    await new Promise((r) => setTimeout(r, 10_000))
  }
  return waiting.map((o) => `the Organization ${o.slug}: ${o.left.join(', ')}${said.has(o.slug) ? ` (${said.get(o.slug)})` : ''}`)
}

/**
 * The test of a check that creates Organizations: it hands each name to removeAtEnd before it asks for the Organization.
 * The removal is the fixture's teardown with a time limit of its own, so that it also runs, whole, after a test that
 * failed or hit its limit. What is left is one line each in the log, and fails a test that had passed.
 */
export const test = base.extend<{ removeAtEnd: (slug: string) => void }>({
  removeAtEnd: [async ({ playwright }, provide, info) => {
    const slugs: string[] = []
    await provide((slug) => { slugs.push(slug) })
    if (slugs.length === 0) return
    const request = await playwright.request.newContext({ storageState: stateOf('run') })
    try {
      const left = await settleOrganizations({ request }, slugs, removalMs(14 * 60_000))
      for (const line of left) console.log(`LEFT BEHIND: ${line}`)
      if (info.status === info.expectedStatus) expect(left, 'what the check could not delete').toEqual([])
    } finally {
      await request.dispose()
    }
  }, { timeout: 25 * 60_000 }],
})

/**
 * The database of a check, for a wait: whether its release is Ready, its ready instances, and the Jobs of its OpenBao
 * binder that succeeded; ['True', '1', '1'] when it can be used. The engine makes the release first and the operator
 * the cluster after it, so an object that is not there yet reads as an empty field; any other error throws.
 */
export async function databaseReady(region: Region, ns: string, cluster: string): Promise<string[]> {
  const get = async (path: string, ...what: string[]) =>
    (await kubectl(region, ['-n', ns, 'get', ...what, '--ignore-not-found', '-o', `jsonpath={${path}}`])).trim()
  return [
    await get('.status.conditions[?(@.type=="Ready")].status', 'helmrelease', cluster),
    await get('.status.readyInstances', 'clusters.postgresql.cnpg.io', cluster),
    await get('.items[*].status.succeeded', 'jobs', '-l', `secrets.openova.io/db-cluster=${cluster}`),
  ]
}

/** The fixtures of gate check ACC-<CHECK> (check: g16 or g06): the pod a session enters (a writable /tmp), a
 * target of kind pod that selects it, and a grant of the person, approved by another. */
export function fixtures(check: string, ns: string, subject: string, image: string, now: Date) {
  const id = `ACC-${check.toUpperCase()}`
  const at = (minutes: number) => new Date(now.getTime() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const meta = (name: string) => ({ name, namespace: ns, labels: { 'app.kubernetes.io/name': `acc-${check}` } })
  const hardened = { allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: { drop: ['ALL'] } }
  return {
    pod: { apiVersion: 'v1', kind: 'Pod', metadata: meta(`acc-${check}`), spec: {
      automountServiceAccountToken: false, securityContext: { runAsNonRoot: true, runAsUser: 10001, seccompProfile: { type: 'RuntimeDefault' } },
      containers: [{ name: 'main', image, command: ['sleep', '1200'], securityContext: hardened, volumeMounts: [{ name: 'tmp', mountPath: '/tmp' }],
        resources: { requests: { cpu: '10m', memory: '16Mi' }, limits: { memory: '64Mi' } } }],
      volumes: [{ name: 'tmp', emptyDir: {} }] } },
    target: { apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessTarget', metadata: meta(`${check}-shell`), spec: {
      kind: 'pod', displayName: `Gate check ${id}`, pod: { selector: { 'app.kubernetes.io/name': `acc-${check}` } },
      policy: { approval: { required: true, count: 1 }, maxDuration: '1h' } } },
    grant: { apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant', metadata: meta(check), spec: {
      targetRef: { name: `${check}-shell` }, subject: { email: subject }, reason: `Gate check ${id}, a pod session from the browser`,
      window: { notBefore: at(-1), notAfter: at(30) }, approvals: [{ by: `acc-${check}-approver@example.org`, at: at(-1) }] } },
  }
}
