// Gate check CMP-G15 (CMP-093): the Security tab of the posture hub. The Vulnerabilities view lists every workload
// route R12 lists, each count as the route gives it and n/a for a workload no report names; the tile Not scanned
// keeps exactly the rows that show n/a, none of which shows the mark of a workload within its deadline; a scanned
// workload opens its images and their vulnerabilities. The expected values come from the compliance routes of the
// Sovereign, read beside the page, never from the page.
import { test, expect, consoleURL } from '../fixtures.ts'
import type { APIRequestContext } from '@playwright/test'

interface Counts {
  critical: number
  high: number
}
interface WorkloadRow {
  subject: { cluster: string; namespace: string; kind: string; name: string }
  scanned: boolean
  counts: Counts
  criticalOverdue: number
  fixable: number
}
interface Page<T> {
  items: T[]
  nextCursor: string
  summary: { criticalOverdue: number; highOverdue: number; fixable: number; notScanned: number }
}

async function getJSON<T>(api: APIRequestContext, p: string): Promise<T> {
  const r = await api.get(consoleURL(p), { headers: { Accept: 'application/json' } })
  expect(r.status(), `GET ${p}`).toBe(200)
  return (await r.json()) as T
}

/** Every row of a view of R12, page after page, and the summary of the scope. */
async function allRows<T>(api: APIRequestContext, base: string, query: string): Promise<{ items: T[]; summary: Page<T>['summary'] }> {
  const items: T[] = []
  let cursor = ''
  for (;;) {
    const p = await getJSON<Page<T>>(api, `${base}/vulnerabilities?${query}&limit=500${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}`)
    items.push(...p.items)
    if (!(cursor = p.nextCursor)) return { items, summary: p.summary }
  }
}

const idOf = (r: WorkloadRow) => `${r.subject.cluster}/${r.subject.namespace || '_'}/${r.subject.kind}/${r.subject.name}`

test('CMP-G15 The Vulnerabilities view lists every workload of route R12 with its counts, the tile Not scanned keeps the rows that show n/a and none of them shows a mark, and a scanned workload opens its images and their vulnerabilities', async ({ page }) => {
  const api = page.request
  const { deploymentId } = await getJSON<{ deploymentId: string }>(api, '/api/v1/sovereign/self')
  const base = `/api/v1/sovereigns/${encodeURIComponent(deploymentId)}/compliance`
  const { cluster } = await getJSON<{ cluster: string }>(api, `${base}/posture`)
  const { items: workloads, summary } = await allRows<WorkloadRow>(api, base, 'view=workloads')
  const scanned = workloads.filter((w) => w.scanned)
  expect(workloads.length, 'route R12 lists the workloads of the Sovereign').toBeGreaterThan(0)
  expect(scanned.length, 'the scanner has reported on a workload').toBeGreaterThan(0)

  await page.goto('/posture/security/vulnerabilities')
  await expect(page.getByTestId('posture-vulnerabilities')).toBeVisible()
  await expect(page.getByTestId('posture-vuln-cluster')).toHaveText(`Figures of the cluster ${cluster}: the vulnerability route reads that cluster only.`)
  const rows = page.getByTestId('posture-vuln-workloads-row')
  await expect(rows).toHaveCount(workloads.length)

  // Each count as the route gives it; a workload no report names reads n/a in every count and in its deadline.
  for (const w of workloads.slice(0, 50)) {
    const row = page.locator(`[data-testid="posture-vuln-workloads-row"][data-key="${idOf(w)}"]`)
    await expect(row.locator('[data-col="workload"]')).toHaveText(`${w.subject.kind} ${w.subject.namespace || '_'}/${w.subject.name}`)
    await expect(row.locator('[data-col="critical"]')).toHaveText(w.scanned ? String(w.counts.critical) : 'n/a')
    await expect(row.locator('[data-col="high"]')).toHaveText(w.scanned ? String(w.counts.high) : 'n/a')
    await expect(row.locator('[data-col="criticalOverdue"]')).toHaveText(w.scanned ? String(w.criticalOverdue) : 'n/a')
    await expect(row.locator('[data-col="fixable"]')).toHaveText(w.scanned ? String(w.fixable) : 'n/a')
    if (!w.scanned) await expect(row.locator('[data-col="deadline"]')).toHaveText('n/a')
  }
  await expect(page.getByTestId('posture-tile-vuln-not-scanned-value')).toHaveText(String(summary.notScanned))
  await expect(page.getByTestId('posture-tile-vuln-critical-overdue-value')).toHaveText(String(summary.criticalOverdue))
  await expect(page.getByTestId('posture-tile-vuln-fixable-value')).toHaveText(String(summary.fixable))

  // The tile Not scanned is a filter: exactly the rows no report names, each n/a, none with the mark.
  await page.getByTestId('posture-tile-vuln-not-scanned').click()
  await expect(page).toHaveURL(/[?&]tile=not-scanned(&|$)/)
  const unscanned = workloads.filter((w) => !w.scanned)
  await expect(rows).toHaveCount(unscanned.length)
  if (unscanned.length === 0) {
    await expect(page.getByTestId('posture-vuln-workloads-empty')).toHaveText('No workload of this view matches the filters.')
  }
  for (const cell of await page.locator('[data-testid="posture-vuln-workloads-row"] [data-col="critical"]').allTextContents()) {
    expect(cell, 'a workload the tile keeps reads n/a').toBe('n/a')
  }
  await expect(page.locator('[data-testid="posture-vuln-workloads"] [data-tone="good"]')).toHaveCount(0)
  await expect(page.getByTestId('posture-vuln-workloads')).not.toContainText('✓')
  await page.getByTestId('posture-tile-vuln-not-scanned').click()
  await expect(page).not.toHaveURL(/[?&]tile=/)
  await expect(rows).toHaveCount(workloads.length)

  // A scanned workload opens its images and their vulnerabilities, as R12 lists them at the scope of the workload.
  const first = scanned[0]
  const scope = `scope=workload&scopeId=${encodeURIComponent(idOf(first))}`
  const { items: images } = await allRows<{ image: string }>(api, base, `${scope}&view=images`)
  const { items: vulns } = await allRows<{ id: string }>(api, base, `${scope}&view=vulnerabilities`)
  await page.locator(`[data-testid="posture-vuln-workloads-row"][data-key="${idOf(first)}"]`).click()
  await expect(page).toHaveURL(/[?&]open=/)
  await expect(page.getByTestId('posture-vuln-drawer')).toBeVisible()
  if (images.length === 0) {
    await expect(page.getByTestId('posture-vuln-drawer-no-images')).toHaveText('No image of this workload has a vulnerability.')
  } else {
    await expect(page.getByTestId('posture-vuln-drawer-image')).toHaveCount(images.length)
    await expect(page.getByTestId('posture-vuln-drawer-image').first().locator('td').first()).toHaveText(images[0].image)
  }
  if (vulns.length === 0) {
    await expect(page.getByTestId('posture-vuln-drawer-none')).toHaveText('No vulnerability in the images of this workload.')
  } else {
    await expect(page.getByTestId('posture-vuln-drawer-vuln')).toHaveCount(vulns.length)
    await expect(page.getByTestId('posture-vuln-drawer-vuln').first().locator('td').first()).toHaveText(vulns[0].id)
  }
})
