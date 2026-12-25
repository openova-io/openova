// Gate check FND-G21 (FND-163): the infrastructure the cloud pages read — the Workspaces of provider-opentofu
// that hold what OpenTofu built, compared with the load balancers the topology of the console shows, and the
// storage classes the claims land on. Read from the clusters (regionKubectl, read-only). One test per ledger
// row; the title is the row id and the clause the test asserts.
//
// Rows G1, 206, 207, 208 and 239 were written for the read-only adoption: one observe-only CloudAdoption claim
// per cloud resource. SOV-450 deleted that path (its definition, Composition, ProviderConfig default and the
// cluster-scoped Workspaces). What replaced it, and what these rows assert now:
//   - every Workspace is of the namespaced kind and names ClusterProviderConfig cloud, whose state is in the
//     Sovereign's bucket (clusters/_template/infrastructure/base/provider-config-cloud.yaml; contract C6);
//   - the canary Workspace catalyst-infra/state-canary exists on every Sovereign from the first boot;
//   - the hand-over's step ownership-pivot gives the custody of the cloud resources whole to one Workspace,
//     catalyst-infra/sovereign-base, which only observes: its managementPolicies are exactly [Observe]
//     (decision record 0017, decision 6; core/cmd/sovereign-ops/internal/pivot/base.go refuses any other).
// No object in a cluster names a load balancer's id any more (the base Workspace's state is ciphertext), so the
// id the adoption carried is not compared; the topology must still show a load balancer.
import { test, expect } from '../fixtures.ts'
import { REGIONS, arr, cond, getObj, list, listCluster, loadBalancersOf, str, topology, type Obj } from './lib.ts'

/** The Workspaces of provider-opentofu: the namespaced kind, the only one SOV-450 left. */
const WORKSPACES = 'workspaces.opentofu.m.upbound.io'
/** The namespace of the canary and of the base Workspace. */
const INFRA = 'catalyst-infra'
/** The one provider config every Workspace names (contract C6). */
const CLOUD = 'ClusterProviderConfig/cloud'
/** The label k3s puts on every control-plane node. */
const CONTROL_PLANE = 'node-role.kubernetes.io/control-plane'

const configOf = (w: Obj) => `${str(w, 'spec.providerConfigRef.kind')}/${str(w, 'spec.providerConfigRef.name')}`
const notSyncedReady = (list: Obj[]) =>
  list.filter((o) => cond(o, 'Synced') !== 'True' || cond(o, 'Ready') !== 'True').map((o) => `${o.metadata.namespace ?? ''}/${o.metadata.name}`)

async function opentofuProvider(): Promise<Obj> {
  const p = (await listCluster('a', 'providers.pkg.crossplane.io')).find((x) => /opentofu/.test(x.metadata.name) || /opentofu/.test(str(x, 'spec.package')))
  expect(p, 'the Crossplane provider of OpenTofu').toBeTruthy()
  return p as Obj
}

/** A Workspace of catalyst-infra in the primary region, which must exist and name ClusterProviderConfig cloud. */
async function infraWorkspace(name: string): Promise<Obj> {
  const w = await getObj('a', WORKSPACES, INFRA, name)
  expect(w, `the Workspace ${INFRA}/${name}`).toBeTruthy()
  expect(configOf(w as Obj), `${INFRA}/${name}: its provider config`).toBe(CLOUD)
  return w as Obj
}

/** The base Workspace, which holds the custody of the cloud resources from the hand-over on and only observes. */
async function baseWorkspace(): Promise<Obj> {
  const w = await infraWorkspace('sovereign-base')
  expect(JSON.stringify(arr(w, 'spec.managementPolicies')), `${INFRA}/sovereign-base: observe only`).toBe('["Observe"]')
  return w
}

test('G1 provider-opentofu is Installed and Healthy on the fresh prov, and its permanent canary Workspace catalyst-infra/state-canary names ClusterProviderConfig cloud and is Synced+Ready.', async () => {
  const p = await opentofuProvider()
  expect(cond(p, 'Installed'), 'provider-opentofu Installed').toBe('True')
  expect(cond(p, 'Healthy'), 'provider-opentofu Healthy').toBe('True')
  const canary = await infraWorkspace('state-canary')
  expect(notSyncedReady([canary]), 'the canary not Synced and Ready').toEqual([])
})

test('206 kubectl get workspaces.opentofu.m.upbound.io -A is non-empty and every Workspace names ClusterProviderConfig cloud and is Synced+Ready.', async () => {
  const items = await list('a', WORKSPACES)
  expect(items.length, `kubectl get ${WORKSPACES} -A`).toBeGreaterThan(0)
  expect(items.filter((w) => configOf(w) !== CLOUD).map((w) => `${w.metadata.namespace}/${w.metadata.name} names ${configOf(w)}`), `Workspaces that do not name ${CLOUD}`).toEqual([])
  expect(notSyncedReady(items), 'Workspaces not Synced and Ready').toEqual([])
})

