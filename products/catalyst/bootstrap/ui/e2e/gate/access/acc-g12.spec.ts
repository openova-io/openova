// Gate check ACC-G12, an RDP session that checks out one directory account (ACC-222), in the primary region and the
// one namespace of the check, acc-g12. The fixture (tests/acceptance/sovereign/fixtures/access/rdp-target.yaml) runs a Samba AD
// domain controller of domain G12 with the accounts acc-g12-a and acc-g12-b, and beside it a FreeRDP shadow server
// that accepts NLA alone and checks each logon against the NT hashes of a file the check writes from the domain
// controller's own hashes of both accounts. The session pod receives the account's name and password as two files,
// two objects of one OpenBao path and method (ldap/library/<set>/check-out, PUT); the logon passes only when both
// are of ONE account, so a session that draws its image is the live proof that the CSI provider checked the account
// out once for the two objects; a name of one account with the password of the other is refused and draws nothing.
// The check also proves: a grant that names an account is Invalid (the library chooses), no instruction of the
// session's stream opens a file system (the drive stays off), and the end returns the account, which OpenBao proves by
// rotating its password: after the end the session's account (status.credentialID) has a new hash on the domain
// controller and the other account keeps its own.
//
// What a pass needs beyond this story: the plugin secrets-ldap registered and mounted at ldap (platform/openbao);
// ldap/config, which belongs to the sovereign-admin and which the check does not write, set once to
// ldaps://acc-g12-machine.acc-g12.svc.cluster.local:636 with the bind DN, password and certificate of the domain
// controller image, which are the same in every run (the namespace is fixed for that reason, and a run removes what
// an earlier one left in it before it starts; runs are serial, since two at once share acc-g12 and the second deletes
// the first one's namespace); OpenBao's egress to acc-g12 on 636; and the
// two images, named by ACC_G12_DC_IMAGE and ACC_G12_RDP_IMAGE (built as in the spike record ACC-221, not yet
// published).
//
// The accounts a namespace may lend are on the list access.rdp.accounts (slot 52 passes it from ConfigMap
// flux-system/bp-guacamole-rdp-accounts): with acc-g12's entry removed the target is refused with no set, with both
// accounts listed it is Ready; other entries stay as they were, and the end removes acc-g12's entry again.

