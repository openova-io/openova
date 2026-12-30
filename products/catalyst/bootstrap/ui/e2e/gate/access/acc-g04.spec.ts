// Gate check ACC-G04, grant enforcement through the API (ACC-121), in the primary region and a namespace of its
// own. The run's user requests access through the API: the Pending grant is an object that Flux applied from the
// commit the answer names. Their own approval is refused with 403 self-approval; the second identity approves and
// the grant is Active at notBefore within 10 seconds of its approval being applied. On the client page the notice
// is shown and accepted; the second identity suspends the grant and the session ends within 10 seconds with reason
// grant-suspended. A session under a grant with a two-minute window ends within 30 seconds of notAfter with reason
// expired. The viewer requesting access to a target whose requesters.minTier is operator gets 403 tier-too-low,
// with a session whose tier is viewer, and no grant of it is written.
// Everything the run wrote is removed through the routes, and the namespace only once its files are gone.

import type { APIRequestContext, Page } from '@playwright/test'
import { test, expect, consoleURL, openHost } from '../fixtures.ts'
import { apply, kubectl, read } from './helpers.ts'

const REGION = 'a' // the access controller runs in the primary region only (ADR-0033 A21)
const IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20'
const SHELL = 'g04-shell' // approval required, one approval, requesters at the default tier admin
const STRICT = 'g04-strict' // requesters.minTier operator

interface Answer { status: number; error?: string; message?: string; changeId?: string; state?: string; grant?: Row; items?: Row[] }
interface Row { namespace: string; name: string; phase: string; inForce: boolean; message: string; suspended: boolean; notAfter: string }
interface Grant {
  metadata?: { annotations?: Record<string, string>; labels?: Record<string, string>; generation?: number }
  status?: { phase?: string; observedGeneration?: number; conditions?: Array<{ type?: string; status?: string; lastTransitionTime?: string }> }
}

/** One call of an access route; the answer's body with its status. */
async function call(api: APIRequestContext, method: 'GET' | 'POST' | 'PUT' | 'DELETE', path: string, data?: object): Promise<Answer> {
  const r = await api.fetch(consoleURL(path), { method, headers: { Accept: 'application/json', 'Content-Type': 'application/json' }, data })
  const text = await r.text()
  let body: Omit<Answer, 'status'> = {}
  try {
    body = JSON.parse(text) as Omit<Answer, 'status'>
  } catch {
    throw new Error(`${method} ${path} answered ${r.status()} with a body that is not JSON: ${text.slice(0, 300)}`)
  }
  return { status: r.status(), ...body }
}

/** The grant object of the primary region, as kubectl reads it. */
async function grantObject(ns: string, name: string): Promise<Grant | null> {
  return (await read(REGION, 'accessgrant', name, ns)) as Grant | null
}

/** The phase of the grant for the change changeId, or '' while the primary region has not applied it. */
async function phaseOf(ns: string, name: string, changeId: string): Promise<string> {
  const g = await grantObject(ns, name)
  if (g?.metadata?.annotations?.['catalyst.openova.io/change-id'] !== changeId) return ''
  if (g.status?.observedGeneration !== g.metadata?.generation) return ''
  return g.status?.phase ?? ''
}

/** The time the primary region applied change changeId of the grant: polled until its object carries it. */
async function appliedAt(ns: string, name: string, changeId: string, timeout: number): Promise<number> {
  await expect.poll(async () => (await grantObject(ns, name))?.metadata?.annotations?.['catalyst.openova.io/change-id'],
    { message: `the primary region applies change ${changeId} of grant ${name}`, timeout, intervals: [1_000] }).toBe(changeId)
  return Date.now()
}

/** The only session of the namespace that is not one of known. */
async function newSession(ns: string, known: string[]): Promise<string> {
  const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ').filter((n) => n !== '' && !known.includes(n))
  expect(names, 'one new session in the namespace').toHaveLength(1)
  return names[0]
}

