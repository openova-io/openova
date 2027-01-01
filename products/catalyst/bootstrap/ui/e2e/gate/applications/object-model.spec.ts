// Gate check FND-G20 (FND-162): the Applications of the Sovereign's own control plane in the object model.
// One test per ledger row; the title is the row id and its clause.
import { test, expect } from '../fixtures.ts'
import { cloudRegions, isNodeRegionOf } from './judge.ts'
import { DR_CAPABLE_SPINE, applications, arr, field, getObj, kube, list, str, type Obj } from './lib.ts'

/** The control-plane Application of a chart: platform-<chart>, the name #6849 gave the spine-<chart> of the clause. */
function spineApp(apps: Obj[], chart: string): Obj[] {
  return apps.filter((a) => a.metadata.name === `platform-${chart}` || a.metadata.name === `spine-${chart}`)
}

/** The openova.io/region labels of the nodes: canonical names, <provider>-<cloud region>-<building block>-<environment>. */
async function nodeRegions(): Promise<string[]> {
  const out: string[] = []
  for (const r of ['a', 'b'] as const) {
    const v = (await kube(r, ['get', 'nodes', '-o', 'jsonpath={.items[*].metadata.labels.openova\\.io/region}'])).trim()
    out.push(...v.split(/\s+/).filter((x) => x !== ''))
  }
  return [...new Set(out)]
}

test('G6 The spine producer has enrolled the spine into the object model: one spine Application in namespace catalyst per DR-capable spine HelmRelease present, each ADOPTING flux-system/bp-<chart> (spec.bootstrap true, spec.helmRelease) and carrying the real regions in spec.regions', async () => {
  const apps = (await list('a', 'applications.apps.openova.io', 'catalyst')).filter((a) => a.metadata.labels?.['apps.openova.io/bootstrap-owned'] !== 'true')
  expect(apps.length, 'Application CRs in namespace catalyst').toBeGreaterThan(0)
  // The producer writes the cloud's own region names (post_handover_spine_apps.go, spineRegions), the ones of the
  // Sovereign's region list (products/catalyst/chart/templates/sovereign-fqdn-configmap.yaml, regionsJson).
  const regions = cloudRegions(str(await getObj('a', 'configmap', 'catalyst-system', 'sovereign-fqdn'), 'data.regionsJson'))
  expect(regions.length, 'the regions of the Sovereign (ConfigMap catalyst-system/sovereign-fqdn, key regionsJson)').toBeGreaterThan(0)
  const nodes = await nodeRegions()
  expect(regions.filter((r) => !nodes.some((n) => isNodeRegionOf(n, r))), `regions without a node (nodes: ${nodes.join(', ')})`).toEqual([])
  let present = 0
  for (const chart of DR_CAPABLE_SPINE) {
    if ((await getObj('a', 'helmreleases.helm.toolkit.fluxcd.io', 'flux-system', `bp-${chart}`)) === null) continue
    present++
    const mine = spineApp(apps, chart)
    expect(mine, `one control-plane Application for flux-system/bp-${chart}`).toHaveLength(1)
    const a = mine[0]
    expect(field(a, 'spec.bootstrap'), `${a.metadata.name}: spec.bootstrap`).toBe(true)
    const hr = field(a, 'spec.helmRelease')
    expect(typeof hr === 'string' ? hr : str(a, 'spec.helmRelease.name'), `${a.metadata.name}: adopts the live HelmRelease`).toBe(`bp-${chart}`)
    const own = arr(a, 'spec.regions').map(String)
    expect(own.length, `${a.metadata.name}: spec.regions`).toBeGreaterThan(0)
    for (const r of own) expect(regions, `${a.metadata.name}: ${r} is a region of the Sovereign`).toContain(r)
  }
  expect(present, 'DR-capable spine HelmReleases on the Sovereign').toBeGreaterThan(0)
})

test('237 platform Application -> Continuum round-trip is Healthy: every platform Application delivered as region files has a Healthy Continuum that names it, and none governs openbao / keycloak / harbor / gitea', async () => {
  // Only an Application delivered as one file per region gets a Continuum the controller acts on, spec.transition
  // (core/controllers/application/internal/controller/platform_region_files.go): the platform's database pairs. The four
  // components of the clause are reconciled by their own HelmRelease in each region and move by their own replication.
  const apps = new Map((await applications('a')).map((a) => [`${a.metadata.namespace}/${a.metadata.name}`, a]))
  const governed = (await list('a', 'continuums.dr.openova.io')).filter((c) => field(c, 'spec.transition.repo') !== undefined)
  const spine = DR_CAPABLE_SPINE.flatMap((chart) => [`catalyst/platform-${chart}`, `catalyst/spine-${chart}`])
  expect(governed.map((c) => str(c, 'spec.applicationRef')).filter((ref) => spine.includes(ref)), 'components a Continuum would move although they are not delivered as region files').toEqual([])
  const platform = governed.filter((c) => field(apps.get(str(c, 'spec.applicationRef')), 'spec.bootstrap') === true)
  expect(platform.length, 'Continuums of platform Applications').toBeGreaterThan(0)
  for (const c of platform) {
    const id = `${c.metadata.namespace}/${c.metadata.name}`
    expect(str(c, 'status.phase'), `${id}: phase`).toBe('Healthy')
    expect(str(apps.get(str(c, 'spec.applicationRef')), 'status.continuumRef'), `${str(c, 'spec.applicationRef')}: status.continuumRef (the round trip)`).toBe(id)
  }
})
