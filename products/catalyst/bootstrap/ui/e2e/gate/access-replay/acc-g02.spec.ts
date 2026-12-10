// Gate check ACC-G02, a recording replayed by a reviewer and never by its own subject (ACC-112), in the primary
// region and a namespace of its own. A pod session under a grant, opened from the browser, typed into and ended (the
// steps of ACC-G06), until its recording is sealed. Then the broker's player page and its recording routes are read
// by three people: the run's user, whose session it is and who is also a member of the reviewer group, is refused
// as its subject; a member of sovereign-viewers only is refused as no reviewer; a second member of sovereign-admins,
// the default reviewer group, plays it in the player page and reads its verified manifest and the bytes of its
// typescript stream, which hold the typed marker and are as many as the manifest says. Its own folder: every spec of
// a folder runs under each check whose implementation names it.

import { test, expect, consoleURL, hostURL, openHost, pressInCanvas, typeIntoCanvas } from '../fixtures.ts'
import { apply, fixtures, kubectl, read } from '../access/helpers.ts'

const REGION = 'a' // the controller and its broker run in the primary region only (decision A21)
const IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20'
const OWN = 'refused: the recording is of your own session; no person replays their own'

interface Manifest {
  sessionUID: string; session: string; subject: string; reviewerGroups: string[]
  streams: Array<{ name: string; chunks: number; bytes: number; chain: string }>
}

test('ACC-G02 A recording replayed by a reviewer only: its subject and a non-reviewer are refused, a second admin plays it and reads its verified bytes', async ({ page, signIn }) => {
  test.setTimeout(12 * 60_000)
  const run = `g02${Date.now().toString(36)}`
  const ns = `acc-g02-${run}`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const subject = (me.email ?? '').toLowerCase()
  const fx = fixtures('g02', ns, subject, IMAGE, new Date())
  Object.assign(fx.target.spec.policy, { recording: { retentionDays: 1 } }) // the run's recordings are locked one day
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await apply(REGION, [fx.pod], false)
    await apply(REGION, [fx.target, fx.grant], true)
    const ready = async (kind: string, name: string) =>
      (await read(REGION, kind, name, ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True')
    await expect.poll(async () => (await ready('accesstarget', 'g02-shell')) && ready('pod', 'acc-g02'), { message: 'the target and its pod Ready', timeout: 180_000 }).toBe(true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g02', ns))?.status?.phase, { message: 'the grant', timeout: 60_000 }).toBe('Active')
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g02`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    await typeIntoCanvas(gate.locator('#display'), `echo ${run} > /tmp/acc-g02`)
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect.poll(async () => (await kubectl(REGION, ['-n', ns, 'exec', 'acc-g02', '--', 'cat', '/tmp/acc-g02'])).trim(),
      { message: 'the typed command ran in the target pod', timeout: 60_000 }).toBe(run)
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ').filter(Boolean)
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0]
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status?.recording?.state,
      { message: 'the recording of the session', timeout: 180_000 }).toBe('sealed')
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? ''
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    const route = (path = '') => hostURL('guacamole', `/api/v1/recordings/${uid}${path}`)

    // The run's user: the subject of the recording, refused although a member of sovereign-admins.
    const own = await openHost(page, 'guacamole', `/replay/${uid}`)
    await expect(own.locator('#state'), 'the player page of the subject').toHaveText(OWN, { timeout: 60_000 })
    await expect(own.locator('#play'), 'play, for the subject').toBeDisabled()
    const asOwn = await page.request.get(route())
    expect([asOwn.status(), ((await asOwn.json()) as { error?: string }).error], 'the manifest route, for the subject').toEqual([403, 'own-session'])

    // A member of sovereign-viewers only: no reviewer of the recording.
    const viewer = (await signIn('viewer')).request
    const asViewer = await viewer.get(route())
    const refusal = (await asViewer.json()) as { error?: string; message?: string }
    expect([asViewer.status(), refusal.error, refusal.message], 'the manifest route, for a non-reviewer')
      .toEqual([403, 'not-reviewer', 'only a member of sovereign-admins replays this recording'])

    // A second member of sovereign-admins: the reviewer.
    const second = await signIn('second')
    const asReviewer = await second.request.get(route())
    expect(asReviewer.status(), 'the manifest route, for the reviewer').toBe(200)
    const m = (await asReviewer.json()) as Manifest
    expect([m.sessionUID, m.session, m.subject, m.reviewerGroups], 'the verified manifest').toEqual([uid, name, subject, ['sovereign-admins']])
    const typescript = m.streams.find((s) => /^typescript-\d+$/.test(s.name))
    expect(typescript, `a typescript stream among ${m.streams.map((s) => s.name).join(', ')}`).toBeDefined()
    expect(m.streams.some((s) => s.name.startsWith('screen-')), 'a screen stream').toBe(true)
    const bytes = await second.request.get(route(`/streams/${typescript?.name ?? ''}`))
    expect(bytes.status(), 'the typescript stream, for the reviewer').toBe(200)
    const body = await bytes.body()
    expect([body.length, body.toString('utf8').includes(run)], 'its bytes: as many as the manifest says, the typed marker among them')
      .toEqual([typescript?.bytes, true])
    const asViewerStream = await viewer.get(route(`/streams/${typescript?.name ?? ''}`))
    expect(asViewerStream.status(), 'the typescript stream, for a non-reviewer').toBe(403)
    const player = await second.newPage()
    await player.goto(hostURL('guacamole', `/replay/${uid}`))
    await expect(player.locator('#state'), 'the player page of the reviewer').toHaveText('ready', { timeout: 120_000 })
    const max = Number(await player.locator('#seek').getAttribute('max'))
    expect(max, 'the length of the screen stream, in ms').toBeGreaterThan(0)
    // The range moved to half the stream: the player seeks there and its time says so.
    const clock = (ms: number) => `${Math.floor(ms / 60_000)}:${String(Math.floor(ms / 1000) % 60).padStart(2, '0')}`
    await player.locator('#seek').fill(String(Math.floor(max / 2)))
    await expect(player.locator('#time'), 'the time after a seek to half the stream')
      .toHaveText(`${clock(Math.floor(max / 2))} / ${clock(max)}`, { timeout: 30_000 })
    await player.locator('#play').click()
    await expect(player.locator('#state'), 'the player plays').toHaveText(/^(playing|paused)$/, { timeout: 30_000 })
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
