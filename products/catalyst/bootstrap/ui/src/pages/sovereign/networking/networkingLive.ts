/**
 * networkingLive — what an event of the Sovereign's Kubernetes state stream
 * does to the reads of the Networking tabs (CTL-374). Each tab reads its
 * route once through useLiveQuery (src/lib/useLiveQuery.ts) and reads it
 * again only when an event shows that what the tab shows is out of date.
 *
 * The routes (products/catalyst/bootstrap/api/internal/handler/networking.go)
 * build each answer from the informer cache of the Sovereign's primary
 * cluster, and two of them read a ConfigMap whose data the stream does not
 * carry. So no reducer writes a value of its own: it compares what the
 * event's object would put on the tab with what the tab holds and answers
 *
 *   - UNCHANGED when the object is not one the tab reads, or when it would
 *     show the same (a status change the tab does not show), so nothing is
 *     read;
 *   - undefined (read once, in the hook's 250 ms window) when it would
 *     show something else, when the tab does not hold it yet, when it goes
 *     away from the tab, for any event of the ConfigMap the route reads, and
 *     for any event of an object the tab reads while the read holds no value.
 *
 * What each route shows, and so what each reducer compares:
 *   - Policies: one row per NetworkPolicy, CiliumNetworkPolicy and
 *     CiliumClusterwideNetworkPolicy (kind, namespace, name, the number of
 *     ingress and egress rules), and the count of each kind.
 *   - ClusterMesh: whether the Secret kube-system/cilium-clustermesh-keys
 *     exists, the peers of the ConfigMap kube-system/cilium-clustermesh, and
 *     the cluster name the cilium-agent container of the DaemonSet
 *     kube-system/cilium is started with.
 *   - NetBird: the Deployments of the namespace netbird, with ready and
 *     desired replicas.
 *   - Hubble: the Deployments kube-system/hubble-relay and hubble-ui, with
 *     ready and desired replicas, and the ConfigMap kube-system/cilium-config.
 *
 * The tabs keep no stream and no scope gate of their own: the hook opens the
 * stream, and never in an Organization session, where a tab reads every 60
 * seconds.
 */

import { UNCHANGED, type K8sStreamEvent } from '@/lib/useLiveQuery'
import type {
  ClusterMeshResponse,
  ComponentDeployment,
  HubbleResponse,
  NetBirdResponse,
  NetworkingPoliciesResponse,
} from './networking.api'

/** The stream kinds of the policy rows, with the kind name the route gives each row. */
const POLICY_KIND_NAMES: Record<string, string> = {
  networkpolicy: 'NetworkPolicy',
  ciliumnetworkpolicy: 'CiliumNetworkPolicy',
  ciliumclusterwidenetworkpolicy: 'CiliumClusterwideNetworkPolicy',
}

/** The kinds each tab's read depends on. */
export const POLICY_KINDS = Object.keys(POLICY_KIND_NAMES)
export const CLUSTERMESH_KINDS = ['secret', 'configmap', 'daemonset'] as const
export const NETBIRD_KINDS = ['deployment'] as const
export const HUBBLE_KINDS = ['deployment', 'configmap'] as const

type Reduced<T> = T | typeof UNCHANGED | undefined
type Obj = Record<string, unknown>

const READ = undefined

function meta(ev: K8sStreamEvent): { name: string; namespace: string } {
  const m = ((ev.object as Obj).metadata ?? {}) as { name?: string; namespace?: string }
  return { name: m.name ?? '', namespace: m.namespace ?? '' }
}

function field(o: unknown, ...path: string[]): unknown {
  let at = o
  for (const p of path) {
    if (at === null || typeof at !== 'object') return undefined
    at = (at as Obj)[p]
  }
  return at
}

function rules(o: unknown, key: 'ingress' | 'egress'): number {
  const v = field(o, 'spec', key)
  return Array.isArray(v) ? v.length : 0
}

/** The row the NetBird and Hubble routes build from a Deployment. */
function deploymentRow(o: unknown, name: string, namespace: string): ComponentDeployment {
  const num = (v: unknown) => (typeof v === 'number' ? v : 0)
  const ready = num(field(o, 'status', 'readyReplicas'))
  const desired = num(field(o, 'status', 'replicas'))
  return { name, namespace, ready, desired, available: ready > 0 && ready === desired }
}

