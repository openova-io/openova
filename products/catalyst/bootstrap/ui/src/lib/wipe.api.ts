/**
 * lib/wipe.api.ts — what the wipe, delete and decommission screens read from
 * catalyst-api about the deployment they destroy (CLD-124):
 *
 *   GET /api/v1/deployments/{id}   the cloud of the record (provider,
 *                                  installation: handler/deployments.go
 *                                  State) and, once its status is wiped,
 *                                  the report of the wipe (lastWipeReport)
 *
 * The credential inputs of a wipe are the credential fields of that cloud's
 * profile (lib/providers.api.ts); the body carries them in the credentials
 * map. The console never infers a cloud: a record that names none reads as
 * unknown, and the screens offer no wipe for it.
 */

import { useEffect, useState } from 'react'
import { API_BASE } from '@/shared/config/urls'
import { useProfile, type CloudProfile, type Loaded } from '@/lib/providers.api'

/** The report of a finished wipe: lastWipeReport of GET /api/v1/deployments/{id} (handler/wipe.go wipeResponse). */
export interface WipeReport {
  deploymentId: string
  sovereignFQDN: string
  provider?: string
  tofuDestroyed: boolean
  /** The resources the orphan purge removed, by the resource kind the cloud's adapter names. */
  providerPurge: Record<string, string[] | null> | null
  /** The Object Storage buckets the wipe emptied and deleted. */
  s3Buckets?: string[] | null
  pdmReleased: boolean
  localCleaned: boolean
  errors?: string[] | null
  wipedAt: string
}

/** The cloud a deployment record names. */
export interface DeploymentCloud {
  provider: string
  installation: string
}

/** The interval between two reads of the deployment while its wipe runs. */
export const WIPE_POLL_MS = 3000

/**
 * The sentence of a wipe or a delete that was refused, whole: the server puts
 * the one step that is left at its beginning and the reasons after it. A wipe
 * answers with message, a record-only delete with note; anything else is shown
 * as it came, and only such a text is cut.
 */
export function refusalText(status: number, text: string): string {
  try {
    const { note, message } = JSON.parse(text) as { note?: unknown; message?: unknown }
    if (typeof note === 'string' && note) return `${status < 500 ? 'Nothing was removed' : 'The removal is not complete'} (HTTP ${status}): ${note}`
    if (typeof message === 'string' && message) return `HTTP ${status}: ${message}`
  } catch {
    // Not JSON: a plain-text refusal.
  }
  return `HTTP ${status}: ${text.slice(0, 2000)}`
}

/** Whether the answer names the closing of the record as the step that is left (providergroup.CloseByHand). */
export function namesClosing(deploymentId: string, text: string): boolean {
  return text.includes(`DELETE /api/v1/deployments/${deploymentId} `)
}

/**
 * Closes the record alone: DELETE /api/v1/deployments/{id}, confirmed with the
 * installation's domain. Nothing is removed at the cloud, and text says what
 * the server did or why it did not.
 */
export async function closeRecord(deploymentId: string, confirmed: string): Promise<{ closed: boolean; text: string }> {
  const res = await fetch(`${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}`, {
    method: 'DELETE',
    headers: { Accept: 'application/json', 'X-Confirm-Sovereign-FQDN': confirmed.trim() },
    credentials: 'include',
  })
  const text = await res.text()
  if (!res.ok) return { closed: false, text: refusalText(res.status, text) }
  const { note } = JSON.parse(text) as { note?: string }
  return { closed: true, text: note ? `The record is closed: ${note}` : 'The record is closed.' }
}

/** GET /api/v1/deployments/{id}; an answer that is not 200 is thrown. */
async function readDeployment(deploymentId: string): Promise<Record<string, unknown>> {
  const res = await fetch(`${API_BASE}/v1/deployments/${encodeURIComponent(deploymentId)}`, {
    credentials: 'include',
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) throw new Error(`GET /v1/deployments/${deploymentId}: HTTP ${res.status}`)
  return (await res.json()) as Record<string, unknown>
}

/** The cloud of a deployment state, or null when it names none. */
export function cloudOf(state: Record<string, unknown>): DeploymentCloud | null {
  const { provider, installation } = state
  if (typeof provider !== 'string' || provider === '') return null
  return { provider, installation: typeof installation === 'string' ? installation : '' }
}

/** The cloud of the deployment, read while active; null while not active. */
export function useDeploymentCloud(deploymentId: string, active: boolean): Loaded<DeploymentCloud | null> | null {
  const key = active ? deploymentId : null
  const [loaded, setLoaded] = useState<{ key: string; value: Loaded<DeploymentCloud | null> } | null>(null)
  useEffect(() => {
    if (key === null) return
    let live = true
    readDeployment(key).then(
      (state) => { if (live) setLoaded({ key, value: { state: 'ready', value: cloudOf(state) } }) },
      (error: unknown) => {
        if (live) setLoaded({ key, value: { state: 'error', error: error instanceof Error ? error : new Error(String(error)) } })
      },
    )
    return () => { live = false }
  }, [key])
  if (key === null) return null
  return loaded?.key === key ? loaded.value : { state: 'loading' }
}

/** The cloud of the deployment and the profile of that cloud, read while active. */
export function useWipeProfile(deploymentId: string, active: boolean) {
  const cloud = useDeploymentCloud(deploymentId, active)
  const target = cloud?.state === 'ready' ? cloud.value : null
  const profile = useProfile(target?.provider ?? null, target?.installation ?? '')
  return { cloud, profile }
}

/**
 * Whether the credential inputs let a wipe start: a cloud wiped with the
 * operator's credentials needs none, one that takes either needs none typed
 * (catalyst-api fills a key from the record, the variables file or the
 * operator), and one that takes the user's needs every required field.
 */
export function credentialsReady(profile: Loaded<CloudProfile> | null, values: Record<string, string>): boolean {
  if (profile?.state !== 'ready') return false
  const { source, fields } = profile.value.credentials
  return source !== 'user' || fields.every((f) => !f.required || (values[f.key] ?? '').trim() !== '')
}

/**
 * Reads the deployment until its status is wiped and returns its
 * lastWipeReport (the wipe answers 202 and runs on, #5193). Returns null
 * once live() is false; an unreadable answer is thrown, and so is the error of
 * a wipe that ended failed: its record stays and the wipe can be asked again.
 */
export async function awaitWipeReport(deploymentId: string, live: () => boolean): Promise<WipeReport | null> {
  for (;;) {
    const state = await readDeployment(deploymentId)
    if (state.status === 'wiped' && state.lastWipeReport) return state.lastWipeReport as WipeReport
    if (state.status === 'failed') throw new Error(typeof state.error === 'string' && state.error !== '' ? state.error : 'the wipe failed')
    if (!live()) return null
    await new Promise((resolve) => setTimeout(resolve, WIPE_POLL_MS))
    if (!live()) return null
  }
}

/** One line per resource kind of the purge, by kind name: "<kind>: <n> removed — <names>"; then the buckets. */
export function purgeLines(report: WipeReport): string[] {
  const purge = report.providerPurge ?? {}
  const line = (kind: string, names: string[]) =>
    `${kind}: ${names.length} removed${names.length > 0 ? ` — ${names.join(', ')}` : ''}`
  const lines = Object.keys(purge).sort().map((kind) => line(kind, purge[kind] ?? []))
  if (report.s3Buckets && report.s3Buckets.length > 0) lines.push(line('Object Storage buckets', report.s3Buckets))
  return lines
}
