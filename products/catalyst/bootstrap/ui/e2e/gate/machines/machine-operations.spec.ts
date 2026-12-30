// Gate check INF-G12 (INF-490): the Machine operations pages of the console (/machine-operations,
// machine-operations/MachineOpsLayout.tsx): the maintenance windows, patch and scan policies, hardening
// baselines, runs and machine sources of bp-machine-operations. Each tab is compared with the objects of its
// kind the clusters of both regions hold in the namespace catalyst-infra: one row per object per region, its
// cells computed here from the cluster objects, and in a tab that writes, the cell of the row's actions: an
// object the chart created is changed through the chart's values and offers no edit, and an object without the
// change-id of the intent routes is in no region folder and offers no edit either. The specification creates
// and changes nothing on the candidate.
import type { Page } from '@playwright/test'
import { test, expect, consoleURL } from '../fixtures.ts'
import { REGIONS, list, rowDiff } from './lib.ts'

const POLL = { timeout: 120_000, intervals: [5_000] }
const NAMESPACE = 'catalyst-infra'
const NONE = '—'

/** An object as kubectl prints it, read field by field. */
type Loose = Record<string, unknown>

function at(o: unknown, ...path: string[]): unknown {
  let v: unknown = o
  for (const p of path) {
    if (v === null || typeof v !== 'object' || Array.isArray(v)) return undefined
    v = (v as Loose)[p]
  }
  return v
}

function text(v: unknown): string {
  if (typeof v === 'string') return v === '' ? NONE : v
  if (typeof v === 'number' || typeof v === 'boolean') return String(v)
  return NONE
}

/** A time of the API as the page prints it: YYYY-MM-DD HH:MM UTC. */
function time(v: unknown): string {
  if (typeof v !== 'string' || v === '') return NONE
  const d = new Date(v)
  return Number.isNaN(d.getTime()) ? v : `${d.toISOString().slice(0, 16).replace('T', ' ')} UTC`
}

function ready(o: Loose): string {
  const conditions = at(o, 'status', 'conditions')
  const c = Array.isArray(conditions) ? (conditions as Loose[]).find((x) => x?.type === 'Ready') : undefined
  if (!c) return NONE
  if (c.status === 'True') return 'ready'
  const state = c.status === 'False' ? 'not ready' : 'unknown'
  return typeof c.reason === 'string' && c.reason !== '' ? `${state}: ${c.reason}` : state
}

interface Tab {
  id: string
  path: string
  resource: string
  /** Whether the tab adds, edits and removes objects (the runs are only read). */
  writes: boolean
  empty: string
  cells: (o: Loose) => string[]
}

const TABS: readonly Tab[] = [
  {
    id: 'windows',
    path: '/machine-operations',
    resource: 'maintenancewindows.machines.openova.io',
    writes: true,
    empty: 'No maintenance window is defined.',
    cells: (o) => {
      const open = at(o, 'status', 'open')
      return [text(at(o, 'spec', 'timeZone')), open === true ? 'open' : open === false ? 'closed' : NONE, time(at(o, 'status', 'nextOpen')), time(at(o, 'status', 'nextClose'))]
    },
  },
  {
    id: 'patch-policies',
    path: '/machine-operations/patch-policies',
    resource: 'patchpolicies.machines.openova.io',
    writes: true,
    empty: 'No patch policy is defined.',
    cells: (o) => [
      text(at(o, 'spec', 'windowRef', 'name')),
      at(o, 'spec', 'suspended') === true ? 'yes' : 'no',
      text(at(o, 'status', 'currentRing')),
      text(at(o, 'status', 'lastRunName')),
    ],
  },
  {
    id: 'scan-policies',
    path: '/machine-operations/scan-policies',
    resource: 'scanpolicies.machines.openova.io',
    writes: true,
    empty: 'No scan policy is defined.',
    cells: (o) => {
      const p = at(o, 'spec', 'profiles')
      return [
        Array.isArray(p) && p.length > 0 ? p.map(String).join(', ') : NONE,
        text(at(o, 'spec', 'schedule')),
        time(at(o, 'status', 'nextScheduleAt')),
        text(at(o, 'status', 'lastRunName')),
      ]
    },
  },
  {
    id: 'baselines',
    path: '/machine-operations/baselines',
    resource: 'hardeningbaselines.machines.openova.io',
    writes: true,
    empty: 'No hardening baseline is defined.',
    cells: (o) => {
      const p = at(o, 'spec', 'profiles')
      return [text(at(o, 'spec', 'content', 'source')), text(at(o, 'spec', 'content', 'release')), Array.isArray(p) ? String(p.length) : NONE]
    },
  },
  {
    id: 'runs',
    path: '/machine-operations/runs',
    resource: 'machineruns.machines.openova.io',
    writes: false,
    empty: 'No run has been started.',
    cells: (o) => [
      text(at(o, 'spec', 'kind')),
      text(at(o, 'spec', 'policyRef', 'name')),
      text(at(o, 'status', 'phase')),
      time(at(o, 'status', 'startedAt')),
      time(at(o, 'status', 'finishedAt')),
    ],
  },
  {
    id: 'sources',
    path: '/machine-operations/sources',
    resource: 'machinesources.machines.openova.io',
    writes: true,
    empty: 'No machine source is defined.',
    cells: (o) => [text(at(o, 'spec', 'type')), ready(o), text(at(o, 'status', 'lastEnumeration', 'sightings'))],
  },
]