import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { JSON_SCHEMA, dump, load } from 'js-yaml'
import { test, expect, consoleURL, openHost, regionKubectl } from '../fixtures.ts'
import { apply, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only (decision A21)
const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../../../../../..')
const FIXTURE = join(REPO_ROOT, 'tests/acceptance/sovereign/fixtures/access/rdp-target.yaml')
const FLUX = '--as=system:serviceaccount:flux-system:kustomize-controller'
const MACHINE = 'acc-g12-machine'
const ACCOUNTS = ['acc-g12-a', 'acc-g12-b']
const LIST = 'bp-guacamole-rdp-accounts' // flux-system, key values.yaml
type Accounts = Record<string, string[]>

/** The image an environment variable names; the check fails on an unset one rather than skip. */
const image = (name: string) => {
  const v = process.env[name] ?? ''
  if (!/^[a-z0-9.-]+(:\d+)?\/\S+$/.test(v)) throw new Error(`${name} names no image of the fixture: "${v}"`)
  return v
}

/** The opcodes of the Guacamole instructions of a frame: each element is LENGTH.VALUE in code points, followed by
 * ',' or, after the last element of an instruction, ';'; the first element of an instruction is its opcode. */
const opcodes = (frame: string) => {
  const cs = Array.from(frame)
  const out: string[] = []
  let i = 0
  let first = true
  while (i < cs.length) {
    let dot = i
    while (dot < cs.length && cs[dot] !== '.') dot++
    const n = Number(cs.slice(i, dot).join(''))
    if (dot >= cs.length || !Number.isInteger(n) || n < 0) throw new Error(`not a Guacamole instruction at ${i}: ${frame.slice(0, 80)}`)
    if (first) out.push(cs.slice(dot + 1, dot + 1 + n).join(''))
    const end = cs[dot + 1 + n]
    first = end === ';'
    i = dot + 2 + n
  }
  return out
}

test('ACC-G12 An RDP session that checks out one directory account: the target of kind rdp is refused with no library set while its accounts are not on its namespace\'s list and Ready with its set and finalizer once they are, a grant that names an account is Invalid, a session logs on with NLA as the name and password of one account of the library and draws its image, no instruction of its stream opens a file system, its policy reaches the machine on 3389, and the end returns the account, whose password OpenBao rotates while the other account keeps its own', async ({ page }) => {
  // Above the sum of the named waits below (about 56 minutes), so a named wait, not this limit, ends a failing run.
  test.setTimeout(60 * 60_000)
  // One namespace for every run: ldap/config names the domain controller by its address in it.
  const ns = 'acc-g12'
  const host = `${MACHINE}.${ns}.svc.cluster.local`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const dir = mkdtempSync(join(tmpdir(), 'acc-g12-'))
  const file = join(dir, 'rdp-target.yaml')
  const vars: Record<string, string> = { NAMESPACE: ns, DC_IMAGE: image('ACC_G12_DC_IMAGE'), RDP_IMAGE: image('ACC_G12_RDP_IMAGE') }
  writeFileSync(file, readFileSync(FIXTURE, 'utf8').replace(/\$\{([A-Z_]+)\}/g, (_, k: string) => {
    if (!(k in vars)) throw new Error(`the fixture names \${${k}}, which the check does not fill in`)
    return vars[k] ?? ''
  }))
  const at = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const grant = (name: string, account: string) => ({ apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant',
    metadata: { name, namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g12' } }, spec: {
      targetRef: { name: 'g12-rdp' }, subject: { email: (me.email ?? '').toLowerCase() }, ...(account ? { account } : {}),
      reason: 'Gate check ACC-G12, an RDP session that checks out one directory account', window: { notBefore: at(-1), notAfter: at(45) },
      approvals: [{ by: 'acc-g12-approver@example.org', at: at(-1) }] } })
  const jsonpath = async (kind: string, name: string, path: string) =>
    (await kubectl(REGION, ['-n', ns, 'get', kind, name, '-o', `jsonpath={${path}}`])).trim()
  // The domain controller's own NT hash of an account (unicodePwd, base64 of 16 bytes), read from its local database.
  const ntHash = async (account: string) => {
    const out = await kubectl(REGION, ['-n', ns, 'exec', MACHINE, '-c', 'dc', '--', 'samba-tool', 'user', 'getpassword', account, '--attributes=unicodePwd'])
    return Buffer.from(/^unicodePwd:: (\S+)$/m.exec(out)?.[1] ?? '', 'base64').toString('hex')
  }
  const hashes = async () => Promise.all(ACCOUNTS.map(ntHash))
  // Sets (accounts) or removes (null) this namespace's entry of the list, keeps every other entry, and asks Flux to
  // render it now; listed() reads the copy the chart renders for the controller (ConfigMap guacamole/access-rdp-accounts).
  const setList = async (accounts: string[] | null) => {
    const r = await regionKubectl(REGION, ['-n', 'flux-system', 'get', 'configmap', LIST, '-o', 'json'])
    if (r.code !== 0 && !/NotFound|not found/.test(r.stderr)) throw new Error(`kubectl get configmap ${LIST}: ${r.stderr.trim()}`)
    const data = r.code === 0 ? (JSON.parse(r.stdout) as { data?: Record<string, string> }).data : undefined
    type Values = { access?: { rdp?: { accounts?: Accounts } } }
    const values = (load(data?.['values.yaml'] ?? '{}', { schema: JSON_SCHEMA }) ?? {}) as Values
    const all: Accounts = { ...(values.access?.rdp?.accounts ?? {}) }
    if (accounts) all[ns] = accounts
    else delete all[ns]
    values.access = { ...values.access, rdp: { ...values.access?.rdp, accounts: all } }
    const f = join(dir, 'list.json')
    writeFileSync(f, JSON.stringify({ apiVersion: 'v1', kind: 'ConfigMap', metadata: { name: LIST, namespace: 'flux-system' },
      data: { ...data, 'values.yaml': dump(values) } }))
    await kubectl(REGION, ['apply', '--server-side', '--force-conflicts', '--field-manager=acc-g12', '-f', f])
    await kubectl(REGION, ['-n', 'flux-system', 'annotate', '--overwrite', 'helmreleases.helm.toolkit.fluxcd.io', 'bp-guacamole',
      `reconcile.fluxcd.io/requestedAt=${new Date().toISOString()}`])
  }
  const listed = async () => {
    const out = await kubectl(REGION, ['-n', 'guacamole', 'get', 'configmap', 'access-rdp-accounts', '-o', 'jsonpath={.data.accounts\\.yaml}'])
    return ((load(out || '{}', { schema: JSON_SCHEMA }) ?? {}) as Accounts)[ns] ?? null
  }
  const refusal = async () => [await jsonpath('accesstarget', 'g12-rdp', '.status.conditions[?(@.type=="Ready")].reason'),
    await jsonpath('accesstarget', 'g12-rdp', '.status.openbaoRole')]
  // A run cut short leaves the namespace behind; it goes, its target's set with it, before this run makes its own.
  await kubectl(REGION, ['delete', 'namespace', ns, '--ignore-not-found', '--wait=true', '--timeout=600s'])
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await kubectl(REGION, [FLUX, 'label', 'namespace', ns, 'openova.io/tier=org'])
    await setList(null)
    await kubectl(REGION, ['apply', '--server-side', '--field-manager=acc-g12', '-l', 'acc-g12/part=machine', '-f', file])
    await expect.poll(async () => jsonpath('pod', MACHINE, '.status.conditions[?(@.type=="Ready")].status'),
      { message: 'the machine Ready', timeout: 600_000 }).toBe('True')
    await expect.poll(listed, { message: "acc-g12's entry gone from the controller's list", timeout: 300_000 }).toBeNull()
    await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g12', '-l', 'acc-g12/part=target', '-f', file])
    await expect.poll(refusal, { message: 'the target refused, its accounts not on the list, with no library set', timeout: 300_000 })
      .toEqual(['AccountNotAllowed', ''])
    await setList(ACCOUNTS)
    await expect.poll(listed, { message: "acc-g12's entry on the controller's list", timeout: 300_000 }).toEqual(ACCOUNTS)
    await expect.poll(async () => [
      (await read(REGION, 'accesstarget', 'g12-rdp', ns))?.status?.conditions?.find((c) => c.type === 'Ready')?.status,
      await jsonpath('accesstarget', 'g12-rdp', '.status.openbaoRole'),
    ], { message: 'the target Ready with its library set', timeout: 300_000 }).toEqual(['True', `acc.${ns}.g12-rdp`])
    expect(await jsonpath('accesstarget', 'g12-rdp', '.metadata.finalizers'), 'the finalizer that holds the target until its set is removed')
      .toContain('access.openova.io/ldap-library')
    await apply(REGION, [grant('g12-named', ACCOUNTS[0] ?? '')], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g12-named', ns))?.status, { message: 'a grant that names an account', timeout: 60_000 })
      .toMatchObject({ phase: 'Invalid', reason: 'AccountNotAllowed' })
    await apply(REGION, [grant('g12', '')], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g12', ns))?.status?.phase, { message: 'the grant', timeout: 60_000 }).toBe('Active')

    // The logon file of the machine: both accounts, each with the hash the directory holds after the set was made
    // (a check-out returns the password stored since the last check-in and does not change it).
    const before = await hashes()
    for (const [i, h] of before.entries()) expect(h, `the NT hash of ${ACCOUNTS[i]} on the domain controller`).toMatch(/^[0-9a-f]{32}$/)
    expect(before[0], 'the two accounts have passwords of their own').not.toBe(before[1])
    const sam = join(dir, 'SAM')
    writeFileSync(sam, ACCOUNTS.map((a, i) => `${a}:G12::${before[i]}:::\n`).join(''), { mode: 0o600 })
    try {
      await kubectl(REGION, ['-n', ns, 'cp', '-c', 'dc', sam, `${MACHINE}:/sam/SAM`])
    } finally {
      rmSync(sam)
    }

    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g12`)
    const ops: string[] = []
    gate.on('websocket', (ws) => ws.on('framereceived', ({ payload }) => { ops.push(...opcodes(String(payload))) }))
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    await expect.poll(() => ops.filter((o) => o === 'img' || o === 'png').length,
      { message: 'image instructions of the desktop: the NLA logon passed with the name and password of one account', timeout: 60_000 })
      .toBeGreaterThan(0)
    expect(ops.filter((o) => o === 'error'), 'error instructions of the stream (a refused logon)').toEqual([])
    expect(ops.filter((o) => o === 'filesystem'), 'instructions that open a file system').toEqual([])

    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ').filter((n) => n !== '')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0] ?? ''
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? ''
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    expect(await jsonpath('accesssession', name, '.spec.account'), 'the session names no account').toBe('')
    // The account the library lent the session, as its pod reported it from the user name file.
    const lent = async () => jsonpath('accesssession', name, '.status.credentialID')
    await expect.poll(lent, { message: "the session's account (status.credentialID), one account of the library", timeout: 30_000 })
      .toMatch(new RegExp(`^(${ACCOUNTS.join('|')})$`))
    const account = await lent()
    const policy = (await read(REGION, 'ciliumnetworkpolicy', `access-${uid}`, ns)) as unknown as { spec?: { egress?: unknown[] } } | null
    expect(policy?.spec?.egress, "the session's own policy reaches the machine on 3389").toContainEqual(
      { toFQDNs: [{ matchName: host }], toPorts: [{ ports: [{ port: '3389', protocol: 'TCP' }] }] })
    expect(await hashes(), 'the passwords while the account is checked out').toEqual(before)

    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status, { message: 'the session', timeout: 60_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'user' })
    await expect.poll(async () => read(REGION, 'pod', `access-${uid}`, ns), { message: 'the session pod', timeout: 60_000 }).toBeNull()
    // The end revokes the session's OpenBao login, which checks the account in; the check-in rotates its password.
    await expect.poll(async () => (await hashes()).map((h, i) => (h === before[i] ? 'kept' : 'rotated')),
      { message: `the accounts after the end: ${account}, the session's, returned and rotated, the other untouched`, timeout: 180_000 })
      .toEqual(ACCOUNTS.map((a) => (a === account ? 'rotated' : 'kept')))

    await kubectl(REGION, [FLUX, '-n', ns, 'delete', 'accesstarget', 'g12-rdp', '--wait=false'])
    await expect.poll(async () => read(REGION, 'accesstarget', 'g12-rdp', ns), { message: 'the target, once its set is removed', timeout: 120_000 }).toBeNull()
  } finally {
    try {
      await setList(null)
    } finally {
      rmSync(dir, { recursive: true, force: true })
      await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
    }
  }
})
