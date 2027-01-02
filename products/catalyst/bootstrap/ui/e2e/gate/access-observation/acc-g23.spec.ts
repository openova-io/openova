// Gate check ACC-G23, a session observed live while it records (ACC-230), in the primary region and a namespace of its
// own. A pod session under a grant, opened from the browser (the steps of ACC-G02), stays open while three people
// read the follow route of its recording: the run's user, whose session it is, is refused as its subject; a member of
// sovereign-viewers only is refused as no reviewer; a second member of sovereign-admins, the default reviewer group,
// opens the player in its live mode from the Watch link of the console's tab Sessions and reads the typescript stream as it is stored. A line the run's user types
// reaches that reader within 5 s of its Enter; keys the watcher presses on the player reach no target; the replay
// event on the stream CATALYST_ORG says live true and names the watcher; the player says "ended" once the session
// ends. Its own folder: every spec of a folder runs under each check whose implementation names it.

import { test, expect, consoleURL, hostURL, openHost, pressInCanvas, regionKubectl, typeIntoCanvas } from '../fixtures.ts'
import { apply, fixtures, kubectl, read } from '../access/helpers.ts'

const REGION = 'a' // the controller, its broker and the ingest that wakes a follower run in the primary region only
const IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20'
const OWN = 'refused: the recording is of your own session; no person replays their own'
const NATS = 'nats://nats-jetstream.nats-system.svc.cluster.local:4222'
const REPLAYED = 'catalyst.access.recording_replayed.v1'
const READER = 'gate-recording-replayed' // the durable consumer that contract C3 gives the account gate-check

// Run in the toolbox of the bus, the one Pod that holds the password of the account gate-check. The consumer starts at
// the newest replay event the stream holds; the last message it still gives is the newest. It goes five minutes after
// its last use.
const NEWEST = `NATS_PASSWORD="$(cat "$NATS_SIGNIN_FILE")" || exit 1
export NATS_PASSWORD
bus() { nats -s ${NATS} --timeout 3s --inbox-prefix "_INBOX_$NATS_USER" "$@"; }
bus consumer add CATALYST_ORG ${READER} --filter ${REPLAYED} --deliver last --pull --ack none --inactive-threshold 5m --defaults >/dev/null || exit 1
newest=
while next="$(bus consumer next CATALYST_ORG ${READER} --raw)"; do newest="$next"; done
printf '%s' "$newest"`

/** What the reader in the watcher's page saw of the typescript stream: its text, and when each marker first came. */
interface Seen { text: string; at: Record<string, number>; end?: string }

/** The replay event as the stream keeps it: a CloudEvent whose data is RecordingReplayed. */
interface Replayed { type?: string; data?: { sessionUID?: string; session?: string; stream?: string; by?: string; live?: boolean } }

