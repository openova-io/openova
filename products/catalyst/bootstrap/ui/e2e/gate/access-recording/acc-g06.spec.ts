// Gate check ACC-G06, a recording stored, sealed and immutable (ACC-111), in the primary region and a namespace of
// its own. A pod session under a grant, opened from the browser, typed into and ended (the steps of ACC-G16), with
// the target's recordings kept one day. Then the session's recording is sealed: a prefix of the session's UID and a
// manifest digest. The controller's own verify subcommand, run in its pod with its recording flags, finds it valid:
// the signature of the transit key, each stream's chunk count, bytes and chain. Its subcommand probe-locks, run the
// same way with the controller's own binding, tries to delete every version under the prefix: each delete is
// refused, and the recording is still valid after. Its own folder: every spec of a folder runs under each check
// whose implementation names it, and e2e/gate/access is that of the required checks ACC-G04 and ACC-G16.
// The second test (ACC-648) is the other half of the lock, which the removal of a recording after its keeping time
// rests on: the subcommand probe-lock-end stores objects of its own under a lock of one minute and shows that the
// store refuses to delete them before its end and deletes them after.

import { test, expect, consoleURL, openHost, pressInCanvas, regionKubectl, typeIntoCanvas } from '../fixtures.ts'
import { apply, fixtures, kubectl, read } from '../access/helpers.ts'

const REGION = 'a' // the controller runs in the primary region only (decision A21)
const IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20'
const CONTROLLER = ['-n', 'guacamole', 'exec', 'deploy/access-controller', '-c', 'controller', '--', '/access-controller']
// The flags of the controller that its subcommands read (cmd/main.go, recordingFlags).
const RECORDING_FLAGS = ['--recording-binding-dir=', '--openbao-address=', '--openbao-role=', '--openbao-token-file=', '--transit-key=']

async function recordingFlags(): Promise<string[]> {
  const args = JSON.parse(await kubectl(REGION, ['-n', 'guacamole', 'get', 'deploy', 'access-controller', '-o',
    'jsonpath={.spec.template.spec.containers[?(@.name=="controller")].args}'])) as string[]
  const flags = args.filter((a) => RECORDING_FLAGS.some((f) => a.startsWith(f)))
  expect(flags.map((a) => a.slice(0, a.indexOf('=') + 1)).sort(), 'the controller\'s recording flags').toEqual([...RECORDING_FLAGS].sort())
  return flags
}

interface Verdict { verdict: string; detail?: string; manifest?: Manifest }
interface Manifest {
  sessionUID: string; session: string; grant: string; subject: string; endReason: string; retainUntil: string
  streams: Array<{ name: string; chunks: number; bytes: number; chain: string }>
}

