/**
 * model.ts — what the Migrations tab shows of a Migration object: its phase in
 * words, how many of its machines have landed, one row per machine (its phase,
 * the count of copy cycles, the time of the newest cycle, the bytes copied and
 * the downtime), and which of the four actions it still takes.
 *
 * A machine is called migrated only once it has landed (phase Landed or
 * Accepted); every phase before that says how far the copy is.
 */
import { rec, str, type MigrationObject } from '../sources/migration.api'
import { bytesText } from '../plans/model'

const PHASE_WORD: Record<string, string> = {
  Pending: 'pending',
  Running: 'running',
  InitialCopy: 'initial copy',
  Syncing: 'syncing',
  AwaitingCutover: 'awaiting cutover',
  CuttingOver: 'cutting over',
  Fencing: 'fencing',
  FinalSync: 'final sync',
  Converting: 'converting',
  Landing: 'landing',
  Validating: 'validating',
  Landed: 'landed',
  Accepted: 'accepted',
  RollingBack: 'rolling back',
  RolledBack: 'rolled back',
  Failed: 'failed',
  Canceled: 'canceled',
}

/** The phase in words; a phase the page does not know is shown as it is. */
export function phaseText(phase: string): string {
  if (!phase) return 'not started'
  return PHASE_WORD[phase] ?? phase
}

/** A machine is migrated only once it has landed, never before. */
export function migrated(phase: string): boolean {
  return phase === 'Landed' || phase === 'Accepted'
}

/** The phases of a machine from the start of its cutover on: it is stopped on the source. */
const BEGUN = new Set(['Fencing', 'FinalSync', 'Converting', 'Landing', 'Validating', 'Landed', 'Accepted', 'RollingBack', 'RolledBack'])

/** Whether the cutover of a machine has begun. */
export function cutoverBegun(phase: string): boolean {
  return BEGUN.has(phase)
}

/** The phases of a migration that take no more action. */
const CLOSED = new Set(['Accepted', 'RolledBack', 'Canceled'])

/** A time as the page shows it, in UTC to the minute; '—' when there is none. */
export function timeText(iso: string): string {
  if (!iso) return '—'
  const t = Date.parse(iso)
  if (!Number.isFinite(t)) return iso
  return `${new Date(t).toISOString().slice(0, 16).replace('T', ' ')} UTC`
}

/** A length of time in seconds, in words. */
export function durationText(seconds: number): string {
  const s = Math.max(0, Math.round(seconds))
  if (s < 60) return `${s} s`
  if (s < 3600) return `${Math.floor(s / 60)} min ${s % 60} s`
  return `${Math.floor(s / 3600)} h ${Math.floor((s % 3600) / 60)} min`
}

export interface MachineRow {
  id: string
  name: string
  phase: string
  /** The copy cycles that succeeded so far. */
  cycles: number
  /** The time of the newest copy cycle. */
  lastSyncAt: string
  copied: string
  downtime: string
  migrated: boolean
  /** The cancel of the machine is in Git and the machine is not canceled yet. */
  cancelRequested: boolean
  problem: string
}

function num(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined
}

function idsOf(v: unknown): string[] {
  return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string' && x !== '') : []
}

function copiedOf(disks: unknown): string {
  if (!Array.isArray(disks) || !disks.length) return '—'
  let copied = 0
  let capacity = 0
  for (const d of disks) {
    const r = rec(d)
    copied += num(r.copiedBytes) ?? 0
    capacity += num(r.capacityBytes) ?? 0
  }
  return `${bytesText(copied)} of ${bytesText(capacity)}`
}

function downtimeOf(v: unknown): string {
  const d = rec(v)
  const seconds = num(d.seconds)
  if (seconds !== undefined) return durationText(seconds)
  const started = str(d.startedAt)
  if (started && !str(d.endedAt)) return `down since ${timeText(started)}`
  return '—'
}

/**
 * One row per machine: the machines of the spec in their order, each with what
 * the status says of it, then any machine only the status names.
 */
export function machineRows(o: MigrationObject): MachineRow[] {
  const spec = o.spec ?? {}
  const cancel = new Set(idsOf(spec.cancel))
  const raw: unknown = o.status?.vms
  const status = Array.isArray(raw) ? raw.map((v: unknown) => rec(v)) : []
  const byId = new Map(status.map((v) => [str(v.id), v]))
  const ids = idsOf(spec.vms)
  for (const v of status) if (str(v.id) && !ids.includes(str(v.id))) ids.push(str(v.id))
  return ids.map((id) => {
    const v = byId.get(id) ?? {}
    const phase = str(v.phase)
    const err = rec(v.error)
    return {
      id,
      name: str(v.name) || id,
      phase,
      cycles: num(v.syncCount) ?? 0,
      lastSyncAt: str(v.lastSyncAt),
      copied: copiedOf(v.disks),
      downtime: downtimeOf(v.downtime),
      migrated: migrated(phase),
      cancelRequested: cancel.has(id) && phase !== 'Canceled',
      problem: str(err.message) || str(err.reason),
    }
  })
}

