// Gate check ACC-G07, an SSH session with a signed certificate (ACC-131), in the primary region and a namespace
// of its own. A machine (tests/acceptance/sovereign/fixtures/access/ssh-target.yaml) trusts the region's SSH
// authority and lets in the account gate alone; its target of kind ssh offers gate and ops. The target is Ready
// with its OpenBao role; a grant for an account the target does not offer is Invalid; a grant for gate, opened
// from /connect, logs in with a certificate whose key id is the session's UID, that names gate alone, lasts five
// minutes, forwards nothing and is signed by the authority; the end closes the session and removes its pod, and
// the target, deleted, goes once its role is removed.

import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { test, expect, consoleURL, openHost, pressInCanvas, typeIntoCanvas } from '../fixtures.ts'
import { apply, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only (decision A21)
const IMAGE = 'harbor.openova.io/proxy-dockerhub/linuxserver/openssh-server:10.3_p1-r2-ls246'
const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../../../../../..')
const FIXTURE = join(REPO_ROOT, 'tests/acceptance/sovereign/fixtures/access/ssh-target.yaml')
const FLUX = '--as=system:serviceaccount:flux-system:kustomize-controller'
const CERT_TYPE = 'ssh-ed25519-cert-v01@openssh.com'

/** What the check reads of an OpenSSH user certificate (the certkeys format of OpenSSH). */
interface Cert {
  blobType: string
  certType: number
  keyId: string
  principals: string[]
  validAfter: number
  validBefore: number
  criticalOptions: string[]
  extensions: string[]
  signatureKey: Buffer
}

/** Parses the publickey line of the file ExposeAuthInfo writes: "publickey <type> <base64 certificate>". */
function parseCert(auth: string): Cert {
  const line = auth.split('\n').find((l) => l.startsWith('publickey '))
  if (!line) throw new Error(`no publickey line in the authentication record: ${JSON.stringify(auth)}`)
  const [, type, b64] = line.trim().split(/\s+/)
  if (type !== CERT_TYPE) throw new Error(`the login used a ${type}, not a ${CERT_TYPE}`)
  const b = Buffer.from(b64 ?? '', 'base64')
  let at = 0
  const u32 = () => { const v = b.readUInt32BE(at); at += 4; return v }
  const u64 = () => { const v = Number(b.readBigUInt64BE(at)); at += 8; return v }
  const str = () => {
    const n = u32()
    if (at + n > b.length) throw new Error(`the certificate ends at byte ${b.length}, a field runs to ${at + n}`)
    const v = b.subarray(at, at + n)
    at += n
    return v
  }
  const list = (packed: Buffer) => {
    const out: string[] = []
    for (let i = 0; i < packed.length;) {
      const n = packed.readUInt32BE(i)
      out.push(packed.subarray(i + 4, i + 4 + n).toString())
      i += 4 + n
    }
    return out
  }
  const names = (packed: Buffer) => list(packed).filter((_, i) => i % 2 === 0) // name, data, name, data …
  const blobType = str().toString()
  str() // nonce
  str() // the session's ed25519 public key
  u64() // serial
  const certType = u32()
  const keyId = str().toString()
  const principals = list(str())
  const validAfter = u64()
  const validBefore = u64()
  const criticalOptions = names(str())
  const extensions = names(str())
  str() // reserved
  return { blobType, certType, keyId, principals, validAfter, validBefore, criticalOptions, extensions, signatureKey: str() }
}

test('ACC-G07 An SSH session with a signed certificate: the target of kind ssh is Ready with its OpenBao role, a grant for an account it does not offer is Invalid, a session under a grant for gate logs in with a five-minute certificate for gate alone whose key id is the session UID, signed by the region authority and without forwarding, the end closes it and removes its pod, and the deleted target goes once its role is removed', async ({ page }) => {
  test.setTimeout(10 * 60_000)
  const started = Math.floor(Date.now() / 1000)
  const run = `g07${Date.now().toString(36)}`
  const ns = `acc-g07-${run}`
  const host = `acc-g07-sshd.${ns}.svc.cluster.local`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const ca = (await kubectl(REGION, ['-n', 'openbao', 'exec', 'openbao-0', '-c', 'openbao', '--',
    'wget', '-qO-', '-T', '20', 'http://127.0.0.1:8200/v1/ssh/public_key'])).trim()
  expect(ca, 'the region SSH authority (GET /v1/ssh/public_key)').toMatch(/^ssh-[a-z0-9-]+ [A-Za-z0-9+/=]+/)
  const fill = (hostKey: string) => {
    const file = join(mkdtempSync(join(tmpdir(), 'acc-g07-')), 'ssh-target.yaml')
    const vars: Record<string, string> = { NAMESPACE: ns, IMAGE, CA: ca, HOST_KEY: hostKey }
    writeFileSync(file, readFileSync(FIXTURE, 'utf8').replace(/\$\{([A-Z_]+)\}/g, (_, k: string) => {
      if (!(k in vars)) throw new Error(`the fixture names \${${k}}, which the check does not fill in`)
      return vars[k] ?? ''
    }))
    return file
  }
  const at = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const grant = (name: string, account: string) => ({ apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant',
    metadata: { name, namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g07' } }, spec: {
      targetRef: { name: 'g07-ssh' }, subject: { email: (me.email ?? '').toLowerCase() }, account,
      reason: 'Gate check ACC-G07, an SSH session with a signed certificate', window: { notBefore: at(-1), notAfter: at(30) },
      approvals: [{ by: 'acc-g07-approver@example.org', at: at(-1) }] } })
  const jsonpath = async (kind: string, name: string, path: string) =>
    (await kubectl(REGION, ['-n', ns, 'get', kind, name, '-o', `jsonpath={${path}}`])).trim()
  // The target's role read in OpenBao by the config reconciler's identity (service account openbao-config, role
  // openbao-config-admin, which reads ssh/roles/*): the role's JSON while it stands, wget's 404 once it is gone.
  const role = async () => {
    const jwt = (await kubectl(REGION, ['-n', 'openbao', 'create', 'token', 'openbao-config', '--duration', '10m', '--audience', 'openbao'])).trim()
    return (await kubectl(REGION, ['-n', 'openbao', 'exec', 'openbao-0', '-c', 'openbao', '--', 'sh', '-c',
      't=$(wget -q -O- -T 20 --post-data "{\\"role\\":\\"openbao-config-admin\\",\\"jwt\\":\\"$1\\"}" http://127.0.0.1:8200/v1/auth/kubernetes/login | sed -n \'s/.*"client_token":"\\([^"]*\\)".*/\\1/p\'); ' +
      '[ -n "$t" ] || { echo "no login"; exit 1; }; wget -q -O- -T 20 --header "X-Vault-Token: $t" "http://127.0.0.1:8200/v1/ssh/roles/$2" 2>&1 || true',
      'sh', jwt, `acc.${ns}.g07-ssh`])).trim()
  }
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await kubectl(REGION, ['apply', '--server-side', '--field-manager=acc-g07', '-l', 'acc-g07/part=machine', '-f', fill('')])
    await expect.poll(async () => (await read(REGION, 'pod', 'acc-g07-sshd', ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True'),
      { message: 'the machine Ready', timeout: 180_000 }).toBe(true)
    const [keyType, keyBlob] = (await kubectl(REGION, ['-n', ns, 'exec', 'acc-g07-sshd', '-c', 'sshd', '--', 'cat', '/run/sshd/host_key.pub'])).trim().split(/\s+/)
    expect(keyType, 'the machine host key').toBe('ssh-ed25519')
    await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g07', '-l', 'acc-g07/part=target', '-f', fill(`[${host}]:2222 ${keyType} ${keyBlob}`)])
    await expect.poll(async () => [
      (await read(REGION, 'accesstarget', 'g07-ssh', ns))?.status?.conditions?.find((c) => c.type === 'Ready')?.status,
      await jsonpath('accesstarget', 'g07-ssh', '.status.openbaoRole'),
    ], { message: 'the target Ready with its OpenBao role', timeout: 120_000 }).toEqual(['True', `acc.${ns}.g07-ssh`])
    expect(await jsonpath('accesstarget', 'g07-ssh', '.metadata.finalizers'), 'the finalizer that holds the target until its role is removed').toContain('access.openova.io/ssh-role')
    expect(await role(), 'the role in OpenBao (GET /v1/ssh/roles/<role>)').toMatch(/"key_type":"ca"/)
    await apply(REGION, [grant('g07-root', 'root')], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g07-root', ns))?.status, { message: 'a grant for an account the target does not offer', timeout: 60_000 })
      .toMatchObject({ phase: 'Invalid', reason: 'AccountNotAllowed' })
    await apply(REGION, [grant('g07', 'gate')], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g07', ns))?.status?.phase, { message: 'the grant for gate', timeout: 60_000 }).toBe('Active')
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g07`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    await typeIntoCanvas(gate.locator('#display'), `echo ${run} > /tmp/acc-g07; cp "$SSH_USER_AUTH" /tmp/acc-g07-auth`)
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect.poll(async () => (await kubectl(REGION, ['-n', ns, 'exec', 'acc-g07-sshd', '-c', 'sshd', '--', 'cat', '/tmp/acc-g07'])).trim(),
      { message: 'the typed command ran on the machine', timeout: 60_000 }).toBe(run)
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0] ?? ''
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? ''
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    expect(await jsonpath('accesssession', name, '.spec.account'), 'the session account, from the grant').toBe('gate')
    expect((await read(REGION, 'accesssession', name, ns))?.status?.phase, 'the session, connected').toBe('Active')
    // The session's own policy, the whole object the controller wrote, read while the session is Active: its pod
    // alone, the controller's port 8081, and the machine by one host name, the target's, on the target's port alone,
    // with no endpoint selector and no entity. The fixture's own policy (acc-g07-session-to-sshd) admits the
    // machine's pod in the cluster, which no toFQDNs rule reaches.
    const policy = (await read(REGION, 'ciliumnetworkpolicy', `access-${uid}`, ns)) as unknown as { spec?: unknown } | null
    expect(policy?.spec, "the session's own policy, written by the controller").toEqual({
      endpointSelector: { matchLabels: { 'access.openova.io/session-uid': uid } },
      egress: [
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': 'guacamole', 'app.kubernetes.io/name': 'access-controller' } }],
          toPorts: [{ ports: [{ port: '8081', protocol: 'TCP' }] }] },
        { toFQDNs: [{ matchName: host }], toPorts: [{ ports: [{ port: '2222', protocol: 'TCP' }] }] },
      ] })
    const cert = parseCert(await kubectl(REGION, ['-n', ns, 'exec', 'acc-g07-sshd', '-c', 'sshd', '--', 'cat', '/tmp/acc-g07-auth']))
    const now = Math.floor(Date.now() / 1000)
    expect({ blobType: cert.blobType, certType: cert.certType, keyId: cert.keyId, principals: cert.principals,
      criticalOptions: cert.criticalOptions, extensions: cert.extensions }, 'the certificate the machine accepted').toEqual({
      blobType: CERT_TYPE, certType: 1, keyId: uid, principals: ['gate'], criticalOptions: [], extensions: ['permit-pty'] })
    expect(cert.validAfter, 'issued for this run').toBeGreaterThanOrEqual(started - 60)
    expect(cert.validBefore - cert.validAfter, 'the validity span: five minutes and the 30 seconds OpenBao backdates').toBeLessThanOrEqual(330)
    expect(cert.validBefore - now, 'valid at most five minutes from now').toBeLessThanOrEqual(300)
    expect(cert.signatureKey.equals(Buffer.from(ca.split(/\s+/)[1] ?? '', 'base64')), 'signed by the region SSH authority').toBe(true)
    const logs = await kubectl(REGION, ['-n', ns, 'logs', 'acc-g07-sshd', '-c', 'sshd'])
    expect(logs, 'the machine logged the certificate it accepted').toContain(`Accepted certificate ID "${uid}"`)
    expect(logs, 'the machine logged the login').toContain('Accepted publickey for gate')
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status, { message: 'the session', timeout: 60_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'user' })
    await expect.poll(async () => read(REGION, 'pod', `access-${uid}`, ns), { message: 'the session pod', timeout: 60_000 }).toBeNull()
    await kubectl(REGION, [FLUX, '-n', ns, 'delete', 'accesstarget', 'g07-ssh', '--wait=false'])
    await expect.poll(async () => read(REGION, 'accesstarget', 'g07-ssh', ns), { message: 'the deleted target, released once its role is removed', timeout: 120_000 }).toBeNull()
    expect(await role(), 'the role in OpenBao after the target went').toContain('404')
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
