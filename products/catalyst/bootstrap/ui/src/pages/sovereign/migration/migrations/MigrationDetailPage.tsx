/**
 * MigrationDetailPage.tsx — one migration: its plan, phase and cutover time,
 * one row per machine (phase, copy cycles, the newest cycle, the bytes copied,
 * the downtime, migrated only once landed), and its four actions — Schedule
 * cutover, Accept, Roll back and Cancel machines — each behind a dialog that
 * states its consequence.
 */
import { useState } from 'react'
import { useNavigate } from '@tanstack/react-router'
import { meSentence, useMe } from '@/pages/sovereign/posture/decisions'
import { rec, sentenceOf, str, useMigrationList, useRefreshMigration } from '../sources/migration.api'
import { buttonClass, cellClass, headClass, primaryClass, rowClass } from '../sources/fields'
import { NOT_AN_ADMIN, READING_RIGHTS } from '../sources/SourcesPage'
import { ActionDialog } from './ActionDialog'
import { blockedOf, machineRows, migrationPhaseText, phaseText, timeText, type Action } from './model'

const ACTIONS: { id: Action; label: string }[] = [
  { id: 'cutover', label: 'Schedule cutover' },
  { id: 'accept', label: 'Accept' },
  { id: 'rollback', label: 'Roll back' },
  { id: 'cancel', label: 'Cancel machines' },
]

const DONE: Record<Action, string> = {
  cutover: 'The cutover time is committed; the migration follows it.',
  accept: 'The acceptance is committed; the migration ends once the controller takes it.',
  rollback: 'The rollback is committed; the machines go back to the source.',
  cancel: 'The cancel is committed; the chosen machines stop being copied.',
}

const COLUMNS = ['Machine', 'Phase', 'Cycles', 'Newest cycle', 'Copied', 'Downtime', 'Migrated', 'Problem']

export function MigrationDetailPage({ sovereignId, name }: { sovereignId: string; name: string }) {
  const navigate = useNavigate()
  const q = useMigrationList(sovereignId, 'migration')
  const refresh = useRefreshMigration()
  const me = useMe()
  const [open, setOpen] = useState<Action | null>(null)
  const [done, setDone] = useState<Action | null>(null)
  const back = (
    <button type="button" data-testid="migration-migration-back" className={buttonClass} onClick={() => void navigate({ to: '/migration/migrations' })}>
      All migrations
    </button>
  )

  if (q.isLoading) return <p data-testid="migration-migration-loading" className="text-sm text-[var(--color-text-dim)]">Reading the migration…</p>
  if (q.isError)
    return (
      <div data-testid="migration-migration-error" role="alert" className="text-sm">
        <p>The migration could not be read: {sentenceOf(q.error)}</p>
        <button type="button" className={buttonClass} onClick={() => void q.refetch()}>
          Read again
        </button>
      </div>
    )
  const o = q.data?.find((m) => m.metadata.name === name)
  if (!o)
    return (
      <div className="text-sm">
        <p data-testid="migration-migration-missing" className="mb-2">
          No migration is named {name}.
        </p>
        {back}
      </div>
    )

  const may = me.data?.approver === true
  const why = me.isError ? meSentence(me.error) : may ? '' : me.isLoading ? READING_RIGHTS : NOT_AN_ADMIN
  const spec = o.spec ?? {}
  const rollback = rec(spec.rollback)
  const rows = machineRows(o)
  const blocked = blockedOf(o)
  const cutover = str(spec.cutover)

  return (
    <section data-testid="migration-migration-detail">
      <div className="mb-3 flex items-center justify-between">
        <h2 className="text-base font-semibold">{name}</h2>
        {back}
      </div>
      <dl className="mb-4 grid grid-cols-[10rem_1fr] gap-x-3 gap-y-1 text-sm">
        <dt className="text-[var(--color-text-dim)]">Plan</dt>
        <dd>{str(spec.plan) || '—'}</dd>
        <dt className="text-[var(--color-text-dim)]">Phase</dt>
        <dd data-testid="migration-migration-phase">{migrationPhaseText(o)}</dd>
        <dt className="text-[var(--color-text-dim)]">Cutover</dt>
        <dd data-testid="migration-migration-cutover">{cutover ? timeText(cutover) : 'not set: the machines keep syncing'}</dd>
        <dt className="text-[var(--color-text-dim)]">Started</dt>
        <dd>{timeText(str(o.status?.startedAt))}</dd>
        {spec.accept === true ? (
          <>
            <dt className="text-[var(--color-text-dim)]">Accepted</dt>
            <dd data-testid="migration-migration-accepted">{str(o.status?.acceptedBy) ? `by ${str(o.status?.acceptedBy)}` : 'requested'}</dd>
          </>
        ) : null}
        {rollback.requested === true ? (
          <>
            <dt className="text-[var(--color-text-dim)]">Roll back</dt>
            <dd data-testid="migration-migration-rollback">requested: {str(rollback.reason) || 'no reason given'}</dd>
          </>
        ) : null}
      </dl>
      <div className="mb-3 flex flex-wrap gap-2">
        {ACTIONS.map((a) => {
          const reason = why || blocked[a.id]
          return (
            <button
              key={a.id}
              type="button"
              data-testid={`migration-action-${a.id}`}
              className={a.id === 'cutover' ? primaryClass : buttonClass}
              disabled={reason !== ''}
              title={reason || undefined}
              onClick={() => {
                setDone(null)
                setOpen(a.id)
              }}
            >
              {a.label}
            </button>
          )
        })}
      </div>
      {why ? (
        <p data-testid="migration-migration-why" className="mb-3 text-xs text-[var(--color-text-dim)]">
          {why}
        </p>
      ) : null}
      {done ? (
        <p data-testid="migration-action-done" role="status" className="mb-3 text-xs">
          {DONE[done]}
        </p>
      ) : null}
      {rows.length ? (
        <table data-testid="migration-machines-table" className="w-full text-left text-sm">
          <thead className={headClass}>
            <tr>
              {COLUMNS.map((c) => (
                <th key={c} className={cellClass}>
                  {c}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.id} data-testid="migration-machine-row" data-phase={r.phase} className={rowClass}>
                <td className={cellClass} title={r.id}>
                  {r.name}
                </td>
                <td className={cellClass}>{r.cancelRequested ? `${phaseText(r.phase)} (cancel requested)` : phaseText(r.phase)}</td>
                <td className={cellClass}>{String(r.cycles)}</td>
                <td className={cellClass}>{timeText(r.lastSyncAt)}</td>
                <td className={cellClass}>{r.copied}</td>
                <td className={cellClass}>{r.downtime}</td>
                <td className={cellClass}>{r.migrated ? 'yes' : 'not yet'}</td>
                <td className={cellClass}>{r.problem || '—'}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : (
        <p data-testid="migration-machines-empty" className="text-sm text-[var(--color-text-dim)]">
          No machine of the migration is reported yet: without a list it takes every machine of its plan.
        </p>
      )}
      {open ? (
        <ActionDialog
          key={open}
          action={open}
          name={name}
          cutover={cutover}
          rows={rows}
          onClose={() => setOpen(null)}
          onDone={(a) => {
            refresh()
            setOpen(null)
            setDone(a)
          }}
        />
      ) : null}
    </section>
  )
}
