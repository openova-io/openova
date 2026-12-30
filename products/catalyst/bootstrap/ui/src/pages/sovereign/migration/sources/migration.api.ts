/**
 * migration.api.ts — the client of the migration pages (Sources, Plans and
 * Migrations; the actions of a migration are in ../migrations).
 *
 * Reads: the objects of bp-vm-migration (group migration.openova.io, all in the
 * namespace vm-migration-system) come from the generic k8s list of the
 * Sovereign, kept current by the live-query hook: an event of the kind reads
 * the list again, no interval timer.
 *
 * Writes: the intent routes of the migration area.
 *   PUT /api/v1/migration/{route}/{name}                     {"spec": {...}}  a commit into Git
 *   PUT /api/v1/migration/source-providers/{name}/credentials {"epoch", "username", "password"}  204
 *   GET /api/v1/migration/source-providers/{name}/machines?name=&limit=  the machine picker
 * The credential goes to the secret store and is never read back.
 */
import { useQueryClient } from '@tanstack/react-query'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { useLiveQuery } from '@/lib/useLiveQuery'

/** The one namespace of every migration object. */
export const NAMESPACE = 'vm-migration-system'

/** The kinds of the pages, by their name in the k8s list. */
export type MigrationKind = 'sourceprovider' | 'networkmap' | 'storagemap' | 'migrationplan'

/** The kinds the pages list: the written ones and the migrations, which are moved by their actions. */
export type ListKind = MigrationKind | 'migration'

/** The path segment of each kind in the intent routes. */
export const ROUTE_OF: Record<MigrationKind, string> = {
  sourceprovider: 'source-providers',
  networkmap: 'network-maps',
  storagemap: 'storage-maps',
  migrationplan: 'plans',
}

export interface Condition {
  type: string
  status: string
  reason?: string
  message?: string
}

export interface MigrationObject {
  metadata: { name: string; namespace?: string; generation?: number }
  spec?: Record<string, unknown>
  status?: { observedGeneration?: number; conditions?: Condition[]; [k: string]: unknown }
}

export const NOT_ALLOWED = 'You are not allowed to do this.'
export const TRY_AGAIN = 'The change cannot be committed right now. Try again in a moment.'

/** The refusal code of the migration routes on a Sovereign without bp-vm-migration; the lists below take it too. */
export const NOT_INSTALLED = 'migration-not-installed'

/**
 * The k8s list answers in plain text for a kind the cluster does not serve. A
 * cluster it does not know is another fault with a similar text.
 */
const KIND_NOT_SERVED = /^k8scache: kind "[^"]*" not registered\s*$/

export class MigrationError extends Error {
  readonly status: number
  readonly code: string
  constructor(status: number, code: string, sentence: string) {
    super(sentence)
    this.name = 'MigrationError'
    this.status = status
    this.code = code
  }
}

interface Refusal {
  error?: unknown
  message?: unknown
  detail?: unknown
  fields?: unknown
  flavors?: unknown
  by?: unknown
}

function strings(v: unknown): string[] {
  return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : []
}

const KIND_WORD: Record<string, string> = {
  SourceProvider: 'source',
  NetworkMap: 'network map',
  StorageMap: 'storage map',
  MigrationPlan: 'plan',
  Migration: 'migration',
  MigrationWave: 'wave',
}

