/**
 * networkingLive.test.ts — CTL-374: what an event of the state stream does to
 * the reads of the Networking tabs. A reducer answers undefined (read again)
 * or UNCHANGED (nothing happens); an event of an object the tab does not read,
 * or one that would show the same, is UNCHANGED, never undefined.
 */
import { describe, expect, it } from 'vitest'
import { UNCHANGED, type K8sStreamEvent } from '@/lib/useLiveQuery'
import type { ClusterMeshResponse, HubbleResponse, NetBirdResponse, NetworkingPoliciesResponse } from './networking.api'
import {
  CLUSTERMESH_KINDS,
  HUBBLE_KINDS,
  NETBIRD_KINDS,
  POLICY_KINDS,
  reduceClusterMesh,
  reduceHubble,
  reduceNetBird,
  reducePolicies,
} from './networkingLive'

const ev = (kind: string, type: K8sStreamEvent['type'], namespace: string, name: string, rest: Record<string, unknown> = {}): K8sStreamEvent => ({
  cluster: 'c1',
  kind,
  type,
  object: { metadata: { name, namespace, uid: `${namespace}/${name}` }, ...rest },
  at: 'now',
})

const policy = (ingress: number, egress: number) => ({
  spec: { ingress: Array.from({ length: ingress }, () => ({})), egress: Array.from({ length: egress }, () => ({})) },
  status: { conditions: [{ type: 'Valid', status: 'True' }] },
})

const policies: NetworkingPoliciesResponse = {
  items: [
    { kind: 'CiliumNetworkPolicy', name: 'allow-dns', namespace: 'shop', ingress_rules: 1, egress_rules: 2, created_at: 't' },
    { kind: 'CiliumClusterwideNetworkPolicy', name: 'default-deny', namespace: '', created_at: 't' },
  ],
  counts_by_kind: { CiliumNetworkPolicy: 1, CiliumClusterwideNetworkPolicy: 1 },
  counts_by_namespace: { shop: 1, '(cluster-scoped)': 1 },
  total: 2,
}

const ciliumDS = (clusterName: string, other = 'x') => ({
  spec: {
    template: {
      spec: {
        containers: [
          { name: 'cilium-agent', args: ['--config-dir=/tmp', `--cluster-name=${clusterName}`] },
          { name: 'sidecar', args: [`--cluster-name=${other}`] },
        ],
      },
    },
  },
  status: { numberReady: 3 },
})

const mesh = (keys: boolean): ClusterMeshResponse => ({
  clusters: [{ name: 't1-hel', connected: true }],
  sources: ['cilium-clustermesh-configmap', 'cilium-daemonset'],
  total: 1,
  mesh_keys_present: keys,
  self_cluster_name: 't1-fsn',
})

const deploy = (ready: number, desired: number) => ({ status: { readyReplicas: ready, replicas: desired, observedGeneration: 7 } })

const netbird: NetBirdResponse = {
  installed: true,
  deployments: [{ name: 'netbird-management', namespace: 'netbird', ready: 0, desired: 1, available: false }],
  peers: [],
  hostname_hint: 'netbird.t1',
}

const hubble: HubbleResponse = {
  hubble_enabled: true,
  relay_ready: true,
  ui_ready: false,
  deployments: [
    { name: 'hubble-relay', namespace: 'kube-system', ready: 1, desired: 1, available: true },
    { name: 'hubble-ui', namespace: 'kube-system', ready: 0, desired: 1, available: false },
  ],
}

describe('networkingLive — the kinds of each read', () => {
  it('names the kinds each route reads, and no other', () => {
    expect([...POLICY_KINDS].sort()).toEqual(['ciliumclusterwidenetworkpolicy', 'ciliumnetworkpolicy', 'networkpolicy'])
    expect([...CLUSTERMESH_KINDS].sort()).toEqual(['configmap', 'daemonset', 'secret'])
    expect([...NETBIRD_KINDS]).toEqual(['deployment'])
    expect([...HUBBLE_KINDS].sort()).toEqual(['configmap', 'deployment'])
  })
})

