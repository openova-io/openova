/**
 * model.ts — what the Sources pages compute without drawing anything: the
 * tabs of the migration area, the form of a source and its problems and spec,
 * the epoch of a login, and the cells of a source in the list. The pages and
 * dialogs import it; the tests read it directly.
 */
import { conditionOf, nameProblem, pinnedImage, readyText, rec, str, type MigrationObject } from './migration.api'

export type MigrationTab = 'sources' | 'plans' | 'migrations'

export const MIGRATION_TABS: readonly { id: MigrationTab; label: string; path: string }[] = [
  { id: 'sources', label: 'Sources', path: '/migration/sources' },
  { id: 'plans', label: 'Plans', path: '/migration/plans' },
  { id: 'migrations', label: 'Migrations', path: '/migration/migrations' },
]

/** An integer of a text field, or NaN when the text is not a whole number. */
export function intOf(s: string): number {
  return /^\s*\d+\s*$/.test(s) ? Number(s.trim()) : NaN
}

export type SourceType = 'vsphere' | 'image'

export interface SourceForm {
  name: string
  type: SourceType
  url: string
  thumbprint: string
  caBundle: string
  epoch: string
  libraryImage: string
  connectionsPerHost: string
  machinesInFlight: string
  /** The address ranges of the server and of every host, one a line or separated by commas. */
  networkCIDRs: string
}

export const EMPTY_SOURCE: SourceForm = {
  name: '',
  type: 'vsphere',
  url: '',
  thumbprint: '',
  caBundle: '',
  epoch: '1',
  libraryImage: '',
  connectionsPerHost: '2',
  machinesInFlight: '4',
  networkCIDRs: '',
}

const THUMBPRINT = /^([0-9A-Fa-f]{2}:){19}[0-9A-Fa-f]{2}$/
const IPV4_CIDR = /^((25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\/(3[0-2]|[12]?\d)$/
const IPV6_CIDR = /^[0-9A-Fa-f:]*:[0-9A-Fa-f:]*\/(12[0-8]|1[01]\d|[1-9]?\d)$/

/** The ranges of the text, in order, without blanks. */
export function cidrsOf(text: string): string[] {
  return text
    .split(/[\s,]+/)
    .map((s) => s.trim())
    .filter(Boolean)
}

/** What keeps the form from being saved, as sentences; none when it may be saved. */
export function sourceProblems(f: SourceForm): string[] {
  const out: string[] = []
  const np = nameProblem(f.name)
  if (np) out.push(np)
  const conn = intOf(f.connectionsPerHost)
  if (!(conn >= 1 && conn <= 8)) out.push('Disks read at once from one host is a whole number from 1 to 8.')
  const inflight = intOf(f.machinesInFlight)
  if (!(inflight >= 1 && inflight <= 50)) out.push('Machines in flight is a whole number from 1 to 50.')
  if (f.type === 'image') return out
  const url = f.url.trim()
  if (!url.startsWith('https://') || url.length <= 'https://'.length) out.push('The address of the server begins with https://.')
  if (!THUMBPRINT.test(f.thumbprint.trim())) out.push('The thumbprint is the SHA-1 fingerprint of the certificate: 20 hex pairs joined by colons.')
  const epoch = intOf(f.epoch)
  if (!(epoch >= 1)) out.push('The credential epoch is a whole number of at least 1.')
  if (!pinnedImage(f.libraryImage.trim())) out.push('The disk library image is pinned by digest: it ends in @sha256: and 64 hex digits.')
  const cidrs = cidrsOf(f.networkCIDRs)
  if (!cidrs.length) out.push('Give the address range of the server and of every host it runs on.')
  for (const c of cidrs) if (!IPV4_CIDR.test(c) && !IPV6_CIDR.test(c)) out.push(`${c} is not an address range such as 192.0.2.10/32.`)
  return out
}

/** The spec the form commits. A field the type forbids is never sent. */
export function sourceSpec(f: SourceForm): Record<string, unknown> {
  const limits = { connectionsPerHost: intOf(f.connectionsPerHost), machinesInFlight: intOf(f.machinesInFlight) }
  if (f.type === 'image') return { type: 'image', limits }
  return {
    type: 'vsphere',
    url: f.url.trim(),
    thumbprint: f.thumbprint.trim().toUpperCase(),
    ...(f.caBundle.trim() ? { caBundle: f.caBundle.trim() } : {}),
    // The credential is named by the source itself: the route refuses any other name.
    credentials: { name: f.name, epoch: intOf(f.epoch) },
    readPath: 'vddk',
    diskLibrary: { image: f.libraryImage.trim() },
    limits,
    networkCIDRs: cidrsOf(f.networkCIDRs),
  }
}

/** The source a login is stored for: its name, its committed spec and the epoch the dialog proposes. */
export interface CredentialTarget {
  name: string
  spec: Record<string, unknown>
  epoch: number
}

/** The epoch the source names, or 0 when it names none. */
export function epochOf(spec: Record<string, unknown> | undefined): number {
  const e = rec(spec?.credentials).epoch
  return typeof e === 'number' && Number.isInteger(e) ? e : 0
}

/**
 * The epoch proposed for a source in the list: its own epoch while no login is
 * mounted at it yet (a source that was never logged in), the next one otherwise
 * (a replacement).
 */
export function proposedEpoch(o: MigrationObject): number {
  const current = epochOf(o.spec)
  const reasons = ['Ready', 'Connected'].map((t) => conditionOf(o, t)?.reason)
  const never = !o.status?.conditions?.length || reasons.includes('CredentialNotMounted')
  return never ? Math.max(1, current) : current + 1
}

/** What keeps a login from being stored, as sentences; none when it may be stored. */
export function credentialProblems(current: number, epoch: string, username: string, password: string, storedAt = 0): string[] {
  const out: string[] = []
  const e = intOf(epoch)
  if (!(e >= 1)) out.push('The epoch is a whole number of at least 1.')
  else if (e < current) out.push(`The source names epoch ${current}: a login is stored at that epoch or a higher one.`)
  // The login of this epoch is already stored: a retry only commits the spec.
  if (e === storedAt) return out
  if (!username.trim()) out.push('Give the user name.')
  if (!password) out.push('Give the password.')
  return out
}

/** The cells of one source, in the order of the columns. */
export function sourceCells(o: MigrationObject): string[] {
  const spec = o.spec ?? {}
  const type = str(spec.type)
  const cred = rec(spec.credentials)
  return [
    o.metadata.name,
    type === 'vsphere' ? 'vCenter server' : type === 'image' ? 'disk image files' : type || '—',
    str(spec.url) || '—',
    readyText(o),
    str(cred.name) ? `${str(cred.name)}, epoch ${epochOf(spec)}` : '—',
    str(o.status?.product) || '—',
  ]
}
