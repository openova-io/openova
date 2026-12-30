// Gate check CMP-G10 (CMP-082): the waiver flow on the screen with two users. The run's user (A) requests a waiver
// on a seeded workload from its failing row; a second sovereign-admin (B), in a second browser context, finds it
// under "Waiting for me" and approves it; A's open page shows the check waived without a reload, by the compliance
// stream. The expected values come from the routes of the Sovereign, read beside the page, never from the page.
import { writeFileSync } from 'node:fs'
import { test, expect, consoleURL, regionKubectl } from '../fixtures.ts'
import type { APIRequestContext, Request } from '@playwright/test'

/** The check the seed fails, and the seed: a Deployment of no replica, as the acceptance suite seeds it. */
const CHECK = 'multi-replica-drainability'
const SEED = 'cmp-bad'
const DAY_MS = 86_400_000
const STREAM = /^\/api\/v1\/sovereigns\/[^/]+\/compliance\/stream$/

const seedManifest = (namespace: string, image: string) => JSON.stringify({
  apiVersion: 'apps/v1', kind: 'Deployment',
  metadata: { name: SEED, namespace, labels: { 'app.kubernetes.io/managed-by': 'flux', 'kustomize.toolkit.fluxcd.io/name': 'cmp-gate' } },
  spec: { replicas: 0, selector: { matchLabels: { app: SEED } }, template: {
    metadata: { labels: { app: SEED, 'policy.cilium.io/enforced': 'true' } },
    spec: { containers: [{ name: 'main', image, livenessProbe: { tcpSocket: { port: 8080 } }, readinessProbe: { tcpSocket: { port: 8080 } },
      resources: { requests: { cpu: '10m', memory: '16Mi' } } }] } } },
})

async function getJSON<T>(api: APIRequestContext, p: string): Promise<T> {
  const r = await api.get(consoleURL(p), { headers: { Accept: 'application/json' } })
  expect(r.status(), `GET ${p}`).toBe(200)
  return (await r.json()) as T
}

/** The result of the check on the seed in route R5, or '' while the subject is not there. */
async function resultOf(api: APIRequestContext, subject: string): Promise<string> {
  const r = await api.get(consoleURL(subject), { headers: { Accept: 'application/json' } })
  if (r.status() !== 200) return ''
  const { findings } = (await r.json()) as { findings: Array<{ check: string; result: string }> }
  return findings.find((f) => f.check === CHECK)?.result ?? ''
}