describe('networkingLive — the Policies tab', () => {
  it('reads nothing for a change of a shown policy that keeps its rule counts, or for another kind', () => {
    expect(reducePolicies(policies, ev('ciliumnetworkpolicy', 'MODIFIED', 'shop', 'allow-dns', policy(1, 2)))).toBe(UNCHANGED)
    expect(reducePolicies(policies, ev('ciliumclusterwidenetworkpolicy', 'ADDED', '', 'default-deny', { spec: {} }))).toBe(UNCHANGED)
    expect(reducePolicies(policies, ev('pod', 'ADDED', 'shop', 'allow-dns'))).toBe(UNCHANGED)
    expect(reducePolicies(undefined, ev('deployment', 'MODIFIED', 'shop', 'web'))).toBe(UNCHANGED)
  })

  it('reads again for another rule count, a new policy (also of the same name in another kind) and a shown one that goes away', () => {
    expect(reducePolicies(policies, ev('ciliumnetworkpolicy', 'MODIFIED', 'shop', 'allow-dns', policy(2, 2)))).toBeUndefined()
    expect(reducePolicies(policies, ev('ciliumnetworkpolicy', 'MODIFIED', 'shop', 'allow-dns', policy(1, 0)))).toBeUndefined()
    expect(reducePolicies(policies, ev('networkpolicy', 'ADDED', 'shop', 'allow-dns', policy(0, 0)))).toBeUndefined()
    expect(reducePolicies(policies, ev('ciliumnetworkpolicy', 'DELETED', 'shop', 'allow-dns'))).toBeUndefined()
    expect(reducePolicies(policies, ev('networkpolicy', 'DELETED', 'shop', 'never-shown'))).toBe(UNCHANGED)
    expect(reducePolicies(undefined, ev('networkpolicy', 'MODIFIED', 'shop', 'x', policy(0, 0)))).toBeUndefined()
  })
})

describe('networkingLive — the ClusterMesh tab', () => {
  it('follows the mesh keys Secret by its existence only', () => {
    expect(reduceClusterMesh(mesh(true), ev('secret', 'MODIFIED', 'kube-system', 'cilium-clustermesh-keys'))).toBe(UNCHANGED)
    expect(reduceClusterMesh(mesh(true), ev('secret', 'DELETED', 'kube-system', 'cilium-clustermesh-keys'))).toBeUndefined()
    expect(reduceClusterMesh(mesh(false), ev('secret', 'ADDED', 'kube-system', 'cilium-clustermesh-keys'))).toBeUndefined()
    expect(reduceClusterMesh(mesh(false), ev('secret', 'DELETED', 'kube-system', 'cilium-clustermesh-keys'))).toBe(UNCHANGED)
    expect(reduceClusterMesh(mesh(false), ev('secret', 'ADDED', 'shop', 'cilium-clustermesh-keys'))).toBe(UNCHANGED)
    expect(reduceClusterMesh(mesh(false), ev('secret', 'ADDED', 'kube-system', 'other'))).toBe(UNCHANGED)
  })

  it('reads the peers on any event of their ConfigMap, whose data the stream does not carry, and on nothing else', () => {
    expect(reduceClusterMesh(mesh(true), ev('configmap', 'MODIFIED', 'kube-system', 'cilium-clustermesh'))).toBeUndefined()
    expect(reduceClusterMesh(mesh(true), ev('configmap', 'MODIFIED', 'kube-system', 'cilium-config'))).toBe(UNCHANGED)
    expect(reduceClusterMesh(mesh(true), ev('configmap', 'ADDED', 'shop', 'cilium-clustermesh'))).toBe(UNCHANGED)
    expect(reduceClusterMesh(mesh(true), ev('deployment', 'MODIFIED', 'kube-system', 'cilium'))).toBe(UNCHANGED)
  })

  it('reads again only when the cluster name of the cilium-agent container changes or the DaemonSet goes away', () => {
    expect(reduceClusterMesh(mesh(true), ev('daemonset', 'MODIFIED', 'kube-system', 'cilium', ciliumDS('t1-fsn', 'other')))).toBe(UNCHANGED)
    expect(reduceClusterMesh(mesh(true), ev('daemonset', 'MODIFIED', 'kube-system', 'cilium', ciliumDS('t1-hel')))).toBeUndefined()
    expect(reduceClusterMesh(mesh(true), ev('daemonset', 'DELETED', 'kube-system', 'cilium'))).toBeUndefined()
    expect(reduceClusterMesh({ ...mesh(true), self_cluster_name: undefined }, ev('daemonset', 'DELETED', 'kube-system', 'cilium'))).toBe(UNCHANGED)
    expect(reduceClusterMesh(mesh(true), ev('daemonset', 'MODIFIED', 'kube-system', 'kube-proxy', ciliumDS('t1-hel')))).toBe(UNCHANGED)
    expect(reduceClusterMesh(undefined, ev('daemonset', 'MODIFIED', 'kube-system', 'cilium', ciliumDS('t1-fsn')))).toBeUndefined()
    expect(reduceClusterMesh(undefined, ev('daemonset', 'MODIFIED', 'kube-system', 'kube-proxy'))).toBe(UNCHANGED)
  })
})

