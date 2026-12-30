/**
 * workerPools.api.ts — the client of the added node pools (SOV-710). A pool
 * is one file in the primary region's folder of the Sovereign's Git; its
 * count is the only thing that changes after it is added, and a change is a
 * commit to that file through catalyst-api:
 *
 *   GET    /api/v1/sovereign/pools                   the pools the files hold, the pack's limits, the primary region
 *   PUT    /api/v1/sovereign/pools/{region}/{name}   {flavor, zone, replicas} to add; {replicas} to change the count
 *   DELETE /api/v1/sovereign/pools/{region}/{name}   removes the file; refused while the count is not 0
 *
 * The composition adds or removes the machines on its next reconcile. A
 * refusal shows the route's own sentence for the refusals of a caller's
 * mistake; every other answer a fixed sentence (refusalSentence).
 */

import { useQuery, useQueryClient } from '@tanstack/react-query'
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'

/** One pool file of a region folder; error is set when the file is not a pool the route reads. */
export interface WorkerPool {
  region: string
  name: string
  path: string
  flavor?: string
  zone: string
  replicas: number
  error?: string
}

/** The answer of the list: the pools and what a new pool may be on this Sovereign's provider pack. */
export interface WorkerPools {
  pack: string
  primary: string
  regions: string[]
  pools: WorkerPool[]
  /** Empty when the pack has no pool template: no pool is added on it. */
  flavorRule: string
  maxReplicas: number
  /** The flavors of a pack that names them; empty when the pack takes any flavor of the cloud. */
  flavors: string[]
}

/** The answer of a change: the commit that holds it and the file it wrote. */
export interface PoolCommit {
  commit: string
  paths: string[]
}

export class PoolsError extends Error {
  readonly status: number
  readonly code: string
  constructor(status: number, code: string, message: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

const NOT_ALLOWED = 'You are not allowed to change the pools of this Sovereign.'

/**
 * The refusals of the caller's own request or of the state of the pools,
 * whose detail the route words for the person who sent it.
 */
const OWN_MISTAKES: Record<number, readonly string[]> = {
  400: ['bad-name', 'reserved-name', 'bad-body', 'bad-replicas', 'bad-flavor', 'bad-zone', 'unknown-region', 'secondary-region'],
  404: ['no-pool'],
  409: ['no-pool-template', 'primary-unknown', 'name-taken', 'fixed-at-creation', 'bad-document', 'pool-not-empty', 'head-moved'],
  503: ['git-not-configured'],
}

/** The sentence a refusal shows; a raw body is never shown. */
export function refusalSentence(status: number, code: string, detail: unknown): string {
  if (status === 401 || status === 403) return NOT_ALLOWED
  if ((OWN_MISTAKES[status] ?? []).includes(code) && typeof detail === 'string' && detail.trim() !== '') return detail.trim()
  return `The server answered ${status}.`
}

async function call<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await authedFetch(url, init)
  const raw = await res.text()
  let body: unknown = null
  try {
    body = raw ? JSON.parse(raw) : null
  } catch {
    body = null
  }
  const b = (body !== null && typeof body === 'object' && !Array.isArray(body) ? body : {}) as Record<string, unknown>
  if (!res.ok) {
    const code = typeof b.error === 'string' && b.error !== '' ? b.error : `http-${res.status}`
    throw new PoolsError(res.status, code, refusalSentence(res.status, code, b.detail))
  }
  return b as T
}

const str = (v: unknown): string => (typeof v === 'string' ? v : '')

/** The list as the route answered it, with every absent field at its empty value. */
export function readPools(b: Record<string, unknown>): WorkerPools {
  const pools = Array.isArray(b.pools) ? (b.pools as Array<Record<string, unknown>>) : []
  return {
    pack: str(b.pack),
    primary: str(b.primary),
    regions: Array.isArray(b.regions) ? b.regions.filter((r): r is string => typeof r === 'string') : [],
    flavorRule: str(b.flavorRule),
    maxReplicas: typeof b.maxReplicas === 'number' ? b.maxReplicas : 0,
    flavors: Array.isArray(b.flavors) ? b.flavors.filter((f): f is string => typeof f === 'string') : [],
    pools: pools
      .filter((p) => p !== null && typeof p === 'object')
      .map((p) => ({
        region: str(p.region),
        name: str(p.name),
        path: str(p.path),
        flavor: str(p.flavor),
        zone: str(p.zone),
        replicas: typeof p.replicas === 'number' ? p.replicas : 0,
        error: str(p.error),
      })),
  }
}

function poolURL(region: string, name: string): string {
  return `${API_BASE}/v1/sovereign/pools/${encodeURIComponent(region)}/${encodeURIComponent(name)}`
}

export async function listPools(): Promise<WorkerPools> {
  return readPools(await call<Record<string, unknown>>(`${API_BASE}/v1/sovereign/pools`))
}

/** Adds a pool: its flavor and zone are fixed from now on. An empty zone is the region's. */
export function addPool(region: string, name: string, flavor: string, zone: string, replicas: number): Promise<PoolCommit> {
  const body: Record<string, unknown> = { flavor, replicas }
  if (zone !== '') body.zone = zone
  return call<PoolCommit>(poolURL(region, name), {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
}

/** Changes the count of a pool, the only field that changes after it is added. */
export function setPoolCount(region: string, name: string, replicas: number): Promise<PoolCommit> {
  return call<PoolCommit>(poolURL(region, name), {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ replicas }),
  })
}

/** Removes a pool's file; the route refuses while the count of a primary-region pool is not 0. */
export function removePool(region: string, name: string): Promise<PoolCommit> {
  return call<PoolCommit>(poolURL(region, name), { method: 'DELETE' })
}

/** '' when a name is one a pool may take, else why not; the route checks the same and the names it reserves. */
export function poolNameProblem(name: string): string {
  if (name === '') return 'Give the pool a name.'
  if (!/^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$/.test(name)) {
    return 'A pool name starts with a letter and has at most 20 lower-case letters, digits and "-", the last not "-".'
  }
  return ''
}

/** '' when a count is a whole number the pack allows, else why not. */
export function countProblem(raw: string, max: number): string {
  if (!/^\d+$/.test(raw.trim()) || Number(raw) > max) return `The count is a whole number from 0 to ${max}.`
  return ''
}

const KEY = ['sovereign', 'worker-pools'] as const

export function useWorkerPools(enabled: boolean) {
  return useQuery({ queryKey: [...KEY], queryFn: listPools, enabled, retry: false })
}

/** Reads the list again after a write. */
export function useWorkerPoolsRefresh(): () => void {
  const qc = useQueryClient()
  return () => void qc.invalidateQueries({ queryKey: [...KEY] })
}

/** The sentence of a failed read or write. */
export function sentenceOf(e: unknown): string {
  if (e instanceof Error && e.message) return e.message
  return 'The request failed.'
}
