// Gate check INF-G12 (INF-340): ownership and inventory health on the Machines page of the cloud view
// (cloud-list/MachinesPage.tsx and MachineSourcesPanel.tsx). The page is compared with what the clusters of both
// regions hold: its sources panel with the MachineSource objects (type, last enumeration, unreadable scopes, a
// held sweep), its health filter with the unmanaged, stale and quarantined Machine objects, and the quarantine
// column of each row with the Machine's condition Quarantined. The page carries no button: a hold is released by
// a Git commit that sets spec.stale.releaseHoldFor, never from the screen. Every expected text is computed here
// from the cluster objects, never read from the page. The specification creates and changes nothing.
import { test, expect } from '../fixtures.ts'
import type { Page } from '@playwright/test'
import { MACHINES, MACHINE_SOURCES, REGIONS, list, openMachines, rowDiff, type Obj } from './lib.ts'

const POLL = { timeout: 120_000, intervals: [5_000] }
const NONE = '—'
const HEALTH = ['unmanaged', 'stale', 'quarantined'] as const

async function bothRegions(resource: string): Promise<Obj[]> {
  return (await Promise.all(REGIONS.map((r) => list(r, resource)))).flat()
}

/** The condition Quarantined of a Machine when it is True. */
const quarantine = (m: Obj) => m.status?.conditions?.find((c) => c.type === 'Quarantined' && c.status === 'True')

function isHealth(m: Obj, h: (typeof HEALTH)[number]): boolean {
  if (h === 'unmanaged') return m.status?.ownership === 'unmanaged'
  if (h === 'stale') return m.status?.phase === 'Stale'
  return quarantine(m) !== undefined
}

/** The quarantine cell of a Machine: the reason, that runs are blocked and the controller's message; a dash when not quarantined. */
function quarantineText(m: Obj): string {
  const q = quarantine(m)
  return q ? `Quarantined (${q.reason ?? ''}): runs are blocked. ${q.message ?? ''}`.trim() : NONE
}

/** The texts the card of a MachineSource must show: name, type, last enumeration, unreadable scopes, held sweep ('' when absent). */
function expectedCard(s: Obj): string[] {
  const e = s.status?.lastEnumeration
  const h = s.status?.held
  const enumeration = e
    ? `Last enumeration ${e.id ?? NONE} finished ${e.finishedAt ?? NONE}: ${e.complete ? 'complete' : 'incomplete'}, ${e.sightings ?? 0} sightings, ${e.created ?? 0} created, ${e.markedStale ?? 0} marked stale.`
    : 'No enumeration yet.'
  const scopes = (e?.scopes ?? []).filter((x) => !x.readable).map((x) => (x.error ? `${x.name ?? ''} (${x.error})` : (x.name ?? '')))
  const unreadable = e ? `Unreadable scopes: ${scopes.join('; ') || 'none'}.` : ''
  const id = h?.enumerationId ?? ''
  const held = h
    ? `Sweep held since ${h.since ?? NONE}: enumeration ${id} would mark ${h.wouldMarkStale ?? 0} of ${h.live ?? 0} live machines stale. It is released by a Git commit that sets spec.stale.releaseHoldFor to ${id} on this source.`
    : ''
  return [`${s.metadata.namespace ?? ''}/${s.metadata.name}`, `type ${s.spec?.type || NONE}`, enumeration, unreadable, held].map(flat)
}

/** A text with its runs of white space made one space, as the card texts are read from the page. */
const flat = (t: string) => t.replace(/\s+/g, ' ').trim()

/** The texts each card of the sources panel shows, in the order of expectedCard. */
async function pageCards(page: Page): Promise<string[][]> {
  return page.getByTestId('machines-source').evaluateAll((els) =>
    els.map((el) =>
      ['machines-source-name', 'machines-source-type', 'machines-source-enumeration', 'machines-source-unreadable', 'machines-source-held'].map((id) =>
        (el.querySelector(`[data-testid="${id}"]`)?.textContent ?? '').replace(/\s+/g, ' ').trim(),
      ),
    ),
  )
}

/** The name and the quarantine cell (the tenth cell) of each row of the Machines page. */
async function pageQuarantine(page: Page): Promise<string[][]> {
  return page
    .locator('[data-testid^="machines-row-"]')
    .evaluateAll((els) => els.map((e) => Array.from(e.querySelectorAll('td'), (td) => (td.textContent ?? '').trim())).map((c) => [c[0] ?? '', c[9] ?? '']))
}

test('INF-G12 The sources panel of the Machines page shows each MachineSource of both regions with its type, last enumeration, unreadable scopes and held sweep, and the page carries no button', async ({ page }) => {
  test.setTimeout(5 * 60_000)
  await openMachines(page)
  await expect
    .poll(
      async () => {
        const sources = await bothRegions(MACHINE_SOURCES)
        if (sources.length === 0) return 'the clusters of both regions hold no MachineSource object: the sources panel cannot be judged'
        return rowDiff(sources.map(expectedCard), await pageCards(page))
      },
      { ...POLL, message: 'the cards of the sources panel against the MachineSource objects of both regions' },
    )
    .toBe('')
  await expect(page.getByTestId('cloud-machines-page').getByRole('button'), 'the Machines page neither clears a quarantine nor releases a hold').toHaveCount(0)
})

test('INF-G12 The health filter of the Machines page offers unmanaged, stale and quarantined with the count of Machine objects of each and keeps exactly those Machines', async ({ page }) => {
  test.setTimeout(10 * 60_000)
  await openMachines(page)
  const select = page.getByTestId('machines-facet-health')
  for (const h of HEALTH) {
    await select.selectOption(h)
    await expect
      .poll(
        async () => {
          const all = await bothRegions(MACHINES)
          if (all.length === 0) return 'the clusters hold no Machine object'
          const options = [`All (${all.length})`, ...HEALTH.map((x) => `${x} (${all.filter((m) => isHealth(m, x)).length})`)]
          const shown = (await select.locator('option').allTextContents()).map((t) => t.trim())
          if (shown.join(', ') !== options.join(', ')) return `the health options read ${shown.join(', ')}; the clusters ask for ${options.join(', ')}`
          const want = all.filter((m) => isHealth(m, h)).map((m) => m.metadata.name).sort()
          const rows = (await pageQuarantine(page)).map((r) => r[0]).sort()
          if (rows.join(' ') !== want.join(' ')) return `health ${h} shows the rows ${rows.join(' ') || 'none'}; the clusters ask for ${want.join(' ') || 'none'}`
          const text = want.length === 0 ? 'No machine matches the filters.' : `${want.length} of ${all.length} machines`
          const said = ((await page.getByTestId('cloud-machines-page').textContent()) ?? '').replace(/\s+/g, ' ')
          return said.includes(text) ? '' : `health ${h}: the page does not say "${text}"`
        },
        { ...POLL, message: `the health filter set to ${h}` },
      )
      .toBe('')
  }
})

test('INF-G12 Each row of the Machines page shows in its quarantine column the reason of a quarantined Machine and that its runs are blocked, and a dash for every other Machine', async ({ page }) => {
  test.setTimeout(5 * 60_000)
  await openMachines(page)
  await expect
    .poll(
      async () => {
        const all = await bothRegions(MACHINES)
        if (all.length === 0) return 'the clusters hold no Machine object'
        return rowDiff(
          all.map((m) => [m.metadata.name, quarantineText(m)]),
          await pageQuarantine(page),
        )
      },
      { ...POLL, message: 'the quarantine column against the condition Quarantined of the Machine objects of both regions' },
    )
    .toBe('')
})