/** The rows a tab must show: one per object per region, with the cell of its actions in a tab that writes. */
async function wanted(tab: Tab): Promise<string[][]> {
  const rows: string[][] = []
  for (const region of REGIONS) {
    for (const obj of await list(region, tab.resource)) {
      if (obj.metadata.namespace !== NAMESPACE) continue
      const o = obj as unknown as Loose
      const actions =
        obj.metadata.labels?.['app.kubernetes.io/managed-by'] === 'Helm'
          ? 'Set by the chart'
          : (obj.metadata.annotations?.['catalyst.openova.io/change-id'] ?? '') === ''
            ? 'Not in a region folder'
            : 'Edit, Remove'
      rows.push([obj.metadata.name, ...tab.cells(o), ...(tab.writes ? [actions] : [])])
    }
  }
  return rows
}

/**
 * '' when the tab shows exactly the rows wanted (its empty sentence when none is), else what differs. The
 * region column is left out; the last cell of a tab that writes is its actions.
 */
async function compare(page: Page, tab: Tab, want: string[][]): Promise<string> {
  const failed = page.getByTestId('machine-ops-error')
  if ((await failed.count()) > 0) return `the ${tab.id} tab shows its read error: ${((await failed.textContent()) ?? '').trim()}`
  const columns = tab.cells({}).length + 1
  const got = await page.getByTestId('machine-ops-row').evaluateAll(
    (els, arg) =>
      els.map((e) => {
        const tds = Array.from(e.querySelectorAll('td'))
        const cells = tds.slice(0, arg.columns).map((td) => (td.textContent ?? '').trim())
        if (!arg.writes) return cells
        const last = tds[tds.length - 1]
        return [...cells, Array.from(last?.querySelectorAll('button, span') ?? [], (x) => (x.textContent ?? '').trim()).join(', ')]
      }),
    { columns, writes: tab.writes },
  )
  if (want.length === 0) {
    const empty = ((await page.getByTestId('machine-ops-empty').textContent({ timeout: 1_000 }).catch(() => null)) ?? '').trim()
    if (got.length > 0) return `the clusters hold no object of ${tab.resource} in ${NAMESPACE}; the ${tab.id} tab shows ${got.length} rows`
    return empty === tab.empty ? '' : `the ${tab.id} tab does not say "${tab.empty}" (it says "${empty}")`
  }
  return rowDiff(want, got)
}

for (const tab of TABS) {
  test(`INF-G12 The ${tab.id} tab of Machine operations lists every object of ${tab.resource} in ${NAMESPACE} of both regions with the cells of the cluster object, and offers no edit of an object the chart created`, async ({ page }) => {
    test.setTimeout(5 * 60_000)
    await page.goto(consoleURL(tab.path))
    await expect(page.getByTestId(`machine-ops-tab-${tab.id}`), 'the tab strip marks the tab of the path').toHaveAttribute('aria-selected', 'true', { timeout: 60_000 })
    const section = page.getByTestId(`machine-ops-${tab.id}`)
    await expect(section, 'the page shows the tab of the path').toBeVisible({ timeout: 60_000 })
    await expect
      .poll(async () => compare(page, tab, await wanted(tab)), { ...POLL, message: `the rows of the ${tab.id} tab against the ${tab.resource} objects of both regions` })
      .toBe('')
    if (!tab.writes) await expect(page.getByTestId('machine-ops-add'), 'a tab of objects the console only reads offers no add').toHaveCount(0)
  })
}
