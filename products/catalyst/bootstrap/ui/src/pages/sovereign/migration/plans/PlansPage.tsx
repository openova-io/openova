/**
 * PlansPage.tsx — the migration plans: each one's source, type, machine count,
 * where the machines land, its Ready state and the concerns the inspection
 * found. A name opens the plan; New plan opens a dialog, the page holds no form.
 */
import { useState } from 'react'
import { useNavigate } from '@tanstack/react-router'
import { meSentence, useMe } from '@/pages/sovereign/posture/decisions'
import { conditionOf, sentenceOf, useMigrationList, useRefreshMigration } from '../sources/migration.api'
import { NOT_AN_ADMIN, READING_RIGHTS } from '../sources/SourcesPage'
import { buttonClass, cellClass, headClass, primaryClass, rowClass } from '../sources/fields'
import { PlanDialog } from './PlanDialog'
import { planCells } from './model'

const HEADS = ['Name', 'Source', 'Type', 'Machines', 'Lands in', 'Ready', 'Concerns']

export function PlansPage({ sovereignId }: { sovereignId: string }) {
  const navigate = useNavigate()
  const q = useMigrationList(sovereignId, 'migrationplan')
  const sources = useMigrationList(sovereignId, 'sourceprovider')
  const networkMaps = useMigrationList(sovereignId, 'networkmap')
  const storageMaps = useMigrationList(sovereignId, 'storagemap')
  const me = useMe()
  const refresh = useRefreshMigration()
  const [creating, setCreating] = useState(false)
  const may = me.data?.approver === true
  const why = me.isError ? meSentence(me.error) : may ? undefined : me.isLoading ? READING_RIGHTS : NOT_AN_ADMIN

  let body
  if (q.isLoading) body = <p data-testid="migration-plans-loading" className="text-sm text-[var(--color-text-dim)]">Reading the plans…</p>
  else if (q.isError)
    body = (
      <div data-testid="migration-plans-error" role="alert" className="text-sm">
        <p>The list could not be read: {sentenceOf(q.error)}</p>
        <button type="button" className={buttonClass} onClick={() => void q.refetch()}>
          Read again
        </button>
      </div>
    )
  else if (!q.data?.length)
    body = (
      <p data-testid="migration-plans-empty" className="text-sm text-[var(--color-text-dim)]">
        No plan is defined. A plan names the machines of one source and where they land.
      </p>
    )
  else
    body = (
      <table data-testid="migration-plans-table" className="table w-full border-collapse text-sm">
        <thead className={headClass}>
          <tr>
            {HEADS.map((h) => (
              <th key={h} className="px-2 py-1 text-left">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {q.data.map((o) => {
            const name = o.metadata.name
            return (
              <tr key={name} data-testid="migration-plan-row" className={rowClass}>
                <td className={cellClass}>
                  <button
                    type="button"
                    data-testid={`migration-plan-open-${name}`}
                    className="text-[var(--color-accent)] underline"
                    onClick={() => void navigate({ to: '/migration/plans/$name', params: { name } })}
                  >
                    {name}
                  </button>
                </td>
                {planCells(o).map((c, i) => (
                  <td key={HEADS[i + 1]} className={cellClass} title={i === 4 ? conditionOf(o, 'Ready')?.message : undefined}>
                    {c}
                  </td>
                ))}
              </tr>
            )
          })}
        </tbody>
      </table>
    )

  const readFailed = [sources, networkMaps, storageMaps].find((x) => x.isError)
  return (
    <section>
      <div className="mb-3 flex items-center justify-between">
        <p className="text-sm text-[var(--color-text-dim)]">The plans of the machines to move, and what the inspection of each machine found.</p>
        <button type="button" data-testid="migration-new-plan" className={primaryClass} disabled={!may} title={why} onClick={() => setCreating(true)}>
          New plan
        </button>
      </div>
      {readFailed ? (
        <p data-testid="migration-plans-refs-error" role="alert" className="mb-2 text-xs text-[var(--color-danger,#b91c1c)]">
          The sources or maps could not be read: {sentenceOf(readFailed.error)}
        </p>
      ) : null}
      {body}
      <PlanDialog
        open={creating}
        onClose={() => setCreating(false)}
        onSaved={() => {
          setCreating(false)
          refresh()
        }}
        sources={sources.data ?? []}
        networkMaps={networkMaps.data ?? []}
        storageMaps={storageMaps.data ?? []}
      />
    </section>
  )
}
