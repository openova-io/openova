// Gate check CMP-G05 (CMP-052): the posture hub opens, a tile filters, a workload opens, and the address restores the
// view. The expected values come from the compliance routes of the Sovereign, read beside the page, never from the page.
import { test, expect, consoleURL } from '../fixtures.ts'
import type { APIRequestContext } from '@playwright/test'

interface SubjectRow {
  subject: { cluster: string; namespace: string; kind: string; name: string }
  mandatoryFailing: number
}

async function getJSON<T>(api: APIRequestContext, p: string): Promise<T> {
  const r = await api.get(consoleURL(p), { headers: { Accept: 'application/json' } })
  expect(r.status(), `GET ${p}`).toBe(200)
  return (await r.json()) as T
}

test('CMP-G05 The posture hub opens with a Posture tile, the tile Mandatory checks failing filters by the address, the first workload opens with one row per check, and a reload restores the view', async ({ page }) => {
  const api = page.request
  const { deploymentId } = await getJSON<{ deploymentId: string }>(api, '/api/v1/sovereign/self')
  const base = `/api/v1/sovereigns/${encodeURIComponent(deploymentId)}/compliance`
  // The page lists the first 100 subjects of the Sovereign; the model has one row per check.
  const { items: subjects } = await getJSON<{ items: SubjectRow[] }>(api, `${base}/subjects?limit=100`)
  const { items: checks } = await getJSON<{ items: Array<{ id: string }> }>(api, `${base}/checks`)
  const { overall, axes } = await getJSON<{ overall: number | null; axes: Array<{ value: number | null; reason: string }> }>(api, `${base}/posture`)
  expect(subjects.length, 'the Sovereign has subjects judged by the compliance model').toBeGreaterThan(0)
  expect(checks.length, 'the compliance model has checks').toBeGreaterThan(0)

  // The Posture tile is overall of the posture route; n/a carries the reason of the first axis not measured.
  await page.goto('/posture')
  await expect(page.getByTestId('posture-hub')).toBeVisible()
  await expect(page.getByTestId('posture-tile-posture-value')).toHaveText(overall === null ? 'n/a' : String(overall))
  if (overall === null) {
    await expect(page.getByTestId('posture-tile-posture-reason')).toHaveText(axes.find((a) => a.value === null && a.reason)?.reason ?? 'No axis of this scope is measured.')
  }

  // A tile is a filter: the address gains tile=, the table keeps the workloads with a mandatory check failing.
  const rows = page.getByTestId('posture-workloads-row')
  await expect(rows).toHaveCount(subjects.length)
  await page.getByTestId('posture-tile-mandatory').click()
  await expect(page).toHaveURL(/[?&]tile=mandatory(&|$)/)
  await expect(rows).toHaveCount(subjects.filter((s) => s.mandatoryFailing > 0).length)
  for (const cell of await page.locator('[data-testid="posture-workloads-row"] [data-col="mandatory"]').allTextContents()) {
    expect(Number(cell), 'a workload the tile keeps has a mandatory check failing').toBeGreaterThan(0)
  }
  await page.getByTestId('posture-tile-mandatory').click()
  await expect(page).not.toHaveURL(/[?&]tile=/)
  await expect(rows).toHaveCount(subjects.length)

  // The first workload narrows the hub to it: one row per check of the model.
  const first = await rows.first().getAttribute('data-key')
  await rows.first().click()
  await expect(page).toHaveURL(/[?&]wl=/)
  const panel = page.getByTestId('posture-workload')
  await expect(panel).toHaveAttribute('data-wl', first ?? '')
  await expect(page.getByTestId('posture-checks-of-workload-row')).toHaveCount(checks.length)

  // The address is the view.
  const address = page.url()
  await page.reload()
  await expect(page).toHaveURL(address)
  await expect(panel).toHaveAttribute('data-wl', first ?? '')
  await expect(page.getByTestId('posture-checks-of-workload-row')).toHaveCount(checks.length)
})