/** The sentence of a refused call, from the codes of the migration routes. */
export function refusalSentence(status: number, b: Refusal): string {
  const code = typeof b.error === 'string' ? b.error : ''
  if (status === 401 || status === 403) return NOT_ALLOWED
  if (code === 'schema-invalid') {
    const fields = Array.isArray(b.fields)
      ? b.fields
          .map((f) => (f && typeof f === 'object' ? (f as { path?: unknown; message?: unknown }) : {}))
          .map((f) => `${String(f.path ?? '')}: ${String(f.message ?? '')}`)
      : []
    return fields.length ? `The spec does not match the schema of the kind: ${fields.join('; ')}.` : 'The spec does not match the schema of the kind.'
  }
  if (code === 'flavor-unknown') {
    const offered = strings(b.flavors)
    return offered.length
      ? `A flavor is not offered for virtual machines. Offered: ${offered.join(', ')}.`
      : 'A flavor is not offered for virtual machines, and none is offered.'
  }
  if (code === 'in-use') {
    const by = Array.isArray(b.by)
      ? b.by
          .map((x) => (x && typeof x === 'object' ? (x as { kind?: unknown; name?: unknown }) : {}))
          .map((x) => `${KIND_WORD[String(x.kind)] ?? String(x.kind ?? '')} ${String(x.name ?? '')}`.trim())
      : []
    return by.length ? `It is still used by ${by.join(', ')}.` : 'It is still used by another migration object.'
  }
  if (code === 'credentials-name') return 'The credential of a source is named by the source itself.'
  if (code === 'epoch-exists') return 'A credential of this epoch is already stored. Choose a higher epoch.'
  if (code === 'secret-store-unavailable') return 'The secret store cannot be reached. Try again in a moment.'
  if (code === 'source-unreachable') return 'The source cannot be reached.'
  if (code === 'source-timeout') return 'The source did not answer within 30 seconds.'
  if (code === 'git-unavailable' || code === 'audit-unavailable') return TRY_AGAIN
  if (code === 'conflict') return 'Someone else changed this object. Read it again before saving.'
  if (typeof b.detail === 'string' && b.detail.trim()) return b.detail.trim()
  if (typeof b.message === 'string' && b.message.trim()) return b.message.trim()
  return `The server answered ${status}.`
}

async function call<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await authedFetch(url, init)
  const text = await res.text()
  let body: unknown = undefined
  if (text) {
    try {
      body = JSON.parse(text)
    } catch {
      body = text
    }
  }
  if (!res.ok) {
    if (res.status === 404 && KIND_NOT_SERVED.test(text)) {
      throw new MigrationError(404, NOT_INSTALLED, 'Migration is not installed on this Sovereign.')
    }
    const b = (body && typeof body === 'object' ? body : {}) as Refusal
    throw new MigrationError(res.status, typeof b.error === 'string' ? b.error : `http-${res.status}`, refusalSentence(res.status, b))
  }
  return body as T
}

/** Every object of a kind in the namespace of the migration objects, all pages of the list. */
export async function listObjects(sovereignId: string, kind: ListKind): Promise<MigrationObject[]> {
  const out: MigrationObject[] = []
  let cont = ''
  do {
    const q = new URLSearchParams({ limit: '5000', namespace: NAMESPACE })
    if (cont) q.set('continue', cont)
    const page = await call<{ items?: MigrationObject[]; continue?: string }>(
      `${API_BASE}/v1/sovereigns/${encodeURIComponent(sovereignId)}/k8s/${kind}?${q.toString()}`,
    )
    for (const o of page?.items ?? []) {
      if (!o?.metadata?.name) continue
      if (o.metadata.namespace && o.metadata.namespace !== NAMESPACE) continue
      out.push(o)
    }
    cont = page?.continue ?? ''
  } while (cont)
  return out.sort((a, b) => a.metadata.name.localeCompare(b.metadata.name))
}

const KEY = ['live', 'migration'] as const

/** The live list of one kind; a change of the kind reads it again. */
export function useMigrationList(sovereignId: string, kind: ListKind) {
  return useLiveQuery<MigrationObject[]>({
    queryKey: [...KEY, kind, sovereignId],
    queryFn: () => listObjects(sovereignId, kind),
    sovereignId,
    kinds: [kind],
    retry: false,
  })
}

/** Reads every migration list again after a write, ahead of the event. */
export function useRefreshMigration() {
  const qc = useQueryClient()
  return () => void qc.invalidateQueries({ queryKey: [...KEY] })
}

/** The If-Match of a create: the route refuses with a conflict when the object already exists. */
export const ABSENT = 'absent'

const WORD_OF: Record<MigrationKind, string> = {
  sourceprovider: 'source',
  networkmap: 'network map',
  storagemap: 'storage map',
  migrationplan: 'plan',
}

