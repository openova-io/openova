// Gate check INF-G12 (INF-260): the Virtual machines page of the cloud view
// (/cloud?view=list&kind=virtual-machines, cloud-list/VirtualMachinesPage.tsx). Its rows are compared with the
// VirtualMachine objects of both regions: name, Organization, flavor, image and the power state asked and
// reported, with the drift marker exactly where the two differ; Remove of a machine under deletion protection is
// disabled and the page says the two steps.
//
// No component of a Sovereign installs a virtual machine, so the block installs its own, as gate check INF-G03
// of the suite does (tests/acceptance/sovereign/internal/suite/check_inf_g03.go, steps 2, 5 and 6): an Organization
// gate-g12 with one Application of bp-virtual-machine under deletion protection, all through the console's routes.
// The page shows the VirtualMachine object, whatever its conditions, so the block waits for the object and not
// for a machine that is ready (INF-G03 judges that). After the tests, passed or failed, it lifts the protection and
// removes the Application, the Organization and the image it added; it does the same first, for what a run that was
// cut off left. Both steps are signed in as the owner with a session of their own, so that the removal never meets
// the end of the run's session.
import { test, expect, consoleURL, regionKubectl } from '../fixtures.ts'
import { apiJSON, asOwner, deleteOrg, orgItems, selfId, until, waitGone } from '../organizations/lib.ts'
import { REGIONS, list, rowDiff, type Obj } from './lib.ts'
import type { Page } from '@playwright/test'

const VIRTUAL_MACHINES = 'virtualmachines.compose.openova.io'
const LABEL_ORGANIZATION = 'catalyst.openova.io/organization'
const POLL = { timeout: 120_000, intervals: [5_000] }

const ORG = 'gate-g12'
const APP = 'g12-vm'
/** The entry the block adds to the image catalogue when that holds no image a machine can boot. */
const IMAGE = 'gate-g12'
const WORKSPACES = 'workspaces.opentofu.m.upbound.io'
const KEEP = 'helm.sh/resource-policy'
const MINUTE = 60_000
/** The longest waits, those of the suite (fixtureWaits, cldG04Wait): a release that waits for its machine holds an edit back. */
const WAIT = { org: 30 * MINUTE, app: 25 * MINUTE, machine: 30 * MINUTE, gone: 15 * MINUTE }
const EVERY = 10_000
const CLEAN_UP = 2 * WAIT.machine + 2 * WAIT.gone
/** The lifetime of the owner's session of a step, in seconds: longer than the step may take. */
const SESSION = 3 * 60 * 60

interface VM extends Omit<Obj, 'spec' | 'status'> {
  spec?: { flavor?: string; image?: string; powerState?: string }
  status?: { powerState?: string }
}

/** The power state the cloud reports, in the words of the asked state; undefined when it reports none known. */
function observed(v: VM): string | undefined {
  const s = (v.status?.powerState ?? '').trim().toLowerCase()
  if (['running', 'active', 'on', 'poweredon'].includes(s)) return 'Running'
  if (['stopped', 'shutoff', 'off', 'poweredoff', 'stop'].includes(s)) return 'Stopped'
  return undefined
}

// An empty string counts as absent, as on the page (vm.ts desiredPower, organization; the reported state).
function expectedCells(v: VM): string[] {
  const desired = v.spec?.powerState || 'Running'
  const o = observed(v)
  const drift = o !== undefined && o !== desired ? 'differs' : ''
  return [
    v.metadata.name,
    v.metadata.labels?.[LABEL_ORGANIZATION] || v.metadata.namespace || '—',
    v.spec?.flavor ?? '—',
    v.spec?.image ?? '—',
    `${desired} / ${v.status?.powerState || '—'}${drift}`,
  ]
}

async function virtualMachines(): Promise<VM[]> {
  return (await Promise.all(REGIONS.map((r) => list(r, VIRTUAL_MACHINES)))).flat() as VM[]
}

async function openPage(page: Page): Promise<void> {
  await page.goto(consoleURL('/cloud?view=list&kind=virtual-machines'))
  await expect(page.getByTestId('cloud-list-view-active-virtual-machines')).toBeVisible({ timeout: 60_000 })
  await expect(page.getByTestId('vm-error'), 'the Virtual machines page reads its lists').toHaveCount(0, { timeout: 90_000 })
  await expect(page.getByTestId('vm-table').or(page.getByTestId('vm-empty'))).toBeVisible({ timeout: 90_000 })
}

/** Sends one request to a console route and wants one of the statuses. */
async function send(page: Page, method: 'POST' | 'PUT' | 'DELETE', path: string, want: number[], data?: object): Promise<void> {
  const r = await page.request.fetch(consoleURL(path), { method, data, timeout: 120_000 })
  if (!want.includes(r.status())) throw new Error(`${method} ${path}: HTTP ${r.status()} (want ${want.join(' or ')}): ${(await r.text()).slice(0, 300)}`)
}

/** The path of the block's Application in the API. */
async function applicationPath(page: Page): Promise<string> {
  return `/api/v1/sovereigns/${encodeURIComponent(await selfId(page))}/applications/${APP}?namespace=${ORG}`
}