test('207 The base Workspace catalyst-infra/sovereign-base, which holds the custody of the cloud resources (the load balancer among them), reaches Synced+Ready observing them; the console shows the load balancer.', async ({ page }) => {
  const w = await baseWorkspace()
  expect(cond(w, 'Synced'), 'Synced').toBe('True')
  expect(cond(w, 'Ready'), 'Ready').toBe('True')
  expect(w.metadata.annotations?.['crossplane.io/external-name'] ?? '', 'its external-name: the folder of its state').not.toBe('')
  const ids = loadBalancersOf(await topology(page)).map((l) => l.id).filter((id) => id !== '')
  expect(ids.length, 'a load balancer the console shows').toBeGreaterThan(0)
})

test('208 The custody is observe-only — the base Workspace manages nothing, the load balancer is still shown and no control-plane node was re-created by the hand-over to it.', async ({ page }) => {
  const w = await baseWorkspace()
  const ids = loadBalancersOf(await topology(page)).map((l) => l.id).filter((id) => id !== '')
  expect(ids.length, 'the live load balancer is still shown (not re-provisioned away)').toBeGreaterThan(0)
  const since = Date.parse(w.metadata.creationTimestamp ?? '')
  expect(Number.isNaN(since), `${INFRA}/sovereign-base: its creation time`).toBe(false)
  for (const r of REGIONS) {
    const servers = (await listCluster(r, 'nodes')).filter((n) => n.metadata.labels?.[CONTROL_PLANE] !== undefined)
    expect(servers.length, `region ${r}: control-plane nodes`).toBeGreaterThan(0)
    for (const n of servers) {
      expect(Date.parse(n.metadata.creationTimestamp ?? ''), `region ${r}: control-plane node ${n.metadata.name} predates the base Workspace (not re-created)`).toBeLessThan(since)
    }
  }
})

test('239 Crossplane holds the OpenTofu-built infra observe-only after the hand-over — providers.pkg.crossplane.io has a Healthy provider, the Workspaces are non-empty and Synced+Ready, and the base Workspace observes (NOT re-provisioning) the cloud resources.', async () => {
  const providers = await listCluster('a', 'providers.pkg.crossplane.io')
  expect(providers.filter((p) => cond(p, 'Healthy') === 'True').length, 'a Healthy Crossplane provider').toBeGreaterThan(0)
  const workspaces = await list('a', WORKSPACES)
  expect(workspaces.length, `kubectl get ${WORKSPACES} -A`).toBeGreaterThan(0)
  expect(notSyncedReady(workspaces), 'Workspaces not Synced and Ready').toEqual([])
  const w = await baseWorkspace()
  expect(notSyncedReady([w]), 'the base Workspace not Synced and Ready').toEqual([])
})

test('209 PVCs land on a real CSI storageclass (not k3s local-path).', async () => {
  for (const r of REGIONS) {
    const classes = new Map((await listCluster(r, 'storageclasses.storage.k8s.io')).map((s) => [s.metadata.name, str(s, 'provisioner')]))
    const pvcs = await list(r, 'persistentvolumeclaims')
    expect(pvcs.length, `region ${r}: PersistentVolumeClaims`).toBeGreaterThan(0)
    for (const p of pvcs) {
      const where = `region ${r}: ${p.metadata.namespace}/${p.metadata.name}`
      expect(str(p, 'status.phase'), `${where}: Bound`).toBe('Bound')
      const provisioner = classes.get(str(p, 'spec.storageClassName')) ?? ''
      expect(provisioner, `${where}: a provisioner of its class`).not.toBe('')
      expect(provisioner, `${where}: a CSI driver, not local-path`).not.toMatch(/local-path/)
      expect(provisioner, `${where}: a CSI driver`).toMatch(/csi/i)
    }
  }
})

test('210 local-path is FORBIDDEN (k3s --disable=local-storage).', async () => {
  for (const r of REGIONS) {
    const classes = await listCluster(r, 'storageclasses.storage.k8s.io')
    expect(classes.length, `region ${r}: StorageClasses`).toBeGreaterThan(0)
    expect(classes.filter((s) => /local-path/.test(s.metadata.name) || /local-path/.test(str(s, 'provisioner'))).map((s) => s.metadata.name), `region ${r}: local-path StorageClasses`).toEqual([])
    const deploys = await list(r, 'deployments.apps', 'kube-system')
    expect(deploys.filter((d) => /local-path-provisioner/.test(d.metadata.name)).map((d) => d.metadata.name), `region ${r}: the local-path provisioner`).toEqual([])
  }
})
