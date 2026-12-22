/**
 * firewall — the reads, the rows and the write of the Firewalls page (NET-259).
 *
 * The page reads the Gateways (gateway.networking.k8s.io) and the
 * WebApplicationFirewalls (compose.openova.io) of the informer cache through
 * the generic route GET /api/v1/sovereigns/{id}/k8s/{kind}. The firewall of a
 * Gateway is the WebApplicationFirewall on the same cluster, in the Gateway's
 * namespace, whose spec.gatewayRef.name names the Gateway.
 *
 * The write is the git-class route pair of catalyst-api,
 * PUT and DELETE /api/v1/sovereigns/{id}/gateways/{namespace}/{name}/firewall:
 * one commit each (ADR-0021). The page never writes a cluster object. A write
 * carries If-Match with the revision of the base: the committed file a
 * previous answer named ("absent" when the page knows none). The base comes
 * only from an answer of the write route, a success or a conflict, never from
 * the live read.
 *
 * What the page offers is what the same route's GET answers for the Gateway:
 * each implementation, whether the primary region can run it and why not. The
 * page holds no list of its own.
 *
 * Ready, reason and lastProofAt are written by the hourly proof alone; the
 * page shows them as read and never works ready out from anything else.
 */

import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'

export const FIREWALL_KINDS = ['gateway', 'webapplicationfirewall'] as const
/** The annotation the intent writer puts on every object of a commit (catalyst-api internal/intent). */
export const CHANGE_ID_ANNOTATION = 'catalyst.openova.io/change-id'
/** The values the WebApplicationFirewall definition allows. */
export const MODES = ['detect', 'block'] as const
export const LEVELS = [1, 2, 3, 4] as const
/** The If-Match of a write the page has no base for: a create. */
export const ABSENT = 'absent'
export const NOT_PROVEN = 'not proven yet'
export const NO_FIREWALL = 'no web application firewall in the path'

export interface K8sObject {
  metadata?: { name?: string; namespace?: string; annotations?: Record<string, string> }
  spec?: {
    gatewayRef?: { name?: string }
    mode?: string
    level?: number
    ruleSet?: { version?: string }
    crossplane?: { compositionRef?: { name?: string } }
  }
  status?: { implementation?: string; effectiveMode?: string; ready?: boolean; reason?: string; lastProofAt?: string }
  cluster?: string
}

export interface FirewallData {
  gateways: K8sObject[]
  firewalls: K8sObject[]
  /** The primary region, the list's cluster: the one region the write route acts on. */
  primary: string
}

export interface Choice {
  implementation: string
  mode: string
  level: number
}

/**
 * The base of the next write of one Gateway: what the write route last
 * answered. state is the answer's ("applied", "committed",
 * "awaiting-approval"), or "conflict" for a base a 409 or a 428 named.
 */
export interface Base {
  revision: string
  committed: Choice | null
  changeId: string
  state: string
  pullRequestUrl?: string
}

export type RowState =
  | { kind: 'none' }
  | { kind: 'pending'; base: Base; live?: K8sObject }
  | { kind: 'live'; live: K8sObject }

export interface Row {
  gateway: K8sObject
  key: string
  target: string
  state: RowState
  /** A Gateway of the primary region: the only rows the write route acts on. */
  writer: boolean
}

async function list(sovereignId: string, kind: string): Promise<{ items: K8sObject[]; cluster: string }> {
  const out: K8sObject[] = []
  let cont = ''
  let cluster = ''
  do {
    const qs = new URLSearchParams({ limit: '5000' })
    if (cont) qs.set('continue', cont)
    const r = await authedFetch(`${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/k8s/${kind}?${qs.toString()}`, {
      headers: { Accept: 'application/json' },
    })
    if (!r.ok) throw new Error(`${kind}: HTTP ${r.status} ${(await r.text()).trim()}`)
    const body = (await r.json()) as { items?: K8sObject[]; continue?: string; cluster?: string }
    if (!Array.isArray(body.items)) throw new Error(`${kind}: the answer has no list items`)
    out.push(...body.items)
    cluster = body.cluster ?? cluster
    cont = body.continue ?? ''
  } while (cont)
  return { items: out, cluster }
}

export async function fetchFirewalls(sovereignId: string): Promise<FirewallData> {
  const [gateways, firewalls] = await Promise.all([list(sovereignId, 'gateway'), list(sovereignId, 'webapplicationfirewall')])
  return { gateways: gateways.items, firewalls: firewalls.items, primary: gateways.cluster }
}

/** The key of the write route's target: the Gateway's namespace and name (the write acts on the primary region). */
export const targetOf = (ns: string | undefined, name: string | undefined) => `${ns ?? ''}/${name ?? ''}`

const rowKey = (o: K8sObject) => `${o.cluster ?? ''}|${o.metadata?.namespace ?? ''}|${o.metadata?.name ?? ''}`

/** True while the base names a commit the region has not shown yet. */
export function waiting(base: Base | undefined): base is Base {
  return base !== undefined && (base.state === 'committed' || base.state === 'awaiting-approval')
}

/** True when the live read shows what the base committed: the object with its change id, or no object after a removal. */
export function shows(base: Base, live: K8sObject | undefined): boolean {
  if (base.committed === null) return live === undefined
  return live !== undefined && live.metadata?.annotations?.[CHANGE_ID_ANNOTATION] === base.changeId
}

/**
 * One row per Gateway, sorted by cluster, namespace and name. A row whose base
 * waits for its commit and whose live read does not show it yet is pending;
 * else a row with a firewall shows the live firewall; else it has none. A base
 * is the primary region's: a row of another region (a cluster other than the
 * list's) never takes one and is not written from. The API stamps an item
 * with its cluster only when more than one cluster answered the list, and the
 * list's own cluster always answers: an item without a stamp is the list's.
 */
