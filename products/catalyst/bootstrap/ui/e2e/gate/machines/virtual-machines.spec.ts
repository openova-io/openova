// Gate check INF-G12 (INF-260): the Virtual machines page of the cloud view
// (/cloud?view=list&kind=virtual-machines, cloud-list/VirtualMachinesPage.tsx). Its rows are compared with the
// VirtualMachine objects of both regions: name, Organization, flavor, image and the power state asked and
// reported, with the drift marker exactly where the two differ; Remove of a machine under deletion protection is
// disabled and the page says the two steps. The specification creates and changes nothing on the candidate.
import { test, expect } from '../fixtures.ts'
import { consoleURL } from '../fixtures.ts'
import { REGIONS, list, rowDiff, type Obj } from './lib.ts'

const VIRTUAL_MACHINES = 'virtualmachines.compose.openova.io'
const LABEL_ORGANIZATION = 'catalyst.openova.io/organization'
const POLL = { timeout: 120_000, intervals: [5_000] }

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

async function openPage(page: import('@playwright/test').Page): Promise<void> {
  await page.goto(consoleURL('/cloud?view=list&kind=virtual-machines'))
  await expect(page.getByTestId('cloud-list-view-active-virtual-machines')).toBeVisible({ timeout: 60_000 })
  await expect(page.getByTestId('vm-error'), 'the Virtual machines page reads its lists').toHaveCount(0, { timeout: 90_000 })
  await expect(page.getByTestId('vm-table').or(page.getByTestId('vm-empty'))).toBeVisible({ timeout: 90_000 })
}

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
  // bp-virtual-machine installs with deletionProtection true, so the candidate's machine carries the annotation.
  const protectedVM = (await virtualMachines()).find((v) => v.metadata.annotations?.['helm.sh/resource-policy'] === 'keep')
  if (protectedVM === undefined) throw new Error('the clusters of both regions hold no VirtualMachine under deletion protection: the Remove control cannot be judged')
  await openPage(page)
  await page.getByTestId(`vm-row-${protectedVM.metadata.name}`).click()
  await expect(page.getByTestId('vm-action-remove')).toBeDisabled()
  await expect(page.getByTestId('vm-remove-steps')).toContainText(/two steps: first lift the protection.*deletionProtection to false.*then.*Remove uninstalls the Application/)
})