test('CMP-G10 A requests a waiver on the failing row of a seeded workload, B finds it under Waiting for me in a second browser and approves it, and A sees the check waived without a reload', async ({ page, signIn }) => {
  test.setTimeout(30 * 60_000)
  const api = page.request
  const { deploymentId } = await getJSON<{ deploymentId: string }>(api, '/api/v1/sovereign/self')
  const id = encodeURIComponent(deploymentId)
  const base = `/api/v1/sovereigns/${id}/compliance`
  const { cluster } = await getJSON<{ cluster: string }>(api, `${base}/posture`)
  expect(cluster, 'the Sovereign posture names the cluster of the API').not.toBe('')
  // The model that judges a request: the reason codes and the longest waiver the dialog must offer.
  const models = await getJSON<{ cluster: string; items: Array<{ metadata: { name: string }; cluster?: string; spec: { waivers?: { maxDays: number; reasonCodes: string[] } } }> }>(api, `/api/v1/sovereigns/${id}/k8s/compliancemodel`)
  const waivers = models.items.find((m) => m.metadata.name === 'default' && (m.cluster ?? models.cluster) === models.cluster)?.spec.waivers
  expect(waivers, `the compliance model of region ${models.cluster} has a waivers block`).toBeTruthy()
  const { maxDays, reasonCodes } = waivers ?? { maxDays: 0, reasonCodes: [] }

  const ns = `cmp-g10-${Date.now().toString(36)}`
  const image = await regionKubectl('a', ['-n', 'kyverno', 'get', 'deploy', '-o', 'jsonpath={.items[0].spec.template.spec.containers[0].image}'])
  expect(image.code, `the image of the policy engine: ${image.stderr}`).toBe(0)
  const manifest = test.info().outputPath('seed.json')
  writeFileSync(manifest, seedManifest(ns, image.stdout.trim()))
  const second = await signIn('second')
  let name = ''
  try {
    expect((await regionKubectl('a', ['create', 'namespace', ns])).code, `namespace ${ns} is created`).toBe(0)
    const applied = await regionKubectl('a', ['-n', ns, 'apply', '-f', manifest])
    expect(applied.code, `the seed is applied: ${applied.stderr}`).toBe(0)
    const subject = `${base}/subjects/${encodeURIComponent(cluster)}/${ns}/Deployment/${SEED}`
    await expect.poll(() => resultOf(api, subject), { timeout: 10 * 60_000, intervals: [5_000], message: `the seed fails ${CHECK} (route R5)` }).toBe('fail')

    // A opens the workload; the page is marked, so that a reload would show.
    const streams: string[] = []
    page.on('request', (r: Request) => void (STREAM.test(new URL(r.url()).pathname) && streams.push(r.url())))
    await page.goto(`/posture?wl=${encodeURIComponent(`${cluster}/${ns}/Deployment/${SEED}`)}`)
    await page.evaluate(() => void ((window as unknown as { cmpG10: string }).cmpG10 = 'not reloaded'))
    const row = page.locator(`[data-testid="posture-checks-of-workload-row"][data-key="${CHECK}"]`)
    await expect(row.locator('[data-col="result"]')).toHaveText('fail')
    await expect(row.getByTestId('posture-request-waiver')).toHaveText('Request waiver')
    await row.getByTestId('posture-request-waiver').click()

    const dialog = page.getByTestId('posture-waiver-dialog')
    await expect(dialog.getByTestId('posture-waiver-model')).toContainText(`the compliance model of region ${models.cluster}, which judges the request`)
    await expect(dialog.getByTestId('posture-waiver-code').locator('option')).toHaveText(['Choose a reason code', ...reasonCodes])
    await expect(dialog.getByTestId('posture-waiver-latest')).toHaveText(`Latest allowed date: ${new Date(Date.now() + maxDays * DAY_MS).toISOString().slice(0, 10)} (${maxDays} days from today).`)
    // Sent empty: each field says why, and nothing is sent.
    await dialog.getByTestId('posture-waiver-send').click()
    await expect(dialog.getByTestId('posture-waiver-code-error')).toHaveText('Choose a reason code.')
    await dialog.getByTestId('posture-waiver-code').selectOption(reasonCodes.includes('fix-scheduled') ? 'fix-scheduled' : reasonCodes[0])
    await dialog.getByTestId('posture-waiver-text').fill(`Gate check CMP-G10 waives its own seed in ${ns}.`)
    await dialog.getByTestId('posture-waiver-expiry').fill(new Date(Date.now() + 2 * DAY_MS).toISOString().slice(0, 10))
    await dialog.getByTestId('posture-waiver-send').click()
    const sent = dialog.getByTestId('posture-waiver-result')
    await expect(sent).toHaveText(/^Sent: the waiver cd-[0-9a-z]+ is committed \(commit [0-9a-f]+\)\./, { timeout: 60_000 })
    name = /cd-[0-9a-z]+/.exec((await sent.textContent()) ?? '')?.[0] ?? ''
    await dialog.getByTestId('posture-waiver-close').click()

    // The regions apply it: A's open row names the pending waiver, by push; the finding still fails.
    await expect(row.locator('[data-col="waiver"]')).toHaveText('Waiver pending', { timeout: 10 * 60_000 })
    await expect(row.locator('[data-col="result"]')).toHaveText('fail')
    const own = await page.context().newPage()
    await own.goto(`/posture/decisions?tile=mine&open=${name}`)
    await expect(own.getByTestId('posture-decision-me')).toHaveText('You asked for this waiver: a second person gives its verdict.')
    await expect(own.getByTestId('posture-decision-approve')).toHaveCount(0)
    await own.close()

    // B, in a second browser context, finds it under Waiting for me and approves it.
    const b = await second.newPage()
    await b.goto(consoleURL('/posture/decisions?tile=waiting'))
    const rowB = b.locator(`[data-testid="posture-decisions-table-row"][data-key="${name}"]`)
    await expect(rowB.locator('[data-col="state"]')).toHaveText('pending')
    await expect(rowB.locator('[data-col="check"]')).toHaveText(CHECK)
    await rowB.click()
    await expect(b.getByTestId('posture-decision-approve')).toHaveText('Approve')
    await b.getByTestId('posture-decision-approve').click()
    const verdict = b.getByTestId('posture-verdict-dialog')
    await verdict.getByTestId('posture-verdict-send').click()
    await expect(verdict.getByTestId('posture-verdict-result')).toHaveText(/^Approved: commit [0-9a-f]+\. The state on this screen changes once the regions have applied the commit\.$/, { timeout: 60_000 })

    // A's open page shows the check waived, without a reload, over the one stream it opened; the API agrees.
    await expect(row.locator('[data-col="result"]')).toHaveText('waived', { timeout: 10 * 60_000 })
    await expect(row.locator('[data-col="waiver"]')).toHaveText('Waiver active')
    expect(await page.evaluate(() => (window as unknown as { cmpG10?: string }).cmpG10), 'the page of A was not reloaded').toBe('not reloaded')
    expect(streams.length, 'the page of A opened the compliance stream once').toBe(1)
    expect(await resultOf(api, subject), 'route R5 shows the check waived').toBe('waived')
  } finally {
    // The run leaves nothing behind: the waiver is revoked by B and the seed's namespace is deleted.
    if (name) {
      const r = await second.request.post(consoleURL(`${base}/decisions/${name}/revocation`), { headers: { 'Content-Type': 'application/json' }, data: { note: 'CMP-G10 cleanup' } })
      expect([202, 409], `revocation of ${name}: ${await r.text()}`).toContain(r.status())
    }
    await regionKubectl('a', ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