/** The phase of a migration in words, a rehearsal said so. */
export function migrationPhaseText(o: MigrationObject): string {
  const word = phaseText(str(o.status?.phase))
  return o.spec?.rehearsal === true ? `${word} (rehearsal)` : word
}

/** How many machines have landed, out of all. */
export function landedText(rows: MachineRow[]): string {
  return `${rows.filter((r) => r.migrated).length} of ${rows.length} landed`
}

/** The cells of one migration after its name, in the order of the columns. */
export function migrationCells(o: MigrationObject): string[] {
  const spec = o.spec ?? {}
  const cutover = str(spec.cutover)
  return [
    str(spec.plan) || '—',
    migrationPhaseText(o),
    landedText(machineRows(o)),
    cutover ? timeText(cutover) : 'not set',
    timeText(str(o.status?.startedAt)),
  ]
}

export type Action = 'cutover' | 'accept' | 'rollback' | 'cancel'

/** The one sentence each action's dialog states before it is confirmed. */
export const CONSEQUENCE: Record<Action, string> = {
  cutover:
    'At the cutover time each machine is stopped on the source, copied a last time and started on the Sovereign; it is down from the stop until it starts.',
  accept: 'Accepting ends the migration: the machines stay on the Sovereign and can no longer be rolled back.',
  rollback: 'Data written on the target since cutover will be lost.',
  cancel: 'The chosen machines stay on the source and are copied no further.',
}

/** The sentence of removing the cutover time. */
export const NO_CUTOVER = 'Without a cutover time the machines keep syncing and none is stopped.'

/** The machines the cancel still offers: neither canceled, nor asked to be, nor begun their cutover. */
export function cancelable(rows: MachineRow[]): MachineRow[] {
  return rows.filter((r) => r.phase !== 'Canceled' && !r.cancelRequested && !cutoverBegun(r.phase))
}

/** Why a rehearsal takes no cutover time: the definition of the Migration ignores it there. */
export const REHEARSAL_NO_CUTOVER = 'A rehearsal ignores the cutover time: it lands copies and never stops a machine on the source.'

/** Why the cancel is not offered while the migration reports no machine (a failed one may never report one). */
export const NO_MACHINE_YET = 'The migration reports no machine, so none can be chosen to cancel.'

/**
 * Why each action is not offered now ('' when it is). The routes decide on
 * their own; this only keeps a person from asking what they refuse.
 */
export function blockedOf(o: MigrationObject): Record<Action, string> {
  const spec = o.spec ?? {}
  const phase = str(o.status?.phase)
  const rows = machineRows(o)
  if (CLOSED.has(phase)) {
    const closed = `The migration is ${phaseText(phase)}; it takes no more action.`
    return { cutover: closed, accept: closed, rollback: closed, cancel: closed }
  }
  const rollbackRequested = rec(spec.rollback).requested === true
  const accepted = spec.accept === true
  const landed = rows.some((r) => r.migrated)
  const waiting = rows.some((r) => !r.migrated && r.phase !== 'Canceled')
  const begun = rows.filter((r) => cutoverBegun(r.phase))
  return {
    cutover:
      spec.rehearsal === true
        ? REHEARSAL_NO_CUTOVER
        : begun.length
          ? `The cutover of ${begun.map((r) => r.name).join(', ')} has begun; the time cannot change.`
          : '',
    accept:
      spec.rehearsal === true
        ? 'A rehearsal is never accepted.'
        : rollbackRequested
          ? 'A rollback is requested; the migration can no longer be accepted.'
          : accepted
            ? 'The migration is already accepted.'
            : !landed || waiting
              ? 'A migration is accepted when every machine has landed or was canceled, and one has landed.'
              : '',
    rollback: accepted
      ? 'The migration is accepted; it can no longer be rolled back.'
      : rollbackRequested
        ? 'A rollback is already requested.'
        : '',
    cancel: !rows.length
      ? NO_MACHINE_YET
      : cancelable(rows).length
        ? ''
        : 'No machine can be canceled: each is canceled or its cutover has begun.',
  }
}

/** The value of a time input (minutes, read as UTC) for an RFC 3339 time; '' for none. */
export function inputOf(iso: string): string {
  const t = Date.parse(iso)
  return iso && Number.isFinite(t) ? new Date(t).toISOString().slice(0, 16) : ''
}

/** The RFC 3339 time of a time input read as UTC; '' when the input holds no time. */
export function cutoverAt(input: string): string {
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(input)) return ''
  const at = `${input}:00Z`
  return Number.isFinite(Date.parse(at)) ? at : ''
}

/** The note on a cutover time that has passed: the route takes it and the cutover starts at once. */
export function pastNote(at: string, now: number): string {
  const t = Date.parse(at)
  return at && Number.isFinite(t) && t <= now ? 'This time has passed: the cutover starts as soon as the change is committed.' : ''
}

/** Why a rollback reason is refused; '' when it is taken. */
export function reasonProblem(reason: string): string {
  const n = [...reason.trim()].length
  return n >= 1 && n <= 200 ? '' : 'Say why, in 1 to 200 characters.'
}