const isOwn = (o: Pick<Obj, 'metadata'>) => o.metadata.namespace === ORG && o.metadata.name === APP
const isKept = (v: VM) => v.metadata.annotations?.[KEEP] === 'keep'

/** The first flavor the cloud profile gives virtual machines; the install route refuses any other. */
async function machineFlavor(page: Page): Promise<string> {
  const profile = await apiJSON<{ compute?: { flavors?: Array<{ name: string; roles?: string[] }> } }>(page, '/api/v1/sovereign/cloud-profile')
  const flavor = profile.compute?.flavors?.find((f) => f.roles?.includes('virtual-machine'))
  if (flavor === undefined) throw new Error('the cloud profile gives no flavor the role virtual-machine: no virtual machine can be installed')
  return flavor.name
}

/**
 * An image of the catalogue with a native reference. When the catalogue has none, the block adds the image the
 * nodes of region a boot (the fact image_ref), with the system those nodes report, through the catalogue's route.
 */
async function machineImage(page: Page): Promise<string> {
  const path = '/api/v1/sovereign/machine-images'
  const r = await page.request.get(consoleURL(path), { timeout: 120_000 })
  const body = (await r.json()) as { images?: Array<{ name: string; implementations: string[] }>; error?: string; detail?: string }
  if (r.status() !== 200 && body.error !== 'catalogue-missing') throw new Error(`GET ${path}: HTTP ${r.status()}: ${body.error} ${body.detail}`)
  const image = body.images?.find((i) => i.implementations.includes('native'))
  if (image !== undefined) return image.name
  const read = async (args: string[]) => {
    const k = await regionKubectl('a', [...args, '-o', 'json'])
    if (k.code !== 0) throw new Error(`kubectl ${args.join(' ')} (region a) exited ${k.code}: ${k.stderr.trim()}`)
    return JSON.parse(k.stdout) as unknown
  }
  const facts = (await read(['get', 'configmap', 'infrastructure-facts', '-n', 'catalyst-infra'])) as { data?: Record<string, string> }
  const { image_ref: native } = JSON.parse(facts.data?.['facts.auto.tfvars.json'] ?? '{}') as { image_ref?: string }
  if (!native) throw new Error('the facts of ConfigMap catalyst-infra/infrastructure-facts (region a) have no image_ref')
  const nodes = (await read(['get', 'nodes'])) as { items: Array<{ status: { nodeInfo: { osImage: string; architecture: string } } }> }
  const info = nodes.items[0]?.status.nodeInfo
  const os = /^([A-Za-z]+)\D* (\d+(?:\.\d+)*)/.exec(info?.osImage ?? '')
  if (os === null) throw new Error(`the first node of region a reports no operating system and version: ${JSON.stringify(info?.osImage)}`)
  const family = os[1].toLowerCase()
  const arch = info.architecture === 'amd64' ? 'x86_64' : info.architecture
  await send(page, 'PUT', `${path}/${IMAGE}`, [202], { refs: { native }, os_family: family, os_version: os[2], arch, default_user: family })
  return IMAGE
}

/** The Organization, the Application under deletion protection, and its VirtualMachine object. */
async function install(page: Page): Promise<void> {
  const values = { flavor: await machineFlavor(page), image: await machineImage(page), deletionProtection: true }
  await send(page, 'POST', '/api/v1/organizations', [202], { subdomain: ORG, admin_email: `${ORG}@acceptance.invalid`, kind: 'internal', plan_slug: 'm' })
  let failed = false
  await until(`the Organization ${ORG} is done and has an Environment`, async () => {
    const row = (await orgItems(page)).find((o) => o.subdomain === ORG && o.state !== 'deleted')
    failed = row?.state === 'failed'
    if (failed) return true
    if (row?.state !== 'done') throw new Error(`state ${row?.state ?? 'not listed'}`)
    const refs = await apiJSON<{ environments: unknown[] }>(page, `/api/v1/refs/organizations/${ORG}/environments`)
    return refs.environments.length > 0 ? true : null
  }, WAIT.org, EVERY)
  if (failed) throw new Error(`the Organization ${ORG} is failed`)
  // No environment and no region: the route takes the Organization's own Environment and the primary region.
  await send(page, 'POST', '/catalyst/v1/apps/instances', [201, 202], { blueprint: 'bp-virtual-machine', org: ORG, name: APP, topology: 'singleton', values })
  await until(`the VirtualMachine ${ORG}/${APP} exists under deletion protection`, async () => ((await virtualMachines()).some((v) => isOwn(v) && isKept(v)) ? true : null), WAIT.app, EVERY)
}

/**
 * Lifts the protection, then removes the Application, the Organization and the block's image; what does not exist
 * is passed over. When the protection cannot be lifted, the VirtualMachine is deleted directly, so that no machine
 * stays, and the step fails. The Organization goes only once the machine is gone: its namespace holds what the
 * machine's Workspace reads.
 */
