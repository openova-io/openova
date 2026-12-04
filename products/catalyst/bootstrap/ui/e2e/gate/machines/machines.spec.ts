// Gate check INF-G12 (INF-175): the Machines page of the cloud view (/cloud?view=list&kind=machines,
// cloud-list/MachinesPage.tsx). The page is compared with what the clusters of both regions hold: its rows
// with the Machine objects and their reports, its facets with the Machine schema and the count of each value,
// its banners with the machine sources, and a row with the resource detail page of its Machine.
// What the candidate holds decides what is compared: before the first nightly scan of the nodes a Machine has
// no report and its findings and score must read as a dash; while no source holds its sweep the page must show
// no banner. The specification creates and changes nothing on the candidate.
import { test, expect } from '../fixtures.ts'
import { MACHINES, MACHINE_SOURCES, REGIONS, expectedCells, facetValue, facetValues, list, machinesOfCandidate, openMachines, pageRows, rowDiff } from './lib.ts'

const STREAM = /^\/api\/v1\/sovereigns\/[^/]+\/k8s\/stream$/
const POLL = { timeout: 120_000, intervals: [5_000] }

test('INF-G12 The Machines page lists every Machine object of both regions with its class, ownership, phase, operating system, address, last scan, open critical and high findings and hardening score, and the state stream carries the machine kinds', async ({ page }) => {
  test.setTimeout(5 * 60_000)
  // The kinds of every state stream the page opens; the URL itself carries a token and is never printed.
  const streamKinds: string[][] = []
  page.on('request', (r) => {
    const u = new URL(r.url())
    if (STREAM.test(u.pathname)) streamKinds.push((u.searchParams.get('kinds') ?? '').split(','))
  })
  const first = await machinesOfCandidate(false)
  const nodes = first.filter((m) => m.region === 'a' && m.obj.spec?.class === 'node').length
  expect(nodes, 'region a holds Machines of class node: the built-in source enrols its Nodes').toBeGreaterThan(0)
  await openMachines(page)
  await expect
    .poll(async () => rowDiff((await machinesOfCandidate(true)).map(expectedCells), await pageRows(page)), {
      ...POLL,
      message: 'the rows of the Machines page against the Machine objects of both regions and their reports',
    })
    .toBe('')
  const wanted = ['machine', 'machinesource', 'policyreport']
  expect(
    streamKinds.some((k) => wanted.every((w) => k.includes(w))),
    `a state stream of the page carries ${wanted.join(', ')}; the streams opened carry: ${streamKinds.map((k) => k.join(',')).join(' / ') || 'none'}`,
  ).toBe(true)
})

test('INF-G12 The facets class, ownership and phase of the Machines page offer each value of the Machine schema with its count of Machine objects and keep exactly the Machines of the chosen value', async ({ page }) => {
  test.setTimeout(10 * 60_000)
  const facets = await facetValues()
  await openMachines(page)
  for (const [key, values] of Object.entries(facets)) {
    const select = page.getByTestId(`machines-facet-${key}`)
    for (const v of values) {
      await select.selectOption(v)
      await expect
        .poll(
          async () => {
            const all = (await machinesOfCandidate(false)).map((m) => m.obj)
            const count = (x: string) => all.filter((m) => facetValue(m, key) === x).length
            const options = [`All (${all.length})`, ...values.map((x) => `${x} (${count(x)})`)].sort()
            const shown = (await select.locator('option').allTextContents()).map((t) => t.trim()).sort()
            if (shown.join(', ') !== options.join(', ')) return `the options of ${key} read ${shown.join(', ')}; the clusters ask for ${options.join(', ')}`
            const want = all.filter((m) => facetValue(m, key) === v).map((m) => m.metadata.name).sort()
            const rows = (await pageRows(page)).map((r) => r[0]).sort()
            if (rows.join(' ') !== want.join(' ')) return `${key} ${v} shows the rows ${rows.join(' ') || 'none'}; the clusters ask for ${want.join(' ') || 'none'}`
            const text = want.length === 0 ? 'No machine matches the filters.' : `${want.length} of ${all.length} machines`
            const said = ((await page.getByTestId('cloud-machines-page').textContent()) ?? '').replace(/\s+/g, ' ')
            return said.includes(text) ? '' : `${key} ${v}: the page does not say "${text}"`
          },
          { ...POLL, message: `the facet ${key} set to ${v}` },
        )
        .toBe('')
    }
    await select.selectOption('')
  }
})

test('INF-G12 The Machines page shows one banner for each machine source that holds its sweep, with the source message, and a row opens the resource detail page of its Machine', async ({ page }) => {
  test.setTimeout(5 * 60_000)
  await openMachines(page)
  await expect
    .poll(
      async () => {
        const sources = (await Promise.all(REGIONS.map((r) => list(r, MACHINE_SOURCES)))).flat()
        if (sources.length === 0) return 'the clusters hold no machine source: the built-in source nodes is missing'
        const held = sources.filter((s) => (s.status?.conditions ?? []).some((c) => c.type === 'StaleHold' && c.status === 'True'))
        const message = (s: (typeof sources)[number]) => s.status?.conditions?.find((c) => c.type === 'StaleHold')?.message ?? ''
        const want = held.map((s) => `Source ${s.metadata.namespace}/${s.metadata.name} holds its sweep: ${message(s)}`.trim()).sort()
        const shown = (await page.getByTestId('machines-hold-banner').allTextContents()).map((t) => t.replace(/\s+/g, ' ').trim()).sort()
        return shown.join(' | ') === want.join(' | ') ? '' : `the banners read [${shown.join('] [')}]; the held sources ask for [${want.join('] [')}]`
      },
      { ...POLL, message: 'the hold banners against the machine sources of both regions' },
    )
    .toBe('')

  // A Machine of region a whose name region b does not use: its row is the one of that object.
  const [a, b] = await Promise.all([list('a', MACHINES), list('b', MACHINES)])
  const inB = new Set(b.map((m) => m.metadata.name))
  const m = a.filter((x) => !inB.has(x.metadata.name)).sort((x, y) => x.metadata.name.localeCompare(y.metadata.name))[0]
  if (!m) throw new Error('region a holds no Machine whose name region b does not use')
  const { name, namespace = '', creationTimestamp = '' } = m.metadata
  expect(creationTimestamp, `kubectl reads the creation time of ${MACHINES} ${namespace}/${name}`).not.toBe('')
  const path = `/cloud/resource/machine/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/overview`
  const row = page.getByTestId(`machines-row-${name}`)
  await expect(row.getByRole('link', { name, exact: true }), `the name of ${name} links to its detail page`).toHaveAttribute('href', path)
  await row.locator('td').nth(1).click()
  await expect.poll(() => new URL(page.url()).pathname, { message: 'a click on the row opens the detail page of its Machine', timeout: 30_000 }).toBe(path)
  const header = page.getByTestId(`resource-detail-machine-${name}`).locator('header')
  await expect(header.locator('h2'), 'the detail page names the Machine').toHaveText(`machine/${name}`, { timeout: 60_000 })
  await expect(header.locator('p'), 'the detail page shows the namespace and the creation time of the object').toContainText(`Namespace: ${namespace}`)
  await expect(header.locator('p')).toContainText(`Created ${creationTimestamp}`, { timeout: 60_000 })
})
