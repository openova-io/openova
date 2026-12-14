// Gate check ACC-G26, a session to a machine the platform built, named by ssh.machineRef (ACC-245), in the primary
// region and the namespace of the platform's Machines, catalyst-infra. The check takes the first Machine there, by
// name, of class virtual-machine that is Active with an IPv4 primary address, and offers it the access login gate.
// A target that names its machine by both host and machineRef is refused by the API server; one that names a Machine
// which does not exist is not Ready (MachineResolved False, MachineNotFound) and records no machine. The target that
// names the Machine is Ready with its OpenBao role and records the Machine's name and primary address in
// status.machine; the access controller may get Machines there and may not patch, update or delete one. A grant for
// gate, opened from /connect, logs in at that address: the session's own policy reaches the address alone, on port
// 22, its pod mounts its credential from the CSI driver and no Secret, and the typed command prints the login and
// finds no authorized_keys file in its home, so the login was by certificate. The end closes the session and removes
// its pod, and a second member of sovereign-admins reads the command's output in the sealed typescript stream.
//
// What a pass needs beyond this story: a virtual machine of catalyst-infra built by the virtual-machine unit module
// with the region's SSH authority in ssh_ca_public_keys and gate in access_logins (the source of that value and the
// capability flag of the check are written after INF-110 and INF-420).

import { test, expect, consoleURL, hostURL, openHost, pressInCanvas, regionKubectl, typeIntoCanvas } from '../fixtures.ts'
import { apply, kubectl, read } from '../access/helpers.ts'

