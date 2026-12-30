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
import { consoleURL, expect, regionKubectl, type Region } from '../fixtures.ts'
import { deleteOrg, until } from '../organizations/lib.ts'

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

/**
 * Deletes what a check wrote into its Organization's namespace (its grants and targets, and the policies and releases
 * of selector) and then the Organization; the answer is what could not be deleted, so that a failing check keeps its
 * own error.
 */
export async function removeOrganization(page: Page, region: Region, slug: string, selector: string): Promise<string[]> {
  const left: string[] = []
  const tried = async (what: string, fn: () => Promise<unknown>) => { await fn().catch((e: unknown) => left.push(`${what}: ${String(e)}`)) }
  const remove = (...what: string[]) => kubectl(region, ['--as=system:serviceaccount:flux-system:kustomize-controller', '-n', slug, 'delete', ...what, '--ignore-not-found', '--wait=false'])
  await tried(`the grants and targets of ${slug}`, () => remove('accessgrants,accesstargets', '--all'))
  await tried(`the database of ${slug}`, () => remove('ciliumnetworkpolicies,helmreleases', '-l', selector))
  await tried(`the Organization ${slug}`, () => deleteOrg(page, slug))
  return left
}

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