/**
 * A Deployment row of a tab: a change of ready or desired replicas, a new
 * row or a row that goes away reads again; the same numbers read nothing.
 */
function compareRow(rows: ComponentDeployment[] | undefined, ev: K8sStreamEvent, name: string, namespace: string): Reduced<never> {
  if (rows === undefined) return READ
  const held = rows.find((r) => r.name === name)
  if (ev.type === 'DELETED') return held ? READ : UNCHANGED
  if (!held) return READ
  const now = deploymentRow(ev.object, name, namespace)
  return now.ready === held.ready && now.desired === held.desired && now.available === held.available ? UNCHANGED : READ
}

/** The Policies tab. */
export function reducePolicies(current: NetworkingPoliciesResponse | undefined, ev: K8sStreamEvent): Reduced<NetworkingPoliciesResponse> {
  const kind = POLICY_KIND_NAMES[ev.kind]
  if (kind === undefined) return UNCHANGED
  if (current === undefined) return READ
  const { name, namespace } = meta(ev)
  const held = current.items.find((r) => r.kind === kind && r.namespace === namespace && r.name === name)
  if (ev.type === 'DELETED') return held ? READ : UNCHANGED
  if (!held) return READ
  const same =
    rules(ev.object, 'ingress') === (held.ingress_rules ?? 0) && rules(ev.object, 'egress') === (held.egress_rules ?? 0)
  return same ? UNCHANGED : READ
}

/** The ClusterMesh tab. */
export function reduceClusterMesh(current: ClusterMeshResponse | undefined, ev: K8sStreamEvent): Reduced<ClusterMeshResponse> {
  const { name, namespace } = meta(ev)
  if (namespace !== 'kube-system') return UNCHANGED
  if (ev.kind === 'secret' && name === 'cilium-clustermesh-keys') {
    if (current === undefined) return READ
    return current.mesh_keys_present === (ev.type !== 'DELETED') ? UNCHANGED : READ
  }
  // The stream carries a ConfigMap without its data: the peers are read.
  if (ev.kind === 'configmap' && name === 'cilium-clustermesh') return READ
  if (ev.kind === 'daemonset' && name === 'cilium') {
    if (current === undefined) return READ
    return selfClusterName(ev) === (current.self_cluster_name ?? '') ? UNCHANGED : READ
  }
  return UNCHANGED
}

/** The --cluster-name the route takes from the cilium-agent container, '' when the DaemonSet goes away. */
function selfClusterName(ev: K8sStreamEvent): string {
  if (ev.type === 'DELETED') return ''
  const containers = field(ev.object, 'spec', 'template', 'spec', 'containers')
  let out = ''
  for (const c of Array.isArray(containers) ? containers : []) {
    if (field(c, 'name') !== 'cilium-agent') continue
    const args = field(c, 'args')
    for (const a of Array.isArray(args) ? args : []) {
      if (typeof a === 'string' && a.startsWith('--cluster-name=')) out = a.slice('--cluster-name='.length)
    }
  }
  return out
}

/** The NetBird tab. */
export function reduceNetBird(current: NetBirdResponse | undefined, ev: K8sStreamEvent): Reduced<NetBirdResponse> {
  const { name, namespace } = meta(ev)
  if (ev.kind !== 'deployment' || namespace !== 'netbird') return UNCHANGED
  return compareRow(current?.deployments, ev, name, namespace)
}

/** The Hubble tab. */
export function reduceHubble(current: HubbleResponse | undefined, ev: K8sStreamEvent): Reduced<HubbleResponse> {
  const { name, namespace } = meta(ev)
  if (namespace !== 'kube-system') return UNCHANGED
  // The stream carries a ConfigMap without its data: the Hubble flags are read.
  if (ev.kind === 'configmap' && name === 'cilium-config') return READ
  if (ev.kind !== 'deployment' || (name !== 'hubble-relay' && name !== 'hubble-ui')) return UNCHANGED
  return compareRow(current?.deployments, ev, name, namespace)
}