test('ACC-G06 A recording stored, sealed and immutable: the ended session\'s recording is sealed under its UID, the controller\'s verify finds it valid, and every version delete under its prefix is refused', async ({ page }) => {
  test.setTimeout(12 * 60_000)
  const run = `g06${Date.now().toString(36)}`
  const ns = `acc-g06-${run}`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const subject = (me.email ?? '').toLowerCase()
  const fx = fixtures('g06', ns, subject, IMAGE, new Date())
  Object.assign(fx.target.spec.policy, { recording: { retentionDays: 1 } }) // the run's recordings are locked one day
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await apply(REGION, [fx.pod], false)
    await apply(REGION, [fx.target, fx.grant], true)
    const ready = async (kind: string, name: string) =>
      (await read(REGION, kind, name, ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True')
    await expect.poll(async () => (await ready('accesstarget', 'g06-shell')) && ready('pod', 'acc-g06'), { message: 'the target and its pod Ready', timeout: 180_000 }).toBe(true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g06', ns))?.status?.phase, { message: 'the grant', timeout: 60_000 }).toBe('Active')
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g06`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    await typeIntoCanvas(gate.locator('#display'), `echo ${run} > /tmp/acc-g06`)
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect.poll(async () => (await kubectl(REGION, ['-n', ns, 'exec', 'acc-g06', '--', 'cat', '/tmp/acc-g06'])).trim(),
      { message: 'the typed command ran in the target pod', timeout: 60_000 }).toBe(run)
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0]
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status?.recording?.state,
      { message: 'the recording of the session', timeout: 180_000 }).toBe('sealed')
    const session = await read(REGION, 'accesssession', name, ns)
    const uid = session?.metadata?.uid ?? ''
    const rec = session?.status?.recording ?? {}
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    expect(rec.prefix, 'the prefix: the namespace\'s Organization or platform, the date, the UID').toMatch(new RegExp(`^(org/[a-z0-9-]+|platform)/\\d{4}/\\d{2}/\\d{2}/${uid}/$`))
    expect(rec.manifestSHA256, 'the manifest digest').toMatch(/^[0-9a-f]{64}$/)
    const sealed = Date.parse(rec.sealedAt ?? '')
    expect(Date.parse(rec.retainUntil ?? '') - sealed, 'locked one day from the seal').toBe(24 * 3600_000)

    const flags = await recordingFlags()
    const sub = (name: string) => regionKubectl(REGION, [...CONTROLLER, name, `--prefix=${rec.prefix}`, ...flags], 180_000)
    const verify = async (): Promise<Verdict> => {
      const r = await sub('verify')
      const line = r.stdout.trim().split('\n').pop() ?? ''
      expect(line, `the verdict line (exit ${r.code}, ${r.stderr.trim()})`).toMatch(/^\{/)
      return JSON.parse(line) as Verdict
    }
    const first = await verify()
    expect([first.verdict, first.detail], 'the verdict').toEqual(['valid', undefined])
    const m = first.manifest as Manifest
    expect([m.sessionUID, m.session, m.grant, m.subject, m.endReason, m.retainUntil], 'the manifest')
      .toEqual([uid, name, 'g06', subject, 'user', rec.retainUntil])
    expect(m.streams.length, 'the streams of the manifest').toBeGreaterThan(0)
    expect(rec.streams, 'the streams of the status, as the manifest').toEqual(m.streams.map((s) => ({ name: s.name, chunks: s.chunks, bytes: s.bytes, chain: s.chain })))
    for (const s of m.streams) expect([s.chunks > 0, s.bytes > 0, /^[0-9a-f]{64}$/.test(s.chain)], `stream ${s.name}`).toEqual([true, true, true])

    const probe = await sub('probe-locks')
    const lines = probe.stdout.trim().split('\n')
    const keys = lines.map((l) => l.split(' ')[1]).sort()
    expect(keys, 'one version of each key: the manifest, its signature and the chunks of each stream')
      .toEqual(['manifest.json', 'manifest.sig', ...m.streams.flatMap((s) => Array.from({ length: s.chunks }, (_, i) => `${s.name}/${String(i + 1).padStart(8, '0')}.chunk`))].sort())
    expect(lines.filter((l) => !l.startsWith('refused ')), 'the version deletes that were not refused').toEqual([])
    expect(probe.code, `probe-locks ends 0 when every delete is refused (${probe.stderr.trim()})`).toBe(0)
    const after = await verify()
    expect([after.verdict, after.detail], 'the verdict after the deletes').toEqual(['valid', undefined])
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})

test('ACC-G06 A lock ends: the store refuses to delete a version before the end of its lock and lets it go after, also beside a delete marker', async () => {
  test.setTimeout(5 * 60_000)
  const probe = await regionKubectl(REGION, [...CONTROLLER, 'probe-lock-end', ...(await recordingFlags())], 240_000)
  expect(probe.code, `probe-lock-end ends 0 when the lock held to its end and not longer (${probe.stdout.trim()} ${probe.stderr.trim()})`).toBe(0)
  const lines = probe.stdout.trim().split('\n')
  for (const name of ['plain', 'marked']) {
    const verbs = lines.map((l) => l.split(' ')).filter((w) => w[1] === name).map((w) => w[0])
    expect(verbs.filter((v, i) => v !== verbs[i - 1]), `the object ${name}, in this order`).toEqual(['stored', 'refused', 'deleted'])
  }
  expect(lines.at(-1), 'no version of the probe is listed any more').toBe('gone')
})