async function remove(page: Page): Promise<void> {
  const path = await applicationPath(page)
  const r = await page.request.get(consoleURL(path), { timeout: 120_000 })
  if (r.status() !== 200 && r.status() !== 404) throw new Error(`GET ${path}: HTTP ${r.status()}: ${(await r.text()).slice(0, 300)}`)
  const parameters = r.status() === 200 ? ((await r.json()) as { parameters?: Record<string, unknown> }).parameters : undefined
  let notLifted: unknown
  if (parameters !== undefined) {
    try {
      // An edit replaces every parameter, so it sends them all.
      await send(page, 'PUT', path, [200, 202], { parameters: { ...parameters, deletionProtection: false } })
      await until(`the protection of ${ORG}/${APP} is lifted`, async () => ((await virtualMachines()).some((v) => isOwn(v) && isKept(v)) ? null : true), WAIT.machine, EVERY)
    } catch (e) {
      notLifted = e
    }
  }
  await send(page, 'DELETE', path, [200, 202, 404])
  // Under protection still (not lifted, or left by a run that was cut off): Helm leaves the object, so it is deleted here.
  for (const region of REGIONS) {
    if (!((await list(region, VIRTUAL_MACHINES)) as VM[]).some((v) => isOwn(v) && isKept(v))) continue
    const k = await regionKubectl(region, ['delete', VIRTUAL_MACHINES, APP, '-n', ORG, '--ignore-not-found', '--wait=false'])
    if (k.code !== 0) throw new Error(`kubectl delete ${VIRTUAL_MACHINES} ${ORG}/${APP} (region ${region}) exited ${k.code}: ${k.stderr.trim()}`)
  }
  await until(`the VirtualMachine ${ORG}/${APP} and its Workspace are gone`, async () => {
    const left = (await Promise.all(REGIONS.flatMap((region) => [list(region, VIRTUAL_MACHINES), list(region, WORKSPACES)]))).flat()
    return left.some(isOwn) ? null : true
  }, WAIT.machine, EVERY)
  await deleteOrg(page, ORG)
  await waitGone(ORG, WAIT.gone)
  // The catalogue refuses to delete an image a machine still names in the console's cache, so it is asked again.
  await until(`the image ${IMAGE} is out of the catalogue`, async () => {
    await send(page, 'DELETE', `/api/v1/sovereign/machine-images/${IMAGE}`, [202, 404])
    return true
  }, WAIT.gone, EVERY)
  if (notLifted !== undefined) throw new Error(`the deletion protection was not lifted, so the VirtualMachine was deleted directly: ${String(notLifted)}`)
}

test.describe.serial('a virtual machine under deletion protection', () => {
  test.beforeAll(async ({ browser }) => {
    test.setTimeout(CLEAN_UP + WAIT.org + WAIT.app + 5 * MINUTE)
    await asOwner(browser, async (page) => {
      await remove(page)
      await install(page)
    }, SESSION)
  })

  test.afterAll(async ({ browser }) => {
    test.setTimeout(CLEAN_UP + 5 * MINUTE)
    await asOwner(browser, (page) => remove(page), SESSION)
  })

  test('INF-G12 The Virtual machines page lists every VirtualMachine of both regions with its Organization, flavor, image and power state asked and reported, marking a drift', async ({ page }) => {
    test.setTimeout(5 * 60_000)
    await openPage(page)
    await expect
      .poll(
        async () => {
          const vms = await virtualMachines()
          if (vms.length === 0) return 'the clusters of both regions hold no VirtualMachine object: the rows cannot be judged'
          const want = vms.map(expectedCells)
          const got = await page
            .locator('[data-testid^="vm-row-"]')
            .evaluateAll((els) => els.map((e) => Array.from(e.querySelectorAll('td'), (td) => (td.textContent ?? '').trim()).slice(0, 5)))
          return rowDiff(want, got)
        },
        { ...POLL, message: 'the rows of the Virtual machines page against the VirtualMachine objects of both regions' },
      )
      .toBe('')
    // Only the controls of the page itself: the menus around it and the cells of a row may name a region.
    const controls = await page
      .getByTestId('cloud-virtual-machines-page')
      .locator('select, input, button, a, [role="combobox"], [role="radio"], [role="tab"]')
      .evaluateAll((els) => els.map((e) => `${e.getAttribute('aria-label') ?? ''} ${e.getAttribute('name') ?? ''} ${(e.textContent ?? '').trim()}`))
    expect(controls.length, 'the page shows its controls').toBeGreaterThan(0)
    expect(controls.filter((c) => /region|placement/i.test(c)), 'the page offers no region or placement control').toEqual([])
  })

  test('INF-G12 Remove of a virtual machine under deletion protection is disabled and the page says the two steps', async ({ page }) => {
    test.setTimeout(5 * 60_000)
    const own = (await virtualMachines()).find(isOwn)
    expect(own?.metadata.annotations?.[KEEP], `the VirtualMachine ${ORG}/${APP} is under deletion protection`).toBe('keep')
    await openPage(page)
    await page.getByTestId(`vm-row-${APP}`).click()
    await expect(page.getByTestId('vm-action-remove')).toBeDisabled()
    await expect(page.getByTestId('vm-remove-steps')).toContainText(/two steps: first lift the protection.*deletionProtection to false.*then.*Remove uninstalls the Application/)
  })
})