describe('networkingLive — the NetBird and Hubble tabs', () => {
  it('NetBird reads again for other replica numbers, a new or a removed Deployment of the namespace netbird, and nothing else', () => {
    expect(reduceNetBird(netbird, ev('deployment', 'MODIFIED', 'netbird', 'netbird-management', deploy(0, 1)))).toBe(UNCHANGED)
    expect(reduceNetBird(netbird, ev('deployment', 'MODIFIED', 'netbird', 'netbird-management', deploy(1, 1)))).toBeUndefined()
    expect(reduceNetBird(netbird, ev('deployment', 'ADDED', 'netbird', 'netbird-signal', deploy(0, 1)))).toBeUndefined()
    expect(reduceNetBird(netbird, ev('deployment', 'DELETED', 'netbird', 'netbird-management'))).toBeUndefined()
    expect(reduceNetBird(netbird, ev('deployment', 'DELETED', 'netbird', 'coturn'))).toBe(UNCHANGED)
    expect(reduceNetBird(netbird, ev('deployment', 'ADDED', 'shop', 'netbird-signal', deploy(1, 1)))).toBe(UNCHANGED)
    expect(reduceNetBird(netbird, ev('pod', 'ADDED', 'netbird', 'netbird-management-0'))).toBe(UNCHANGED)
    expect(reduceNetBird(undefined, ev('deployment', 'ADDED', 'netbird', 'coturn', deploy(1, 1)))).toBeUndefined()
    expect(reduceNetBird(undefined, ev('deployment', 'ADDED', 'shop', 'web', deploy(1, 1)))).toBe(UNCHANGED)
  })

  it('Hubble reads again for the relay and UI Deployments when their replicas change, and on any event of cilium-config', () => {
    expect(reduceHubble(hubble, ev('deployment', 'MODIFIED', 'kube-system', 'hubble-relay', deploy(1, 1)))).toBe(UNCHANGED)
    expect(reduceHubble(hubble, ev('deployment', 'MODIFIED', 'kube-system', 'hubble-ui', deploy(1, 1)))).toBeUndefined()
    expect(reduceHubble(hubble, ev('deployment', 'DELETED', 'kube-system', 'hubble-relay'))).toBeUndefined()
    expect(reduceHubble({ ...hubble, deployments: [] }, ev('deployment', 'ADDED', 'kube-system', 'hubble-ui', deploy(0, 1)))).toBeUndefined()
    expect(reduceHubble(hubble, ev('deployment', 'MODIFIED', 'kube-system', 'coredns', deploy(0, 2)))).toBe(UNCHANGED)
    expect(reduceHubble(hubble, ev('deployment', 'MODIFIED', 'shop', 'hubble-relay', deploy(0, 1)))).toBe(UNCHANGED)
    expect(reduceHubble(hubble, ev('configmap', 'MODIFIED', 'kube-system', 'cilium-config'))).toBeUndefined()
    expect(reduceHubble(hubble, ev('configmap', 'MODIFIED', 'kube-system', 'coredns'))).toBe(UNCHANGED)
    expect(reduceHubble(undefined, ev('deployment', 'MODIFIED', 'kube-system', 'hubble-ui', deploy(0, 1)))).toBeUndefined()
    expect(reduceHubble(undefined, ev('deployment', 'MODIFIED', 'kube-system', 'coredns', deploy(0, 1)))).toBe(UNCHANGED)
  })
})