export function joinRows(data: FirewallData, bases: Readonly<Record<string, Base>>): Row[] {
  const clusterOf = (o: K8sObject) => o.cluster || data.primary
  return [...data.gateways]
    .sort((a, b) => rowKey(a).localeCompare(rowKey(b)))
    .map((gateway) => {
      const ns = gateway.metadata?.namespace
      const name = gateway.metadata?.name
      const target = targetOf(ns, name)
      const writer = clusterOf(gateway) === data.primary
      const live = data.firewalls.find((f) => clusterOf(f) === clusterOf(gateway) && f.metadata?.namespace === ns && f.spec?.gatewayRef?.name === name)
      const base = writer ? bases[target] : undefined
      let state: RowState
      if (waiting(base) && !shows(base, live)) state = { kind: 'pending', base, live }
      else if (live) state = { kind: 'live', live }
      else state = { kind: 'none' }
      return { gateway, key: rowKey(gateway), target, state, writer }
    })
}

/** The implementation a firewall runs: the one its status names, else the one its composition names. */
export function implementationOf(f: K8sObject): string {
  return f.status?.implementation || (f.spec?.crossplane?.compositionRef?.name ?? '').replace(/^waf-/, '') || '—'
}

/**
 * The proof's ready as read: "ready" or "not ready" once the proof has run
 * (status.lastProofAt), else "not proven yet". The composition sets ready as
 * soon as the composed object exists, so ready alone proves nothing.
 */
export function readyText(f: K8sObject | undefined): string {
  if (!f?.status?.lastProofAt) return NOT_PROVEN
  return f.status.ready === true ? 'ready' : 'not ready'
}

export const lastProofText = (f: K8sObject | undefined) => f?.status?.lastProofAt || NOT_PROVEN

/**
 * The choice a live firewall holds, the start of an edit when the page has no
 * base. The implementation is empty where there is no firewall yet: the dialog
 * takes the first one the route offers.
 */
export function choiceOf(f: K8sObject | undefined, base: Base | undefined): Choice {
  if (base?.committed) return base.committed
  return {
    implementation: f ? implementationOf(f) : '',
    mode: f?.spec?.mode || 'detect',
    level: typeof f?.spec?.level === 'number' ? f.spec.level : 1,
  }
}

/** One implementation as the firewall route lists it: a reason where the region cannot run it. */
export interface Option {
  name: string
  available: boolean
  reason?: string
}

const routeOf = (sovereignId: string, ns: string, name: string) =>
  `${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/gateways/${encodeURIComponent(ns)}/${encodeURIComponent(name)}/firewall`

/** The implementations of the definition with what a write would answer for each on Gateway ns/name. */
export async function fetchOptions(sovereignId: string, ns: string, name: string): Promise<Option[]> {
  const r = await authedFetch(routeOf(sovereignId, ns, name), { headers: { Accept: 'application/json' } })
  const text = await r.text()
  if (!r.ok) throw new Error(`HTTP ${r.status} ${text.trim()}`)
  const body = JSON.parse(text) as { implementations?: Option[] }
  if (!Array.isArray(body.implementations)) throw new Error('the answer lists no implementations')
  return body.implementations
}

export type WriteResult =
  | { ok: true; base: Base }
  | { ok: false; status: number; message: string; conflict?: Base; fields?: string[] }

interface Answer {
  changeId?: string
  state?: string
  committed?: Choice | null
  revision?: string
  pullRequestUrl?: string
  currentRevision?: string
  message?: string
  error?: string
  fields?: Array<{ path?: string; message?: string }>
}

/**
 * Writes the firewall of Gateway ns/name: PUT with a choice adds or changes
 * it, DELETE removes it. If-Match is the base's revision, "absent" without
 * one. A success answers the next base; a conflict (409), and a removal
 * of a committed file without a base (428), answer the base the committed
 * file gives.
 */
export async function writeFirewall(sovereignId: string, ns: string, name: string, base: Base | undefined, choice: Choice | null): Promise<WriteResult> {
  const url = routeOf(sovereignId, ns, name)
  const headers: Record<string, string> = { Accept: 'application/json', 'If-Match': `"${base?.revision || ABSENT}"` }
  if (choice) headers['Content-Type'] = 'application/json'
  const r = await authedFetch(url, { method: choice ? 'PUT' : 'DELETE', headers, body: choice ? JSON.stringify(choice) : undefined })
  const text = await r.text()
  let body: Answer = {}
  try {
    body = text ? (JSON.parse(text) as Answer) : {}
  } catch {
    body = { message: text.trim() }
  }
  if (r.ok) {
    return {
      ok: true,
      base: { revision: body.revision ?? '', committed: body.committed ?? null, changeId: body.changeId ?? '', state: body.state ?? '', pullRequestUrl: body.pullRequestUrl },
    }
  }
  const message = body.message || body.error || `HTTP ${r.status}`
  // A conflict that names the revision this write carried is no new base: a
  // retry would send the same write again, so it is an error.
  if ((r.status === 409 || r.status === 428) && typeof body.currentRevision === 'string' && body.currentRevision !== (base?.revision || ABSENT)) {
    return { ok: false, status: r.status, message, conflict: { revision: body.currentRevision, committed: body.committed ?? null, changeId: '', state: 'conflict' } }
  }
  const fields = (body.fields ?? []).map((f) => f.path ?? '').filter((p) => p !== '')
  return { ok: false, status: r.status, message, fields: fields.length > 0 ? fields : undefined }
}

export const choiceText = (c: Choice | null) => (c ? `${c.implementation}, ${c.mode}, level ${c.level}` : 'no firewall')
