// Gate check CMP-G21 (CMP-123): the Frameworks tab of the posture hub. It lists every framework route R15 returns
// to the session of the gate, in the route's order, a draft marked; each count of controls reads the route's
// number, none when the framework lists no control the platform assesses, n/a when the route gives a reason; the
// title opens the framework with one row per control, a control not measured reads n/a and shows no mark, and a
// control opens its checks. The expected values come from the compliance routes of the Sovereign, read beside the
// page, never from the page.
import { test, expect, consoleURL } from '../fixtures.ts'
import type { APIRequestContext, Locator } from '@playwright/test'

interface Framework {
  id: string
  title: string
  type: string
  draft: boolean
  coverage: number | null
  controls: { pass: number; fail: number; notMeasured: number }
  reason?: string
}
interface Control {
  id: string
  status: string
  checks: Array<{ id: string }>
}

async function get(api: APIRequestContext, p: string) {
  return api.get(consoleURL(p), { headers: { Accept: 'application/json' } })
}

async function getJSON<T>(api: APIRequestContext, p: string): Promise<T> {
  const r = await get(api, p)
  expect(r.status(), `GET ${p}`).toBe(200)
  return (await r.json()) as T
}

/** The text a count tile of a framework reads for the route's answer. */
function countText(f: Framework, n: number): string {
  if (f.reason) return 'n/a'
  return f.controls.pass + f.controls.fail + f.controls.notMeasured === 0 ? 'none' : String(n)
}

async function expectFigures(root: Locator, f: Framework) {
  await expect(root.getByTestId(`posture-tile-fw-${f.id}-pass-value`)).toHaveText(countText(f, f.controls.pass))
  await expect(root.getByTestId(`posture-tile-fw-${f.id}-fail-value`)).toHaveText(countText(f, f.controls.fail))
  await expect(root.getByTestId(`posture-tile-fw-${f.id}-not-measured-value`)).toHaveText(countText(f, f.controls.notMeasured))
  await expect(root.getByTestId(`posture-tile-fw-${f.id}-coverage-value`)).toHaveText(f.coverage === null ? 'n/a' : `${f.coverage}%`)
  if (f.reason) await expect(root.getByTestId(`posture-tile-fw-${f.id}-pass-reason`)).toHaveText(`${f.reason}.`)
}

test('CMP-G21 The Frameworks tab lists every framework route R15 returns to the session with its counts of controls, a draft marked; a framework opens with one row per control, a control not measured reads n/a with no mark, and a control opens its checks', async ({ page }) => {
  const api = page.request
  const { deploymentId } = await getJSON<{ deploymentId: string }>(api, '/api/v1/sovereign/self')
  const base = `/api/v1/sovereigns/${encodeURIComponent(deploymentId)}/compliance`
  const { cluster } = await getJSON<{ cluster: string }>(api, `${base}/posture`)
  // The server decides who sees a draft: a session it refuses drafts=true to is shown none.
  const withDrafts = await get(api, `${base}/frameworks?drafts=true`)
  expect([200, 403], `GET ${base}/frameworks?drafts=true`).toContain(withDrafts.status())
  const drafts = withDrafts.status() === 200 ? '?drafts=true' : ''
  const { items: frameworks } = drafts ? ((await withDrafts.json()) as { items: Framework[] }) : await getJSON<{ items: Framework[] }>(api, `${base}/frameworks`)

  await page.goto('/posture')
  await page.getByTestId('posture-tab-frameworks').click()
  await expect(page).toHaveURL(/\/posture\/frameworks(\?|$)/)
  await expect(page.getByTestId('posture-frameworks')).toBeVisible()
  await expect(page.getByTestId('posture-fw-cluster')).toHaveText(`Frameworks judged on the cluster ${cluster}: the frameworks route reads that cluster only.`)
  if (frameworks.length === 0) {
    await expect(page.getByTestId('posture-fw-none')).toHaveText('The compliance model has no framework that this session may see in this scope.')
    return
  }
  const cards = page.getByTestId('posture-fw')
  await expect(cards).toHaveCount(frameworks.length)
  expect(await cards.evaluateAll((cs) => cs.map((c) => c.getAttribute('data-id')))).toEqual(frameworks.map((f) => f.id))
  await expect(page.getByTestId('posture-fw-draft')).toHaveCount(frameworks.filter((f) => f.draft).length)
  for (const f of frameworks) {
    const card = page.locator(`[data-testid="posture-fw"][data-id="${f.id}"]`)
    await expect(card.getByTestId('posture-fw-open')).toHaveText(f.title)
    await expectFigures(card, f)
  }

  // The title opens a framework whose controls the route judges: one row per control, the status as the route gives it.
  const f = frameworks.find((x) => !x.reason) ?? frameworks[0]
  const { controls } = await getJSON<{ controls: Control[] }>(api, `${base}/frameworks/${encodeURIComponent(f.id)}${drafts}`)
  await page.locator(`[data-testid="posture-fw"][data-id="${f.id}"]`).getByTestId('posture-fw-open').click()
  await expect(page).toHaveURL(new RegExp(`/posture/frameworks/${encodeURIComponent(f.id)}(\\?|$)`))
  await expect(page.getByTestId('posture-fw-title')).toContainText(f.title)
  await expectFigures(page.getByTestId('posture-fw-detail'), f)
  if (f.reason) {
    await expect(page.getByTestId('posture-fw-controls-unknown')).toHaveText(`Not known: ${f.reason}.`)
    return
  }
  const rows = page.getByTestId('posture-fw-controls-row')
  if (controls.length === 0) {
    await expect(page.getByTestId('posture-fw-controls-empty')).toHaveText('The framework lists no control that the platform assesses.')
    return
  }
  await expect(rows).toHaveCount(controls.length)
  for (const c of controls.slice(0, 50)) {
    const row = page.locator(`[data-testid="posture-fw-controls-row"][data-key="${c.id}"]`)
    const status = row.locator('[data-col="status"]')
    await expect(status).toHaveText(c.status === 'pass' ? '✓ pass' : c.status === 'fail' ? '✗ fail' : 'n/a')
    if (c.status !== 'pass' && c.status !== 'fail') await expect(status.locator('[data-mark]')).toHaveCount(0)
  }

  // A control opens its checks: one section per check of a mapped control, the benchmark's sentence for a native one.
  const c = controls[0]
  await page.locator(`[data-testid="posture-fw-controls-row"][data-key="${c.id}"]`).click()
  await expect(page).toHaveURL(/[?&]open=/)
  await expect(page.getByTestId('posture-drawer')).toBeVisible()
  if (f.type === 'native') {
    await expect(page.getByTestId('posture-fw-native')).toHaveText(`The scanner's benchmark report of the cluster ${cluster} judges this control: it names no check of the compliance model and no workload.`)
  } else {
    await expect(page.getByTestId('posture-fw-check')).toHaveCount(c.checks.length)
    expect(await page.getByTestId('posture-fw-check').evaluateAll((cs) => cs.map((s) => s.getAttribute('data-id')))).toEqual(c.checks.map((k) => k.id))
  }
})