/**
 * Commits the spec of one object. A create sends If-Match "absent", so an
 * object of the same name is refused, never replaced.
 */
export async function putObject(kind: MigrationKind, name: string, spec: Record<string, unknown>, ifMatch?: string): Promise<void> {
  try {
    await call<unknown>(`${API_BASE}/v1/migration/${ROUTE_OF[kind]}/${encodeURIComponent(name)}`, {
      method: 'PUT',
      headers: ifMatch ? { 'Content-Type': 'application/json', 'If-Match': ifMatch } : { 'Content-Type': 'application/json' },
      body: JSON.stringify({ spec }),
    })
  } catch (e) {
    if (ifMatch === ABSENT && e instanceof MigrationError && e.status === 409 && e.code === 'conflict') {
      throw new MigrationError(409, 'conflict', `A ${WORD_OF[kind]} named ${name} already exists. Choose another name.`)
    }
    throw e
  }
}

export interface Credential {
  epoch: number
  username: string
  password: string
}

/** Stores the login of a source at one epoch. Answers nothing; the secret is never read back. */
export async function putCredential(source: string, c: Credential): Promise<void> {
  await call<unknown>(`${API_BASE}/v1/migration/source-providers/${encodeURIComponent(source)}/credentials`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ epoch: c.epoch, username: c.username, password: c.password }),
  })
}

/** A machine of the source, as the machine picker reads it. */
export interface SourceMachine {
  id: string
  name: string
  poweredOn?: boolean
  guestFamily?: string
  diskBytes?: number
  nics?: number
}

/** The machines of a source whose name holds a text, at most `limit` of them (1..500). */
export async function searchMachines(source: string, name: string, limit = 50): Promise<SourceMachine[]> {
  const q = new URLSearchParams({ name, limit: String(Math.min(500, Math.max(1, limit))) })
  const r = await call<{ machines?: SourceMachine[] }>(
    `${API_BASE}/v1/migration/source-providers/${encodeURIComponent(source)}/machines?${q.toString()}`,
  )
  return (r?.machines ?? []).filter((m) => m && typeof m.id === 'string')
}

/** The condition of a type, if the status carries one. */
export function conditionOf(o: MigrationObject | undefined, type: string): Condition | undefined {
  return (o?.status?.conditions ?? []).find((c) => c.type === type)
}

/**
 * The Ready cell: ready, or not ready and the reason, or not observed yet when
 * the controller has not read the latest spec.
 */
export function readyText(o: MigrationObject): string {
  const c = conditionOf(o, 'Ready')
  const gen = o.metadata.generation
  const seen = o.status?.observedGeneration
  if (gen !== undefined && seen !== undefined && seen < gen) return 'not observed yet'
  if (!c) return '—'
  if (c.status === 'True') return 'ready'
  const state = c.status === 'False' ? 'not ready' : 'unknown'
  return c.reason ? `${state}: ${c.reason}` : state
}

const DNS_LABEL = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/

/** The problem of a name, or '' when the name may be used. */
export function nameProblem(name: string): string {
  if (!name) return 'Give the object a name.'
  if (name.length > 63) return 'The name is longer than 63 characters.'
  if (!DNS_LABEL.test(name)) return 'The name holds only lower-case letters, digits and hyphens, and begins and ends with a letter or a digit.'
  return ''
}

/** A digest-pinned image reference: ends in @sha256 and 64 hex digits. */
export function pinnedImage(ref: string): boolean {
  return /^[^\s@]+@sha256:[0-9a-f]{64}$/.test(ref)
}

/** The sentence of an error, for any thrown value. */
export function sentenceOf(e: unknown): string {
  if (e instanceof Error && e.message) return e.message
  return 'The request failed.'
}

/** A string field of a spec, or ''. */
export function str(v: unknown): string {
  return typeof v === 'string' ? v : ''
}

/** An object field of a spec, or {}. */
export function rec(v: unknown): Record<string, unknown> {
  return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : {}
}
