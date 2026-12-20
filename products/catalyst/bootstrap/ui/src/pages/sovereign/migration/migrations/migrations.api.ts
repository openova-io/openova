/**
 * migrations.api.ts — the four actions of the Migrations tab on a running
 * migration. Each is a change committed into Git (202); the controller of the
 * migration acts on it.
 *
 *   POST /api/v1/migration/migrations/{name}/cutover   {"at": an RFC 3339 time, or null to remove it}
 *   POST /api/v1/migration/migrations/{name}/accept    no body
 *   POST /api/v1/migration/migrations/{name}/rollback  {"reason": 1 to 200 characters}
 *   POST /api/v1/migration/migrations/{name}/cancel    {"vms": [machine ids]}
 *
 * A refusal names the machines it is about (vms); the sentence names them as
 * the page does.
 */
import { API_BASE } from '@/shared/config/urls'
import { authedFetch } from '@/shared/lib/authedFetch'
import { MigrationError, refusalSentence } from '../sources/migration.api'
import type { Action } from './model'

/** A refused action, with the machines the refusal names. */
export class ActionError extends MigrationError {
  readonly vms: string[]
  constructor(status: number, code: string, sentence: string, vms: string[]) {
    super(status, code, sentence)
    this.name = 'ActionError'
    this.vms = vms
  }
}

function idsOf(v: unknown): string[] {
  return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : []
}

/** The sentence of a refused action, from the codes of the action routes. */
export function actionSentence(action: Action, status: number, b: Record<string, unknown>, nameOf: (id: string) => string = (id) => id): string {
  const code = typeof b.error === 'string' ? b.error : ''
  const named = idsOf(b.vms).map(nameOf).join(', ')
  if (status === 401 || status === 403) return refusalSentence(status, b)
  switch (code) {
    case 'migration-not-found':
      return 'This migration is no longer in Git.'
    case 'invalid-cutover':
      return 'The cutover time is not a time the route takes.'
    case 'already-cutting-over':
      return action === 'cancel'
        ? `The cutover of ${named || 'a chosen machine'} has begun; a machine whose cutover has begun cannot be canceled.`
        : `The cutover of ${named || 'a machine'} has begun; the cutover time cannot change.`
    case 'rehearsal':
      return 'A rehearsal is never accepted. Start a migration that is not a rehearsal.'
    case 'rollback-requested':
      return 'A rollback is requested; the migration can no longer be accepted.'
    case 'not-landed':
      return named
        ? `A migration is accepted when every machine has landed or was canceled, and one has landed. Not landed yet: ${named}.`
        : 'A migration is accepted when every machine has landed or was canceled, and one has landed.'
    case 'invalid-reason':
      return 'Say why, in 1 to 200 characters.'
    case 'already-accepted':
      return 'The migration is accepted; it can no longer be rolled back.'
    case 'invalid-vms':
      return 'Choose at least one machine.'
    case 'vm-not-in-migration':
      return `The migration holds no machine ${named || 'of that name'}.`
    default:
      return refusalSentence(status, b)
  }
}

/** The body each action sends. */
export type ActionBody = { at: string | null } | { reason: string } | { vms: string[] } | undefined

/** Commits one action on migration name; refused, it throws an ActionError with the sentence. */
export async function postAction(name: string, action: Action, body: ActionBody, nameOf?: (id: string) => string): Promise<void> {
  const res = await authedFetch(`${API_BASE}/v1/migration/migrations/${encodeURIComponent(name)}/${action}`, {
    method: 'POST',
    ...(body === undefined ? {} : { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }),
  })
  if (res.ok) return
  const text = await res.text()
  let parsed: unknown = undefined
  try {
    parsed = text ? JSON.parse(text) : undefined
  } catch {
    parsed = undefined
  }
  const b = parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? (parsed as Record<string, unknown>) : {}
  const code = typeof b.error === 'string' ? b.error : `http-${res.status}`
  throw new ActionError(res.status, code, actionSentence(action, res.status, b, nameOf), idsOf(b.vms))
}