test('ACC-G23 A session observed live: its subject and a non-reviewer are refused, a second admin sees a typed line within 5 s, sends nothing, and the event says live', async ({ page, signIn }) => {
  test.setTimeout(12 * 60_000)
  const run = `g23${Date.now().toString(36)}`
  const ns = `acc-g23-${run}`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const subject = (me.email ?? '').toLowerCase()
  const fx = fixtures('g23', ns, subject, IMAGE, new Date())
  Object.assign(fx.target.spec.policy, { recording: { retentionDays: 1 } }) // the run's recordings are locked one day
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await apply(REGION, [fx.pod], false)
    await apply(REGION, [fx.target, fx.grant], true)
    const ready = async (kind: string, name: string) =>
      (await read(REGION, kind, name, ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True')
    await expect.poll(async () => (await ready('accesstarget', 'g23-shell')) && ready('pod', 'acc-g23'), { message: 'the target and its pod Ready', timeout: 180_000 }).toBe(true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g23', ns))?.status?.phase, { message: 'the grant', timeout: 60_000 }).toBe('Active')
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g23`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ').filter(Boolean)
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0]
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status?.recording?.state,
      { message: 'the recording of the open session', timeout: 120_000 }).toBe('streaming')
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? ''
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    const follow = (stream: string) => hostURL('guacamole', `/api/v1/recordings/${uid}/streams/${stream}?follow=true`)

    // The run's user: the subject of the session, refused although a member of sovereign-admins.
    const own = await openHost(page, 'guacamole', `/replay/${uid}?follow=true`)
    await expect(own.locator('#state'), 'the live player of the subject').toHaveText(OWN, { timeout: 60_000 })
    const asOwn = await page.request.get(follow('screen-1'))
    expect([asOwn.status(), ((await asOwn.json()) as { error?: string }).error], 'the follow route, for the subject').toEqual([403, 'own-session'])

    // A member of sovereign-viewers only: no reviewer of the recording.
    const asViewer = await (await signIn('viewer')).request.get(follow('screen-1'))
    expect([asViewer.status(), ((await asViewer.json()) as { error?: string }).error], 'the follow route, for a non-reviewer').toEqual([403, 'not-reviewer'])

    // A second member of sovereign-admins: the watcher. Its player observes the screen; a reader in the same page
    // follows the typescript stream and notes when each marker first arrives.
    const second = await signIn('second')
    const watcher = ((await (await second.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }).email?.toLowerCase() ?? ''
    expect(watcher, 'the watcher has an address of its own').toMatch(/@/)
    expect(watcher, 'the watcher is not the subject').not.toBe(subject)
    // The watcher opens the player from the Watch link of the session's row on the console's tab Sessions.
    const list = await second.newPage()
    await list.goto(consoleURL('/access/sessions'))
    const watch = list.locator(`[data-testid="access-session-row"][data-key="${ns}/${name}"]`).getByTestId('access-session-watch')
    await expect(watch, 'the Watch link of the open session').toHaveAttribute('target', '_blank', { timeout: 30_000 })
    const opened = second.waitForEvent('page')
    await watch.click()
    const player = await opened
    await expect(player, 'the page the Watch link opened').toHaveURL(new RegExp(`/replay/${uid}\\?follow=true$`))
    await expect(player.locator('#state'), 'the live player of the watcher').toHaveText('live', { timeout: 60_000 })
    const typed = `${run}-42` // the output of the line typed below, never its echo
    const done = `${run}-done`
    await player.evaluate(({ url, markers }) => {
      const seen: Seen = { text: '', at: {} }
      ;(window as unknown as { seen: Seen }).seen = seen
      void fetch(url, { credentials: 'same-origin' }).then(async (r) => {
        if (!r.ok || !r.body) { seen.end = `the follow route answered ${r.status}`; return }
        const reader = r.body.getReader()
        const utf8 = new TextDecoder()
        for (;;) {
          const part = await reader.read()
          if (part.done) { seen.end = 'ended'; return }
          seen.text += utf8.decode(part.value, { stream: true })
          for (const m of markers) if (seen.at[m] === undefined && seen.text.includes(m)) seen.at[m] = Date.now()
        }
      }).catch((e: unknown) => { seen.end = `the follow read failed: ${String(e)}` })
    }, { url: follow('typescript-1'), markers: [typed, done] }) // the terminal of the first connection, numbered 1
    const seen = () => player.evaluate(() => (window as unknown as { seen: Seen }).seen)

    // The run's user types a line; its output reaches the watcher within 5 s of its Enter.
    await typeIntoCanvas(gate.locator('#display'), `echo ${run}-$((6*7))`)
    const entered = Date.now()
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect.poll(async () => (await seen()).at[typed] ?? (await seen()).end ?? null, { message: 'the typed line, at the watcher', timeout: 30_000 }).toEqual(expect.any(Number))
    const late = ((await seen()).at[typed] ?? 0) - entered
    expect(late, `the typed line reached the watcher ${late} ms after its Enter`).toBeLessThanOrEqual(5_000)

    // The watcher types into the player: nothing reaches the target. The run's user then types a line of its own,
    // which the shell runs after anything sent before it; once that line has run, the watcher's file is absent and
    // its keys are nowhere in the stream.
    await typeIntoCanvas(player.locator('#display'), `touch /tmp/acc-g23-${run}-watcher`)
    await pressInCanvas(player.locator('#display'), 'Enter')
    await typeIntoCanvas(gate.locator('#display'), `echo ${done} > /tmp/acc-g23-done`)
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect.poll(async () => (await kubectl(REGION, ['-n', ns, 'exec', 'acc-g23', '--', 'cat', '/tmp/acc-g23-done'])).trim(),
      { message: 'the line of the run user ran in the target pod', timeout: 60_000 }).toBe(done)
    const absent = await regionKubectl(REGION, ['-n', ns, 'exec', 'acc-g23', '--', 'ls', `/tmp/acc-g23-${run}-watcher`])
    expect(absent.code, 'the file the watcher typed, in the target pod').not.toBe(0)
    await expect.poll(async () => (await seen()).at[done] ?? null, { message: 'the line of the run user, at the watcher', timeout: 30_000 }).toEqual(expect.any(Number))
    expect((await seen()).text.includes(`acc-g23-${run}-watcher`), 'the watcher\'s keys in the typescript stream').toBe(false)

    // The replay event of the observation, on the stream every event of the Sovereign is kept in: live true, by the
    // watcher, of this session.
    const last = async (): Promise<Replayed> => {
      const r = await regionKubectl(REGION, ['-n', 'nats-system', 'exec', 'deploy/nats-jetstream-box', '--',
        'sh', '-c', NEWEST], 60_000)
      if (r.code !== 0 || r.stdout === '') throw new Error(`the bus gave no replay event (exit ${r.code}): ${r.stderr.trim()}`)
      return JSON.parse(r.stdout) as Replayed
    }
    const event = await last()
    expect([event.type, event.data?.sessionUID, event.data?.session, event.data?.by?.toLowerCase(), event.data?.live], 'the last replay event')
      .toEqual([REPLAYED, uid, name, watcher, true])

    // The session ends: the recording takes no more chunks and the watcher's player says so.
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect(player.locator('#state'), 'the live player once the session ended').toHaveText('ended', { timeout: 120_000 })
    await expect.poll(async () => (await seen()).end ?? null, { message: 'the follow read of the typescript stream', timeout: 120_000 }).toBe('ended')
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
