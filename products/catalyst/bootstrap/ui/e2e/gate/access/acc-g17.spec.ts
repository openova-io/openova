// Gate check ACC-G17, the console of the access tool (ACC-122), in the primary region and a namespace of its own.
// A target is written through the route; the run's user opens /access, sees the target in its row and asks for
// access through the row's dialog. On the tab Requests the request waits with Approve disabled and the reason
// shown to its own requester; the second identity approves it from its row in a browser of its own. On the tab My
// access of the first page the grant reads Active within 10 seconds of its object being Active, without a reload
// of the page. Connect opens the access client in a new tab, where the session starts; the tab Sessions lists
// that session with the phase its object carries. Everything the run wrote is removed through the routes, and the
// namespace only once its files are gone.

import type { APIRequestContext, Page } from '@playwright/test'
import { test, expect, consoleURL } from '../fixtures.ts'
import { apply, kubectl, read } from './helpers.ts'

const REGION = 'a' // the access controller runs in the primary region only
const IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20'
const TARGET = 'g17-shell'

interface Answer { status: number; error?: string; message?: string; changeId?: string; items?: Array<{ name: string; target: string; suspended: boolean }> }
interface Grant { metadata?: { annotations?: Record<string, string>; generation?: number }; status?: { phase?: string; observedGeneration?: number } }

/** One call of an access route; the answer's body with its status. */
async function call(api: APIRequestContext, method: 'GET' | 'PUT' | 'DELETE', path: string, data?: object): Promise<Answer> {
  const r = await api.fetch(consoleURL(path), { method, headers: { Accept: 'application/json', 'Content-Type': 'application/json' }, data })
  const text = await r.text()
  try {
    return { status: r.status(), ...(JSON.parse(text) as Omit<Answer, 'status'>) }
  } catch {
    throw new Error(`${method} ${path} answered ${r.status()} with a body that is not JSON: ${text.slice(0, 300)}`)
  }
}

/** The phase of the grant once the primary region applied change changeId of it, or '' before. */
async function phaseOf(ns: string, name: string, changeId: string): Promise<string> {
  const g = (await read(REGION, 'accessgrant', name, ns)) as Grant | null
  if (g?.metadata?.annotations?.['catalyst.openova.io/change-id'] !== changeId) return ''
  if (g.status?.observedGeneration !== g.metadata?.generation) return ''
  return g.status?.phase ?? ''
}

/** The row of the access page whose data-key is ns/name. */
const row = (page: Page, testid: string, key: string) => page.locator(`[data-testid="${testid}"][data-key="${key}"]`)

