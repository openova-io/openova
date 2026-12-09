/**
 * e2e/gate/access/helpers.ts — what the specifications of gate checks ACC-G16 (ACC-107) and ACC-G06 (ACC-111,
 * folder e2e/gate/access-recording) share: apply a fixture (as the Flux account, the one writer of targets and
 * grants) and read an object as JSON. Each helper fails with kubectl's own message; none turns a missing object
 * into an answer.
 */

import { mkdtempSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { regionKubectl, type Region } from '../fixtures.ts'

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
