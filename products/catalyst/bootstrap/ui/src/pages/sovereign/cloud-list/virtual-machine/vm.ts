/**
 * vm — the reads and the actions of the Virtual machines page (INF-260).
 *
 * A virtual machine is the VirtualMachine (compose.openova.io) the Blueprint
 * bp-virtual-machine writes, named after its Application, in the
 * Application's namespace. The machine inventory sees the same machine as a
 * Machine (machines.openova.io) of class virtual-machine whose spec.externalID
 * is the VirtualMachine's uid; the inventory names it after its source and a
 * hash of that uid, never after the VirtualMachine. The machine controller's
 * reports are PolicyReports in the Machine's namespace, labelled with the
 * Machine's name.
 *
 * Every action goes through the Application routes: Stop, Start and Resize
 * edit the Application's parameters (powerState, flavor), Remove uninstalls
 * it. The page never writes a cluster object itself.
 */

import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { UNCHANGED, type K8sStreamEvent } from '@/lib/useLiveQuery'
import { deleteApplication, getApplication, updateApplication } from '@/lib/catalog.api'

export const LABEL_REPORT = 'machines.openova.io/report'
export const LABEL_MACHINE = 'machines.openova.io/machine'
export const LABEL_ORGANIZATION = 'catalyst.openova.io/organization'
/** The chart writes this annotation while deletionProtection is true. */
export const KEEP_ANNOTATION = 'helm.sh/resource-policy'
export const VM_KINDS = ['virtualmachine', 'machine', 'policyreport'] as const

export interface Condition {
  type?: string
  status?: string
  reason?: string
  message?: string
  lastTransitionTime?: string
}

export interface VMItem {
  apiVersion?: string
  kind?: string
  metadata?: { name?: string; namespace?: string; uid?: string; labels?: Record<string, string>; annotations?: Record<string, string> }
  spec?: { class?: string; externalID?: string; flavor?: string; image?: string; powerState?: string; stateless?: boolean }
  status?: {
    phase?: string
    ownership?: string
    primaryAddress?: string
    privateAddress?: string
    powerState?: string
    sbom?: { collectedAt?: string }
    conditions?: Condition[]
  }
  summary?: { pass?: number; fail?: number }
  results?: Array<{ result?: string; severity?: string; timestamp?: { seconds?: number } }>
  cluster?: string
}

export interface VMData {
  machines: VMItem[]
  inventory: VMItem[]
  reports: VMItem[]
}

export interface VMRow {
  vm: VMItem
  machine?: VMItem
  hardening?: VMItem
  vulnerability?: VMItem
}

async function list(sovereignId: string, kind: string, labelSelector = ''): Promise<VMItem[]> {
  const out: VMItem[] = []
  let cont = ''
  do {
    const qs = new URLSearchParams({ limit: '5000' })
    if (labelSelector) qs.set('labelSelector', labelSelector)
    if (cont) qs.set('continue', cont)
    const r = await authedFetch(`${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/k8s/${kind}?${qs.toString()}`, {
      headers: { Accept: 'application/json' },
    })
    if (!r.ok) throw new Error(`${kind}: HTTP ${r.status} ${(await r.text()).trim()}`)
    const body = (await r.json()) as { items?: VMItem[]; continue?: string }
    if (!Array.isArray(body.items)) throw new Error(`${kind}: the answer has no list items`)
    out.push(...body.items)
    cont = body.continue ?? ''
  } while (cont)
  return out
}

export async function fetchVirtualMachines(sovereignId: string): Promise<VMData> {
  const [machines, inventory, reports] = await Promise.all([
    list(sovereignId, 'virtualmachine'),
    list(sovereignId, 'machine'),
    list(sovereignId, 'policyreport', LABEL_REPORT),
  ])
  return { machines, inventory, reports }
}

/** Reads again on a virtual machine, machine or machine-report event; ignores every other report. */
export function reduceVirtualMachines(_current: VMData | undefined, ev: K8sStreamEvent): typeof UNCHANGED | undefined {
  if (ev.kind !== 'policyreport') return undefined
  const labels = ((ev.object['metadata'] ?? {}) as VMItem['metadata'])?.labels ?? {}
  return LABEL_REPORT in labels ? undefined : UNCHANGED
}

export const keyOf = (cluster: string | undefined, ns: string | undefined, name: string | undefined) => `${cluster ?? ''}|${ns ?? ''}|${name ?? ''}`

/** The class the inventory gives the Machine of a VirtualMachine. */
export const VM_MACHINE_CLASS = 'virtual-machine'

/**
 * One row per VirtualMachine, joined to its Machine by identity: the Machine
 * of class virtual-machine, on the same cluster, whose spec.externalID is the
 * VirtualMachine's uid (a uid is unique in its cluster). The reports join by
 * that Machine's namespace and name. A VirtualMachine with no such Machine,
 * or no uid yet, has no machine and no report.
 */
