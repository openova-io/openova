// Gate check ACC-G18, the action of a review finding and its disposition (ACC-204), in the primary region and a
// namespace of its own. The target enforces its review and records the keys of a session. A cat of a file that
// holds the line of ACC-G10 (history -c) ends nothing: the session stays Active. The typed line itself ends the
// session with reason review within 10 seconds, and the hold of its rule suspends the subject's grant in the
// namespace with reason review:history-wiped. The subject's own disposition of the finding is refused with 403
// own-session; a second identity confirms it from the review screen and the disposition is stored in the
// session's status under that identity. The finding_disposed event is checked by the controller's tests; the
// gate reads no event stream.

import { test, expect, consoleURL, openHost, pressInCanvas, typeIntoCanvas } from '../fixtures.ts'
import { apply, fixtures, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only
const IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20'

interface Finding { id?: string, ruleId?: string, source?: string, action?: string, disposition?: { by?: string, decision?: string, comment?: string } }
interface Session { phase?: string, endReason?: string, review?: { state?: string, findings?: Finding[] } }

test('ACC-G18 The review acts and is disposed: a cat of the pattern ends nothing, the typed line ends the session with reason review within 10 seconds and holds the subject\'s grant, the subject\'s own disposition is refused, and a second identity\'s is stored', async ({ page, signIn }) => {
  test.setTimeout(15 * 60_000)
  const ns = `acc-g18-${Date.now().toString(36)}`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const self = (await (await page.request.get(consoleURL('/api/v1/sovereign/self'))).json()) as { deploymentId?: string }
  expect(self.deploymentId, 'the Sovereign names its deployment').toBeTruthy()
  const fx = fixtures('g18', ns, (me.email ?? '').toLowerCase(), IMAGE, new Date())
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    // The pod writes the line of ACC-G10 into a file, so a cat shows the pattern without typing it.
    const container = { ...fx.pod.spec.containers[0], command: ['sh', '-c', "printf 'history -c\\n' > /tmp/notes && exec sleep 1200"] }
    await apply(REGION, [{ ...fx.pod, spec: { ...fx.pod.spec, containers: [container] } }], false)
    const target = { ...fx.target, spec: { ...fx.target.spec, policy: { ...fx.target.spec.policy, recording: { keystrokes: true }, review: { mode: 'enforce' } } } }
    await apply(REGION, [target], true)
    await apply(REGION, [fx.grant], true)
    const ready = async (kind: string, name: string) =>
      (await read(REGION, kind, name, ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True')
    await expect.poll(async () => (await ready('accesstarget', 'g18-shell')) && ready('pod', 'acc-g18'), { message: 'the target and its pod Ready', timeout: 180_000 }).toBe(true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g18', ns))?.status?.phase, { message: 'the grant', timeout: 60_000 }).toBe('Active')
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g18`)
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0]
    const status = async () => (await read(REGION, 'accesssession', name, ns))?.status as Session | undefined

    // A cat of the pattern: the typed line is the cat, so nothing acts.
    await typeIntoCanvas(gate.locator('#display'), 'cat /tmp/notes')
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await page.waitForTimeout(20_000) // an action follows within seconds of the Enter
    expect((await status())?.phase, 'the session after the cat').toBe('Active')
    await expect(gate.locator('#state'), 'the session after the cat').toHaveText('connected')

    // The typed line: the session ends with reason review within 10 seconds.
    await typeIntoCanvas(gate.locator('#display'), 'history -c')
    const typed = Date.now()
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect(gate.locator('#state'), 'the session ended by the review').toHaveText('ended: review', { timeout: 10_000 })
    expect(Date.now() - typed, 'ended within 10 seconds of the Enter').toBeLessThanOrEqual(10_000)
    await expect.poll(async () => { const s = await status(); return [s?.phase, s?.endReason] }, { message: 'the session closed by the review', timeout: 60_000 }).toEqual(['Closed', 'review'])
    const finding = (await status())?.review?.findings?.find((f) => f.ruleId === 'history-wiped')
    expect([finding?.source, finding?.action], 'the finding that acted').toEqual(['rule', 'hold'])

    // The hold: one commit suspends the subject's grant with the reason of the rule.
    await expect.poll(async () => {
      const g = await read(REGION, 'accessgrant', 'g18', ns) as { spec?: { suspended?: boolean, suspendReason?: string } } | null
      return [g?.spec?.suspended, g?.spec?.suspendReason]
    }, { message: 'the grant held', timeout: 5 * 60_000, intervals: [5_000] }).toEqual([true, 'review:history-wiped'])

    // The subject's own disposition is refused.
    const route = `/api/v1/sovereigns/${encodeURIComponent(self.deploymentId ?? '')}/access/sessions/${ns}/${name}/findings/${encodeURIComponent(finding?.id ?? '')}/disposition`
    const own = await page.request.post(consoleURL(route), { headers: { Accept: 'application/json', 'Content-Type': 'application/json' }, data: { decision: 'dismissed', comment: '' } })
    expect([own.status(), ((await own.json()) as { error?: string }).error], 'the subject disposes of its own finding').toEqual([403, 'own-session'])

    // A second identity confirms the finding from the review screen; the disposition is stored under it.
    const other = await (await signIn('second')).newPage()
    await other.goto(consoleURL(`/access/sessions/${ns}/${name}`))
    const row = other.locator(`[data-testid="access-review-finding"][data-key="${finding?.id ?? ''}"]`)
    await expect(row, 'the finding on the review screen').toBeVisible({ timeout: 60_000 })
    await row.getByTestId('access-review-comment').fill('Gate check ACC-G18: the history was wiped on purpose by the run')
    await row.getByTestId('access-review-confirm').click()
    await expect(row.getByTestId('access-review-finding-state'), 'the disposition committed').toContainText('committed', { timeout: 30_000 })
    await expect.poll(async () => (await status())?.review?.findings?.find((f) => f.id === finding?.id)?.disposition?.decision,
      { message: 'the disposition stored', timeout: 5 * 60_000, intervals: [5_000] }).toBe('confirmed')
    const stored = (await status())?.review?.findings?.find((f) => f.id === finding?.id)?.disposition
    expect(stored?.by?.toLowerCase(), 'the disposition is the second identity\'s').not.toBe((me.email ?? '').toLowerCase())
    expect(stored?.comment, 'the comment of the disposition').toBe('Gate check ACC-G18: the history was wiped on purpose by the run')
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
