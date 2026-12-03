// Gate check CTL-G05 (CTL-360): no poll on the main views. The Applications page, with the
// Sovereign's state stream connected, reads its list once and then only when the stream says something changed;
// an Application created from a second session reaches the open page within 5 seconds of its creation timestamp.
import { test, expect, consoleURL, regionKubectl } from '../fixtures.ts'
import type { APIRequestContext, Request } from '@playwright/test'

const APPS = '/api/v1/sovereign/apps'
const STREAM = /^\/api\/v1\/sovereigns\/[^/]+\/k8s\/stream$/
const QUIET_MS = 60_000
const ROW_BUDGET_MS = 5_000
/** The Blueprint the acceptance suite installs (ACCEPT_BLUEPRINT of tests/acceptance/sovereign). */
const BLUEPRINT = 'bp-wordpress-tenant'

const path = (r: Request) => new URL(r.url()).pathname

async function getJSON<T>(api: APIRequestContext, p: string): Promise<T> {
  const r = await api.get(consoleURL(p), { headers: { Accept: 'application/json' } })
  expect(r.status(), `GET ${p}`).toBe(200)
  return (await r.json()) as T
}

/** The creation timestamp of an Application in region a, or '' while the cluster has none of that name. */
async function createdAt(namespace: string, name: string): Promise<string> {
  const r = await regionKubectl('a', ['get', 'applications.apps.openova.io', '-n', namespace, name, '-o', 'jsonpath={.metadata.creationTimestamp}'])
  if (r.code !== 0) {
    if (/NotFound|not found/.test(r.stderr)) return ''
    throw new Error(`kubectl get application ${namespace}/${name} exited ${r.code}: ${r.stderr.trim()}`)
  }
  return r.stdout.trim()
}

test('CTL-G05 With the state stream connected the Applications page reads /api/v1/sovereign/apps once in 60 seconds, and an Application created from a second session shows its row within 5 seconds of its creation timestamp', async ({ page, signIn }) => {
  test.setTimeout(20 * 60_000)
  const reads: number[] = []
  const streams: string[] = []
  page.on('request', (r) => {
    if (r.method() === 'GET' && path(r) === APPS) reads.push(Date.now())
    if (STREAM.test(path(r))) streams.push(r.url())
  })
  const opened = page.waitForResponse((r) => STREAM.test(new URL(r.url()).pathname))
  await page.goto('/apps')
  await expect(page.getByTestId('sov-apps-grid')).toBeVisible()
  const stream = await opened
  expect(stream.status(), 'the state stream of the Sovereign answers 200').toBe(200)
  const kinds = (new URL(stream.url()).searchParams.get('kinds') ?? '').split(',')
  expect(kinds, 'the stream carries the kinds the list is read from').toEqual(expect.arrayContaining(['application', 'helmrelease', 'httproute']))
  await expect.poll(() => reads.length, { message: `the first read of ${APPS}` }).toBeGreaterThan(0)

  // Part 1: a minute of quiet. The one read is the page's first; the stream is the one opened above, never reopened.
  await page.waitForTimeout(QUIET_MS)
  expect(reads.length, `reads of ${APPS} in ${QUIET_MS / 1000} s with the stream connected, the first included`).toBe(1)
  expect(streams.length, 'the state stream stayed connected (no second connection)').toBe(1)

  // Part 2: a second session creates an Application; the open page shows its row within the budget.
  const second = await signIn('second')
  const api = second.request
  const { organizations } = await getJSON<{ organizations: Array<{ name: string; ready: boolean; platform: boolean }> }>(api, '/api/v1/refs/organizations')
  const org = organizations.find((o) => o.ready && !o.platform)
  expect(org, 'a ready customer Organization to install into (GET /api/v1/refs/organizations)').toBeTruthy()
  const ns = org?.name ?? ''
  const name = `g05-${Date.now().toString(36)}`
  const { deploymentId } = await getJSON<{ deploymentId: string }>(api, '/api/v1/sovereign/self')
  try {
    const created = await api.post(consoleURL('/catalyst/v1/apps/instances'), {
      headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
      data: { blueprint: BLUEPRINT, org: ns, name },
    })
    expect([201, 202], `POST /catalyst/v1/apps/instances ${name}: ${await created.text()}`).toContain(created.status())
    const card = page.getByTestId(`sov-app-card-${name}`)
    await card.waitFor({ state: 'visible', timeout: 15 * 60_000 })
    const rowAt = Date.now()
    const ts = await createdAt(ns, name)
    expect(ts, `Application ${ns}/${name} exists in region a`).not.toBe('')
    const lag = rowAt - Date.parse(ts)
    expect(lag, `the row of ${name} appeared ${lag} ms after its creation timestamp ${ts}`).toBeLessThanOrEqual(ROW_BUDGET_MS)
  } finally {
    // The fixture leaves nothing behind: the Application is deleted through its own route and is gone from the cluster.
    const del = await api.delete(consoleURL(`/api/v1/sovereigns/${encodeURIComponent(deploymentId)}/applications/${encodeURIComponent(name)}?namespace=${encodeURIComponent(ns)}`))
    if (del.status() !== 404) {
      expect([200, 202], `DELETE Application ${ns}/${name}: ${await del.text()}`).toContain(del.status())
      await expect.poll(() => createdAt(ns, name), { timeout: 10 * 60_000, intervals: [5_000], message: `Application ${ns}/${name} is gone` }).toBe('')
    }
  }
})