export function joinRows(data: VMData): VMRow[] {
  const machines = new Map<string, VMItem>()
  for (const m of data.inventory) {
    if (m.spec?.class === VM_MACHINE_CLASS && m.spec.externalID) machines.set(`${m.cluster ?? ''}|${m.spec.externalID}`, m)
  }
  const reports = new Map<string, VMItem>()
  for (const r of data.reports) {
    const l = r.metadata?.labels ?? {}
    reports.set(`${l[LABEL_REPORT]}#${keyOf(r.cluster, r.metadata?.namespace, l[LABEL_MACHINE])}`, r)
  }
  return [...data.machines]
    .sort((a, b) => keyOf(a.cluster, a.metadata?.namespace, a.metadata?.name).localeCompare(keyOf(b.cluster, b.metadata?.namespace, b.metadata?.name)))
    .map((vm) => {
      const machine = vm.metadata?.uid ? machines.get(`${vm.cluster ?? ''}|${vm.metadata.uid}`) : undefined
      if (!machine) return { vm }
      const k = keyOf(machine.cluster, machine.metadata?.namespace, machine.metadata?.name)
      return { vm, machine, hardening: reports.get(`hardening#${k}`), vulnerability: reports.get(`vulnerability#${k}`) }
    })
}

export const desiredPower = (vm: VMItem) => vm.spec?.powerState || 'Running'

/** The cloud's word for the power state, read as Running or Stopped; undefined when the cloud said nothing or a word the page does not know. */
export function observedPower(vm: VMItem): 'Running' | 'Stopped' | undefined {
  const s = (vm.status?.powerState ?? '').trim().toLowerCase()
  if (['running', 'active', 'on', 'poweredon'].includes(s)) return 'Running'
  if (['stopped', 'shutoff', 'off', 'poweredoff', 'stop'].includes(s)) return 'Stopped'
  return undefined
}

/** True when the cloud reports a power state other than the one the Application asks for. */
export function powerDrifted(vm: VMItem): boolean {
  const seen = observedPower(vm)
  return seen !== undefined && seen !== desiredPower(vm)
}

export const deletionProtected = (vm: VMItem) => vm.metadata?.annotations?.[KEEP_ANNOTATION] === 'keep'

export const organization = (vm: VMItem) => vm.metadata?.labels?.[LABEL_ORGANIZATION] || vm.metadata?.namespace || '—'

export const address = (row: VMRow) => row.vm.status?.privateAddress || row.machine?.status?.primaryAddress || '—'

export function conditionsText(vm: VMItem): string {
  const cs = vm.status?.conditions ?? []
  if (cs.length === 0) return '—'
  return cs.map((c) => (c.status === 'True' ? `${c.type}` : `${c.type}: ${c.status}${c.reason ? ` (${c.reason})` : ''}`)).join(', ')
}

export function findings(report: VMItem | undefined): string {
  if (!report) return '—'
  const results = report.results ?? []
  const open = (r: (typeof results)[number]) => r.result === 'fail' && (r.severity === 'critical' || r.severity === 'high')
  const count = (s: string) => results.filter((r) => open(r) && r.severity === s).length
  return `${count('critical')} critical, ${count('high')} high`
}

const utc = (t: number) => `${new Date(t).toISOString().slice(0, 16).replace('T', ' ')} UTC`

export function lastScan(row: VMRow): string {
  const times = [Date.parse(row.machine?.status?.sbom?.collectedAt ?? '')]
  for (const r of row.hardening?.results ?? []) times.push((r.timestamp?.seconds ?? NaN) * 1000)
  const newest = Math.max(...times.filter((t) => Number.isFinite(t)))
  return Number.isFinite(newest) ? utc(newest) : '—'
}

/** The time of the machine's Patched condition; "—" while the inventory reports no patch. */
export function lastPatch(row: VMRow): string {
  const c = (row.machine?.status?.conditions ?? []).find((x) => x.type === 'Patched' && x.status === 'True')
  const t = Date.parse(c?.lastTransitionTime ?? '')
  return Number.isFinite(t) ? utc(t) : '—'
}

/**
 * setParameters reads the Application and writes its parameters back with
 * the given keys changed, through the Application edit route.
 */
export async function setParameters(sovereignId: string, name: string, namespace: string, changes: Record<string, unknown>): Promise<void> {
  const app = await getApplication(sovereignId, name, namespace)
  if (!app) throw new Error(`the Application ${namespace}/${name} does not exist`)
  await updateApplication(sovereignId, name, { parameters: { ...(app.parameters ?? {}), ...changes } }, { namespace })
}

/** removeMachine uninstalls the Application through the Application uninstall route. */
export async function removeMachine(sovereignId: string, name: string, namespace: string): Promise<void> {
  await deleteApplication(sovereignId, name, { namespace })
}