test('ACC-G17 Console: a target in its row, access requested through its dialog, Approve disabled for the requester with the reason, approved by a second person from the row, Active on My access within 10 seconds without a reload, Connect opening the access client in a new tab, and the session listed with its phase', async ({ page, signIn }) => {
  test.setTimeout(20 * 60_000)
  const ns = `acc-g17-${Date.now().toString(36)}`
  const self = (await (await page.request.get(consoleURL('/api/v1/sovereign/self'))).json()) as { deploymentId?: string }
  expect(self.deploymentId, 'the Sovereign names its deployment').toBeTruthy()
  const base = `/api/v1/sovereigns/${encodeURIComponent(self.deploymentId ?? '')}/access`
  const api = page.request
  let wrote = false
  let clean = false
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    const hardened = { allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: { drop: ['ALL'] } }
    await apply(REGION, [{ apiVersion: 'v1', kind: 'Pod', metadata: { name: 'acc-g17', namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g17' } }, spec: {
      automountServiceAccountToken: false, securityContext: { runAsNonRoot: true, runAsUser: 10001, seccompProfile: { type: 'RuntimeDefault' } },
      containers: [{ name: 'main', image: IMAGE, command: ['sleep', '1800'], securityContext: hardened, resources: { requests: { cpu: '10m', memory: '16Mi' }, limits: { memory: '64Mi' } } }] } }], false)
    const put = await call(api, 'PUT', `${base}/targets/${ns}/${TARGET}`, { spec: {
      kind: 'pod', displayName: 'Gate check ACC-G17', pod: { selector: { 'app.kubernetes.io/name': 'acc-g17' } },
      policy: { approval: { required: true, count: 1 }, maxDuration: '1h', requesters: { minTier: 'admin' } } } })
    expect([put.status, put.error], `PUT target: ${put.message}`).toEqual([202, undefined])
    wrote = true
    const ready = async (kind: string, name: string) =>
      ((await read(REGION, kind, name, ns))?.status?.conditions ?? []).some((c) => c.type === 'Ready' && c.status === 'True')
    await expect.poll(async () => (await ready('accesstarget', TARGET)) && ready('pod', 'acc-g17'),
      { message: 'the target and its pod Ready', timeout: 5 * 60_000, intervals: [2_000] }).toBe(true)

    // The tab Targets: the target in its row; access requested through the row's dialog.
    await page.goto(consoleURL('/access'))
    await page.evaluate(() => { (window as unknown as { __accG17: boolean }).__accG17 = true })
    const target = row(page, 'access-target-row', `${ns}/${TARGET}`)
    await expect(target, 'the target in its row').toBeVisible({ timeout: 60_000 })
    await target.getByTestId('access-target-request').click()
    await page.getByTestId('access-request-reason').fill('Gate check ACC-G17, a pod session asked for in the console')
    await page.getByTestId('infrastructure-modal-access-request-primary').click()
    await expect(page.getByTestId('access-request-sent'), 'the dialog shows the answer of the route: the request waits').toContainText('requested, 0 of 1 approvals given', { timeout: 30_000 })
    await page.getByTestId('infrastructure-modal-access-request-primary').click()
    const listed = await call(api, 'GET', `${base}/grants?namespace=${ns}`)
    const mine = listed.items?.filter((g) => g.target === TARGET) ?? []
    expect(mine, 'one grant of the run').toHaveLength(1)
    const name = mine[0].name
    const key = `${ns}/${name}`

    // The tab Requests: Approve disabled for the requester, with the reason.
    await page.getByTestId('access-tab-requests').click()
    const waiting = row(page, 'access-request-row', key)
    await expect(waiting, 'the request in its row').toBeVisible({ timeout: 5 * 60_000 })
    await expect(waiting.getByTestId('access-request-approve')).toBeDisabled()
    await expect(waiting.getByTestId('access-request-approve-reason')).toHaveText('You asked for this access; another person approves it.')

    // The second identity approves from the row; the answer names the change.
    const other = await (await signIn('second')).newPage()
    await other.goto(consoleURL('/access/requests'))
    const theirs = row(other, 'access-request-row', key)
    await expect(theirs.getByTestId('access-request-approve'), 'Approve enabled for the second identity').toBeEnabled({ timeout: 60_000 })
    const answered = other.waitForResponse((r) => r.request().method() === 'POST' && r.url().endsWith(`/access/grants/${ns}/${name}/approvals`))
    await theirs.getByTestId('access-request-approve').click()
    const approval = await answered
    expect(approval.status(), 'the approval accepted').toBe(202)
    const changeId = ((await approval.json()) as { changeId?: string }).changeId ?? ''

    // The tab My access of the first page: Active within 10 seconds of the object, without a reload.
    await page.getByTestId('access-tab-mine').click()
    await expect.poll(() => phaseOf(ns, name, changeId), { message: 'the grant Active in the primary region', timeout: 5 * 60_000, intervals: [1_000] }).toBe('Active')
    const active = Date.now()
    const granted = row(page, 'access-mine-row', key)
    await expect(granted.getByTestId('access-mine-state'), 'Active on My access within 10 seconds').toContainText('Active', { timeout: 10_000 })
    expect(Date.now() - active, 'Active within 10 seconds of the object').toBeLessThanOrEqual(10_000)
    expect(await page.evaluate(() => (window as unknown as { __accG17?: boolean }).__accG17), 'the page was not reloaded').toBe(true)

    // Connect opens the access client in a new tab; the session starts there.
    const connect = granted.getByTestId('access-mine-connect')
    await expect(connect).toHaveAttribute('target', '_blank')
    const opened = page.context().waitForEvent('page')
    await connect.click()
    const gate = await opened
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    const sessions = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ').filter(Boolean)
    expect(sessions, 'one session in the namespace').toHaveLength(1)

    // The tab Sessions lists that session with the phase its object carries.
    await page.getByTestId('access-tab-sessions').click()
    const phase = ((await read(REGION, 'accesssession', sessions[0], ns))?.status?.phase) ?? ''
    expect(phase, 'the session object has a phase').not.toBe('')
    await expect(row(page, 'access-session-row', `${ns}/${sessions[0]}`).getByTestId('access-session-phase'), 'the session listed with its phase').toHaveText(phase, { timeout: 30_000 })
    await gate.close()
    clean = true
  } finally {
    // Removed through the routes: every grant of the run is withdrawn, then the target deleted. The namespace
    // goes only once no file names it.
    const failures: string[] = []
    if (wrote) {
      for (const g of (await call(api, 'GET', `${base}/grants?namespace=${ns}`)).items ?? []) {
        const gone = await call(api, 'DELETE', `${base}/grants/${ns}/${g.name}`)
        if (gone.status !== 202 && gone.status !== 404) failures.push(`withdraw ${g.name}: ${gone.status} ${gone.error}`)
      }
      await expect.poll(async () => [202, 404].includes((await call(api, 'DELETE', `${base}/targets/${ns}/${TARGET}`)).status),
        { message: 'the target deleted once no grant names it', timeout: 5 * 60_000, intervals: [5_000] }).toBe(true)
        .catch((e: Error) => failures.push(e.message))
      if (failures.length === 0)
        await expect.poll(async () => (await kubectl(REGION, ['-n', ns, 'get', 'accessgrants,accesstargets', '-o', 'name'])).trim(),
          { message: 'Flux pruned the grants and targets of the run', timeout: 5 * 60_000, intervals: [5_000] }).toBe('')
    }
    if (failures.length === 0) await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
    if (clean) expect(failures, 'the run removed what it wrote').toEqual([])
  }
})