const REGION = 'a' // the controller runs in the primary region only (decision A21)
const NS = 'catalyst-infra' // the platform's Machines; a target names a Machine of its own namespace
const LOGIN = 'gate'
const FLUX = '--as=system:serviceaccount:flux-system:kustomize-controller'
const CONTROLLER = 'system:serviceaccount:guacamole:access-controller'
const IPV4 = /^(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(\.(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/

interface Machine { metadata?: { name?: string }; spec?: { class?: string }; status?: { phase?: string; primaryAddress?: string } }
interface Condition { type?: string; status?: string; reason?: string; message?: string }
interface Target { status?: { conditions?: Condition[]; openbaoRole?: string; machine?: { name?: string; address?: string } } }
interface Session { metadata?: { name?: string }; spec?: { grantRef?: { name?: string } } }
interface Volume { name?: string; secret?: unknown; csi?: { driver?: string; volumeAttributes?: Record<string, string> }; projected?: { sources?: Array<Record<string, unknown>> } }

test('ACC-G26 A session to a machine the platform built, named by ssh.machineRef: a target naming its machine twice is refused and one naming no Machine is not Ready, the target naming the Machine is Ready and records its name and address, the controller only gets Machines, and a session under a grant for gate logs in at that address alone by certificate with no stored key, its pod mounts no Secret, and its sealed recording holds the output', async ({ page, signIn }) => {
  test.setTimeout(12 * 60_000)
  // This folder is ACC-G26's alone (a check runs every spec of its folder); a rerun may overlap: each run has its own objects.
  const run = `g26${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}`
  const name = `acc-${run}`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const machines = (JSON.parse(await kubectl(REGION, ['-n', NS, 'get', 'machines.machines.openova.io', '-o', 'json'])) as { items?: Machine[] }).items ?? []
  const vm = machines
    .filter((m) => m.spec?.class === 'virtual-machine' && m.status?.phase === 'Active' && IPV4.test(m.status?.primaryAddress ?? ''))
    .sort((x, y) => (x.metadata?.name ?? '').localeCompare(y.metadata?.name ?? ''))[0]
  if (!vm) {
    throw new Error(`no Machine of ${NS} is an Active virtual machine with an IPv4 primary address; the Machines: ${
      machines.map((m) => `${m.metadata?.name} (${m.spec?.class}, ${m.status?.phase}, ${m.status?.primaryAddress || 'no address'})`).join(', ') || 'none'}`)
  }
  const machine = vm.metadata?.name ?? ''
  const address = vm.status?.primaryAddress ?? ''
  const target = (n: string, ssh: object) => ({ apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessTarget',
    metadata: { name: n, namespace: NS, labels: { 'app.kubernetes.io/name': 'acc-g26' } }, spec: {
      kind: 'ssh', displayName: 'Gate check ACC-G26', ssh: { principals: [LOGIN], ...ssh },
      policy: { approval: { required: true, count: 1 }, maxDuration: '1h', recording: { retentionDays: 1 } } } })
  const at = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const grant = { apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant',
    metadata: { name, namespace: NS, labels: { 'app.kubernetes.io/name': 'acc-g26' } }, spec: {
      targetRef: { name }, subject: { email: (me.email ?? '').toLowerCase() }, account: LOGIN,
      reason: 'Gate check ACC-G26, a session to a machine the platform built', window: { notBefore: at(-1), notAfter: at(30) },
      approvals: [{ by: 'acc-g26-approver@example.org', at: at(-1) }] } }
  const status = async (n: string) => ((await read(REGION, 'accesstarget', n, NS)) as Target | null)?.status
  const condition = (s: Target['status'], type: string) => {
    const c = s?.conditions?.find((x) => x.type === type)
    return { status: c?.status, reason: c?.reason }
  }
  try {
    await expect(apply(REGION, [target(`${name}-both`, { host: address, machineRef: { name: machine } })], true),
      'a target that names its machine by host and by machineRef').rejects.toThrow(/exactly one of host and machineRef/)
    await apply(REGION, [target(`${name}-none`, { machineRef: { name: `${name}-absent` } })], true)
    await expect.poll(async () => {
      const s = await status(`${name}-none`)
      return [condition(s, 'MachineResolved'), condition(s, 'Ready'), s?.machine ?? null]
    }, { message: 'a target that names a Machine which does not exist', timeout: 120_000 })
      .toEqual([{ status: 'False', reason: 'MachineNotFound' }, { status: 'False', reason: 'MachineNotFound' }, null])

    await apply(REGION, [target(name, { machineRef: { name: machine } })], true)
    await expect.poll(async () => condition(await status(name), 'Ready'), { message: 'the target that names the Machine', timeout: 120_000 })
      .toEqual({ status: 'True', reason: 'Present' })
    const s = await status(name)
    expect([s?.machine, s?.openbaoRole, s?.conditions?.find((c) => c.type === 'MachineResolved')], 'the target: its machine, its role, its condition').toEqual([
      { name: machine, address }, `acc.${NS}.${name}`,
      expect.objectContaining({ status: 'True', reason: 'Resolved', message: `Machine ${NS}/${machine} is reached at ${address}` })])
    const may = async (verb: string) => (await regionKubectl(REGION, ['auth', 'can-i', verb, 'machines.machines.openova.io', '-n', NS, `--as=${CONTROLLER}`])).stdout.trim()
    expect([await may('get'), await may('patch'), await may('update'), await may('delete')], 'the access controller on Machines: get, patch, update, delete')
      .toEqual(['yes', 'no', 'no', 'no'])

    await apply(REGION, [grant], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', name, NS))?.status?.phase, { message: 'the grant for gate', timeout: 60_000 }).toBe('Active')
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${NS}&grant=${name}`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    const sessions = (JSON.parse(await kubectl(REGION, ['-n', NS, 'get', 'accesssessions', '-o', 'json'])) as { items?: Session[] }).items ?? []
    const mine = sessions.filter((x) => x.spec?.grantRef?.name === name)
    expect(mine, 'the sessions under the grant').toHaveLength(1)
    const session = mine[0]?.metadata?.name ?? ''
    const uid = (await read(REGION, 'accesssession', session, NS))?.metadata?.uid ?? ''
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    // The session's own policy, the whole object the controller wrote: its pod alone, the controller's port 8081,
    // and the Machine's address alone, on port 22.
    const policy = (await read(REGION, 'ciliumnetworkpolicy', `access-${uid}`, NS)) as unknown as { spec?: unknown } | null
    expect(policy?.spec, "the session's own policy, written by the controller").toEqual({
      endpointSelector: { matchLabels: { 'access.openova.io/session-uid': uid } },
      egress: [
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': 'guacamole', 'app.kubernetes.io/name': 'access-controller' } }],
          toPorts: [{ ports: [{ port: '8081', protocol: 'TCP' }] }] },
        { toCIDR: [`${address}/32`], toPorts: [{ ports: [{ port: '22', protocol: 'TCP' }] }] },
      ] })
    const volumes = (JSON.parse(await kubectl(REGION, ['-n', NS, 'get', 'pod', `access-${uid}`, '-o', 'json'])) as { spec?: { volumes?: Volume[] } }).spec?.volumes ?? []
    expect(volumes.map((v) => v.name), 'the volumes of the session pod').toEqual(['rec', 'tmp', 'creds', 'config'])
    expect(volumes.filter((v) => v.secret !== undefined || (v.projected?.sources ?? []).some((p) => 'secret' in p)).map((v) => v.name),
      'the volumes of the session pod that mount a Secret').toEqual([])
    expect(volumes.find((v) => v.name === 'creds')?.csi, 'the credential volume').toEqual({
      driver: 'secrets-store.csi.k8s.io', readOnly: true, volumeAttributes: { secretProviderClass: `access-${uid}` } })
    const spc = JSON.parse(await kubectl(REGION, ['-n', NS, 'get', 'secretproviderclasses.secrets-store.csi.x-k8s.io', `access-${uid}`, '-o', 'json'])) as { spec?: { secretObjects?: unknown } }
    expect(spc.spec?.secretObjects, 'a Secret the credential class would write').toBeUndefined()
    await typeIntoCanvas(gate.locator('#display'),
      `echo ${run}-$((6*7)) $(id -un) $(test -e ~/.ssh/authorized_keys && echo stored-key || echo no-stored-key)`)
    await pressInCanvas(gate.locator('#display'), 'Enter')
    // A machine has no exec to read the effect from (acc-g02 reads its file in the pod): a grace for the output to
    // reach the recording before the end. A short one fails the check below; it never passes it.
    await gate.waitForTimeout(5_000)
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', session, NS))?.status, { message: 'the session', timeout: 60_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'user' })
    await expect.poll(async () => read(REGION, 'pod', `access-${uid}`, NS), { message: 'the session pod', timeout: 60_000 }).toBeNull()
    await expect.poll(async () => (await read(REGION, 'accesssession', session, NS))?.status?.recording?.state,
      { message: 'the recording of the session', timeout: 180_000 }).toBe('sealed')
    // A second member of sovereign-admins, a reviewer of the recording: the output of the typed command, which the
    // typed line itself does not hold ($((6*7)) is 42 only once the machine's shell ran it).
    const second = await signIn('second')
    const route = (path = '') => hostURL('guacamole', `/api/v1/recordings/${uid}${path}`)
    const manifest = await second.request.get(route())
    expect(manifest.status(), 'the manifest route, for the reviewer').toBe(200)
    const m = (await manifest.json()) as { sessionUID?: string; streams?: Array<{ name: string; bytes: number }> }
    const streams = m.streams ?? []
    const typescript = streams.find((x) => /^typescript-\d+$/.test(x.name))
    expect(m.sessionUID, 'the verified manifest: its session').toBe(uid)
    expect(typescript, `a typescript stream among ${streams.map((x) => x.name).join(', ')}`).toBeDefined()
    const bytes = await second.request.get(route(`/streams/${typescript?.name ?? ''}`))
    expect(bytes.status(), 'the typescript stream, for the reviewer').toBe(200)
    const body = await bytes.body()
    expect([body.length, body.toString('utf8').includes(`${run}-42 ${LOGIN} no-stored-key`)],
      'its bytes: as many as the manifest says, the output of the typed command (the marker, the login, no stored key) among them')
      .toEqual([typescript?.bytes, true])
  } finally {
    await kubectl(REGION, [FLUX, '-n', NS, 'delete', 'accessgrant', name, '--wait=false', '--ignore-not-found'])
    await kubectl(REGION, [FLUX, '-n', NS, 'delete', 'accesstarget', name, `${name}-none`, `${name}-both`, '--wait=false', '--ignore-not-found'])
  }
})
