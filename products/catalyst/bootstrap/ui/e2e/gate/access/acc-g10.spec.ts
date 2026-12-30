// Gate check ACC-G10, the review of a pod session's commands against the rule file (ACC-202), in the
// primary region and a namespace of its own: a command the rule file names (history -c, rule
// history-wiped) typed into a session under an approved grant is recorded in the session's status as a
// finding of that rule, from the typed lines, with no action taken: the session stays Active until the
// user ends it, and the finding is still in the status of the Closed session. Once the target is
// switched to review mode off, the same command typed into the open session makes no finding.
// The session_finding event is checked by the controller's tests; the gate reads no event stream.

import { test, expect, consoleURL, openHost, pressInCanvas, typeIntoCanvas } from '../fixtures.ts'
import { apply, fixtures, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only (decision A21)
const IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20'

// The review part of a session's status (the AccessSession definition, status.review).
interface Review {
  state?: string
  verdict?: string
  findings?: { id?: string, ruleId?: string, severity?: string, offsetSeconds?: number, evidence?: string, source?: string, excerpt?: string, action?: string }[]
}

test('ACC-G10 The review of a session: a typed command the rule file names is a finding of that rule in the session status, from the typed lines, with action none, and the session is not touched', async ({ page }) => {
  test.setTimeout(10 * 60_000)
  const ns = `acc-g10-${Date.now().toString(36)}`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const fx = fixtures('g10', ns, (me.email ?? '').toLowerCase(), IMAGE, new Date())
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await apply(REGION, [fx.pod], false)
    // The review reads typed lines only from a session whose keys are recorded (the target's
    // policy.recording.keystrokes); the finding below is from the typed lines.
    const target = { ...fx.target, spec: { ...fx.target.spec, policy: { ...fx.target.spec.policy, recording: { keystrokes: true } } } }
    await apply(REGION, [target], true)
    await apply(REGION, [fx.grant], true)
    const ready = async (kind: string, name: string) =>
      (await read(REGION, kind, name, ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True')
    await expect.poll(async () => (await ready('accesstarget', 'g10-shell')) && ready('pod', 'acc-g10'), { message: 'the target and its pod Ready', timeout: 180_000 }).toBe(true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g10', ns))?.status?.phase, { message: 'the grant', timeout: 60_000 }).toBe('Active')
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g10`)
    const accepted = Date.now() // the session starts after this; the finding's offset counts from its start
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0]
    const status = async () => (await read(REGION, 'accesssession', name, ns))?.status as { phase?: string, review?: Review } | undefined
    const before = await status()
    expect([before?.phase, before?.review ?? null], 'the session before the command').toEqual(['Active', null])
    await typeIntoCanvas(gate.locator('#display'), 'history -c')
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect.poll(async () => (await status())?.review?.findings?.length ?? 0, { message: 'the finding of the command', timeout: 120_000 }).toBe(1)
    const open = await status()
    // The start is written in whole seconds, so the offset may count one second more than the run saw.
    const seen = Math.ceil((Date.now() - accepted) / 1000) + 1
    expect(open?.phase, 'the session after the finding').toBe('Active')
    expect([open?.review?.state, open?.review?.verdict], 'the review of the open session').toEqual(['pending', 'medium'])
    const finding = open?.review?.findings?.[0]
    expect([finding?.ruleId, finding?.severity, finding?.evidence, finding?.source, finding?.action], 'the finding')
      .toEqual(['history-wiped', 'medium', 'keys', 'rule', 'none'])
    expect(finding?.excerpt, 'the excerpt of the finding, the typed line').toBe('history -c')
    expect(finding?.offsetSeconds, 'the offset of the finding, from the session start to the Enter').toBeGreaterThanOrEqual(0)
    expect(finding?.offsetSeconds, 'the offset of the finding, no later than the run saw it').toBeLessThanOrEqual(seen)
    await expect(gate.locator('#state'), 'the session after the finding').toHaveText('connected')
    // Review mode off: the controller's cache holds the target once its status names the generation,
    // and from then on no pass of the session records a finding.
    await apply(REGION, [{ ...target, spec: { ...target.spec, policy: { ...target.spec.policy, review: { mode: 'off' } } } }], true)
    await expect.poll(async () => {
      const [gen, seenGen] = (await kubectl(REGION, ['-n', ns, 'get', 'accesstarget', 'g10-shell', '-o', 'jsonpath={.metadata.generation} {.status.observedGeneration}'])).trim().split(' ')
      return gen !== '' && gen === seenGen
    }, { message: 'the target switched off', timeout: 60_000 }).toBe(true)
    await typeIntoCanvas(gate.locator('#display'), 'history -c')
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await page.waitForTimeout(20_000) // a finding is recorded within seconds of the Enter
    const off = await status()
    expect([off?.phase, off?.review?.findings?.map((f) => f.id), off?.review?.verdict], 'the session after the command under review mode off')
      .toEqual(['Active', [finding?.id], 'medium'])
    await expect(gate.locator('#state'), 'the session under review mode off').toHaveText('connected')
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await status())?.phase, { message: 'the session', timeout: 60_000 }).toBe('Closed')
    const closed = await status()
    expect([closed?.review?.findings?.map((f) => [f.id, f.ruleId]), closed?.review?.verdict], 'the review of the closed session')
      .toEqual([[[finding?.id, 'history-wiped']], 'medium'])
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
