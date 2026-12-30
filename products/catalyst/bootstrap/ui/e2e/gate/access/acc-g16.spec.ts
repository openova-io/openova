// Gate check ACC-G16, a pod session under a grant (ACC-107), in the primary region and a namespace of its
// own: refused without a grant; with an approved Active grant applied as the Flux account, opened from
// /connect, typed into and ended; then the command ran, the session is Closed (user), its pod is gone, and
// the tunnel's address answers 410.

import { test, expect, consoleURL, hostURL, openHost, pressInCanvas, typeIntoCanvas } from '../fixtures.ts'
import { apply, fixtures, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only (decision A21)
const IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20'

test('ACC-G16 A pod session under a grant: opened from the browser after the notice, the typed command runs in the target pod, the end closes the session with reason user and removes its pod, and the tunnel then answers 410', async ({ page }) => {
  test.setTimeout(10 * 60_000)
  const run = `g16${Date.now().toString(36)}`
  const ns = `acc-g16-${run}`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const fx = fixtures('g16', ns, (me.email ?? '').toLowerCase(), IMAGE, new Date())
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await apply(REGION, [fx.pod], false)
    await apply(REGION, [fx.target], true)
    const ready = async (kind: string, name: string) =>
      (await read(REGION, kind, name, ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True')
    await expect.poll(async () => (await ready('accesstarget', 'g16-shell')) && ready('pod', 'acc-g16'), { message: 'the target and its pod Ready', timeout: 180_000 }).toBe(true)
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g16`)
    await expect(gate.locator('#state')).toHaveText('not connected', { timeout: 60_000 })
    const origin = hostURL('guacamole', '').replace(/\/$/, '')
    const open = await gate.request.post(hostURL('guacamole', '/api/v1/sessions'), {
      headers: { Origin: origin, 'X-Access-Notice-Accepted': 'true' }, data: { namespace: ns, grant: 'g16' } })
    expect([open.status(), ((await open.json()) as { error?: string }).error], 'without a grant').toEqual([403, 'no-active-grant'])
    await apply(REGION, [fx.grant], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g16', ns))?.status?.phase, { message: 'the grant', timeout: 60_000 }).toBe('Active')
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible()
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    await typeIntoCanvas(gate.locator('#display'), `echo ${run} > /tmp/acc-g16`)
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect.poll(async () => (await kubectl(REGION, ['-n', ns, 'exec', 'acc-g16', '--', 'cat', '/tmp/acc-g16'])).trim(),
      { message: 'the typed command ran in the target pod', timeout: 60_000 }).toBe(run)
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0]
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status, { message: 'the session', timeout: 60_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'user' })
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid
    await expect.poll(async () => read(REGION, 'pod', `access-${uid}`, 'guacamole'), { message: 'the session pod', timeout: 60_000 }).toBeNull()
    const again = await gate.request.get(hostURL('guacamole', `/api/v1/sessions/${ns}/${name}/tunnel?width=800&height=600&dpi=96&timezone=UTC`), {
      headers: { Origin: origin, Connection: 'Upgrade', Upgrade: 'websocket', 'Sec-WebSocket-Version': '13', 'Sec-WebSocket-Key': 'dGhlIHNhbXBsZSBub25jZQ==', 'Sec-WebSocket-Protocol': 'guacamole' } })
    expect(again.status(), 'the tunnel after the end').toBe(410)
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