/** Opens the client page of grant name, checks its notice, accepts it, and waits for the session. */
async function connect(page: Page, ns: string, name: string): Promise<Page> {
  const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=${name}`)
  await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
  await gate.locator('#accept').click()
  await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
  return gate
}

test('ACC-G04 Grant enforcement through the API: requested, refused to its own requester, approved by a second person and Active within 10 seconds, a live session ended by a suspension within 10 seconds and one ended by its window within 30 seconds, and a viewer refused a target of tier operator', async ({ page, signIn }) => {
  test.setTimeout(20 * 60_000)
  const run = `g04${Date.now().toString(36)}`
  const ns = `acc-g04-${run}`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const self = (await (await page.request.get(consoleURL('/api/v1/sovereign/self'))).json()) as { deploymentId?: string }
  expect(self.deploymentId, 'the Sovereign names its deployment').toBeTruthy()
  const base = `/api/v1/sovereigns/${encodeURIComponent(self.deploymentId ?? '')}/access`
  const second = (await signIn('second')).request
  const viewer = (await signIn('viewer')).request
  const api = page.request
  const asViewer = (await (await viewer.get(consoleURL('/api/v1/whoami'))).json()) as { tier?: string }
  expect(asViewer.tier, "the tier of the viewer's session").toBe('viewer')
  const at = (ms: number) => new Date(Date.now() + ms).toISOString().replace(/\.\d+Z$/, 'Z')
  const target = (minTier: string) => ({ spec: {
    kind: 'pod', displayName: 'Gate check ACC-G04', pod: { selector: { 'app.kubernetes.io/name': 'acc-g04' } },
    policy: { approval: { required: true, count: 1 }, maxDuration: '1h', requesters: { minTier } } } })
  const grants: string[] = []
  const targets: string[] = []
  await kubectl(REGION, ['create', 'namespace', ns])
  let clean = false
  try {
    const hardened = { allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: { drop: ['ALL'] } }
    await apply(REGION, [{ apiVersion: 'v1', kind: 'Pod', metadata: { name: 'acc-g04', namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g04' } }, spec: {
      automountServiceAccountToken: false, securityContext: { runAsNonRoot: true, runAsUser: 10001, seccompProfile: { type: 'RuntimeDefault' } },
      containers: [{ name: 'main', image: IMAGE, command: ['sleep', '1800'], securityContext: hardened, resources: { requests: { cpu: '10m', memory: '16Mi' }, limits: { memory: '64Mi' } } }] } }], false)

    // The targets, written through the routes: one commit each, applied by Flux.
    for (const [name, minTier] of [[SHELL, 'admin'], [STRICT, 'operator']] as const) {
      const put = await call(api, 'PUT', `${base}/targets/${ns}/${name}`, target(minTier))
      expect([put.status, put.error], `PUT target ${name}: ${put.message}`).toEqual([202, undefined])
      targets.push(name)
    }
    const ready = async (kind: string, name: string) =>
      ((await read(REGION, kind, name, ns))?.status?.conditions ?? []).some((c) => c.type === 'Ready' && c.status === 'True')
    await expect.poll(async () => (await ready('accesstarget', SHELL)) && (await ready('accesstarget', STRICT)) && ready('pod', 'acc-g04'),
      { message: 'the targets and their pod Ready', timeout: 5 * 60_000, intervals: [2_000] }).toBe(true)

    // The refused case: the viewer may not request a target whose requesters.minTier is operator.
    const refused = await call(viewer, 'POST', `${base}/grants`, { namespace: ns, target: STRICT, reason: 'Gate check ACC-G04, a viewer asks', notAfter: at(30 * 60_000) })
    expect([refused.status, refused.error, refused.message, refused.changeId, refused.grant], "the viewer's request").toEqual(
      [403, 'tier-too-low', `requesting access to ${ns}/${STRICT} needs tier operator or higher; the session has tier viewer`, undefined, undefined])

    // The request: a Pending grant, an object that Flux applied from the commit of the answer.
    const asked = await call(api, 'POST', `${base}/grants`, { namespace: ns, target: SHELL, reason: 'Gate check ACC-G04, a pod session under a grant', notAfter: at(30 * 60_000) })
    expect([asked.status, asked.error], `the request: ${asked.message}`).toEqual([202, undefined])
    const name = asked.grant?.name ?? ''
    grants.push(name)
    expect(asked.grant, 'the answer says the request is not in force').toMatchObject({ inForce: false, message: 'requested, 0 of 1 approvals given' })
    await expect.poll(() => phaseOf(ns, name, asked.changeId ?? ''), { message: 'the grant Pending in the primary region', timeout: 5 * 60_000, intervals: [1_000] }).toBe('Pending')
    const pending = await grantObject(ns, name)
    expect(pending?.metadata?.labels?.['app.kubernetes.io/managed-by'], 'the object was applied by Flux from Git').toBe('flux')
    expect(pending?.metadata?.labels?.['kustomize.toolkit.fluxcd.io/name'], 'the Kustomization that applied the file').toBeTruthy()
    // Flux has applied a commit made after the viewer's request, so a grant written for the viewer would be here too.
    expect((await kubectl(REGION, ['-n', ns, 'get', 'accessgrants', '-o', 'jsonpath={.items[*].spec.targetRef.name}'])).trim(),
      "the targets of the namespace's grants: none for the viewer's refused request").toBe(SHELL)

    // The person approving their own request is refused; the second identity approves.
    const own = await call(api, 'POST', `${base}/grants/${ns}/${name}/approvals`, {})
    expect([own.status, own.error], `the requester's own approval: ${own.message}`).toEqual([403, 'self-approval'])
    const approved = await call(second, 'POST', `${base}/grants/${ns}/${name}/approvals`, {})
    expect([approved.status, approved.error], `the second identity's approval: ${approved.message}`).toEqual([202, undefined])
    expect(approved.grant?.inForce === true || approved.grant?.message === 'approved, not yet in force', `the approval's answer: ${approved.grant?.message}`).toBe(true)
    const applied = await appliedAt(ns, name, approved.changeId ?? '', 5 * 60_000)
    await expect.poll(() => phaseOf(ns, name, approved.changeId ?? ''), { message: 'the grant Active within 10 seconds of its approval being applied', timeout: 10_000, intervals: [500] }).toBe('Active')
    expect(Date.now() - applied, 'Active within 10 seconds').toBeLessThanOrEqual(10_000)
    const listed = await call(api, 'GET', `${base}/grants?namespace=${ns}`)
    expect(listed.items?.find((r) => r.name === name), 'the list says the grant is in force')
      .toMatchObject({ phase: 'Active', inForce: true })

    // A live session under it; the second identity suspends the grant and the session ends with grant-suspended.
    const gate = await connect(page, ns, name)
    const first = await newSession(ns, [])
    const suspended = await call(second, 'POST', `${base}/grants/${ns}/${name}/suspend`, { reason: 'Gate check ACC-G04 suspends the grant' })
    expect([suspended.status, suspended.error], `the suspension: ${suspended.message}`).toEqual([202, undefined])
    await appliedAt(ns, name, suspended.changeId ?? '', 5 * 60_000)
    await expect.poll(async () => (await read(REGION, 'accesssession', first, ns))?.status?.endReason,
      { message: 'the session ends within 10 seconds of the suspension being applied', timeout: 10_000, intervals: [500] }).toBe('grant-suspended')
    await expect(gate.locator('#state')).toHaveText('ended: grant-suspended', { timeout: 15_000 })

    // A grant with a two-minute window: its session ends within 30 seconds of notAfter with reason expired.
    const short = await call(api, 'POST', `${base}/grants`, { namespace: ns, target: SHELL, reason: 'Gate check ACC-G04, a two-minute window', notAfter: at(2 * 60_000) })
    expect([short.status, short.error], `the two-minute request: ${short.message}`).toEqual([202, undefined])
    const brief = short.grant?.name ?? ''
    grants.push(brief)
    const notAfter = Date.parse(short.grant?.notAfter ?? '')
    const yes = await call(second, 'POST', `${base}/grants/${ns}/${brief}/approvals`, {})
    expect([yes.status, yes.error], `the approval of the two-minute grant: ${yes.message}`).toEqual([202, undefined])
    await expect.poll(() => phaseOf(ns, brief, yes.changeId ?? ''), { message: 'the two-minute grant Active', timeout: 90_000, intervals: [1_000] }).toBe('Active')
    const gate2 = await connect(page, ns, brief)
    const timed = await newSession(ns, [first])
    await expect.poll(async () => (await read(REGION, 'accesssession', timed, ns))?.status?.endReason,
      { message: 'the session ends with reason expired', timeout: Math.max(notAfter + 30_000 - Date.now(), 1_000), intervals: [1_000] }).toBe('expired')
    expect(Date.now() - notAfter, 'the session ended within 30 seconds of notAfter').toBeLessThanOrEqual(30_000)
    await expect(gate2.locator('#state')).toHaveText('ended: expired', { timeout: 15_000 })

    clean = true
  } finally {
    // Removed through the routes: a suspended grant is resumed first (it cannot be withdrawn while suspended),
    // then every grant is withdrawn and every target deleted. The namespace goes only once no file names it.
    const failures: string[] = []
    for (const name of grants.filter((n) => n !== '')) {
      const row = (await call(api, 'GET', `${base}/grants?namespace=${ns}`)).items?.find((r) => r.name === name)
      if (row?.suspended) {
        const resumed = await call(second, 'POST', `${base}/grants/${ns}/${name}/resume`, {})
        if (resumed.status !== 202) failures.push(`resume ${name}: ${resumed.status} ${resumed.error}`)
        else await appliedAt(ns, name, resumed.changeId ?? '', 5 * 60_000).catch((e: Error) => failures.push(e.message))
      }
      const gone = await call(api, 'DELETE', `${base}/grants/${ns}/${name}`)
      if (gone.status !== 202 && gone.status !== 404) failures.push(`withdraw ${name}: ${gone.status} ${gone.error}`)
    }
    for (const name of targets) {
      await expect.poll(async () => [202, 404].includes((await call(api, 'DELETE', `${base}/targets/${ns}/${name}`)).status),
        { message: `the target ${name} deleted once no grant names it`, timeout: 5 * 60_000, intervals: [5_000] }).toBe(true)
        .catch((e: Error) => failures.push(e.message))
    }
    if (failures.length === 0) {
      await expect.poll(async () => (await kubectl(REGION, ['-n', ns, 'get', 'accessgrants,accesstargets', '-o', 'name'])).trim(),
        { message: 'Flux pruned the grants and targets of the run', timeout: 5 * 60_000, intervals: [5_000] }).toBe('')
      await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
    }
    if (clean) expect(failures, 'the run removed what it wrote').toEqual([])
  }
})
