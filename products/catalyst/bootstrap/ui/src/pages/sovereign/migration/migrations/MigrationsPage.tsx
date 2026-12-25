/**
 * MigrationsPage.tsx — the Migrations tab of /migration: every migration
 * started from a plan, live, with its phase and how many of its machines have
 * landed. A migration's name opens its page, where its actions are.
 */
import { useNavigate } from '@tanstack/react-router'
import { sentenceOf, useMigrationList } from '../sources/migration.api'
import { buttonClass, cellClass, headClass, rowClass } from '../sources/fields'
import { migrationCells } from './model'

const COLUMNS = ['Migration', 'Plan', 'Phase', 'Machines', 'Cutover', 'Started']

export function MigrationsPage({ sovereignId }: { sovereignId: string }) {
  const navigate = useNavigate()
  const q = useMigrationList(sovereignId, 'migration')

  if (q.isLoading) return <p data-testid="migration-migrations-loading" className="text-sm text-[var(--color-text-dim)]">Reading the migrations…</p>
  if (q.isError)
    return (
      <div data-testid="migration-migrations-error" role="alert" className="text-sm">
        <p>The list could not be read: {sentenceOf(q.error)}</p>
        <button type="button" className={buttonClass} onClick={() => void q.refetch()}>
          Read again
        </button>
      </div>
    )
  const items = q.data ?? []
  if (!items.length)
    return (
      <p data-testid="migration-migrations-empty" className="text-sm text-[var(--color-text-dim)]">
        No migration has been started. A migration is started from a plan.
      </p>
    )
  return (
    <table data-testid="migration-migrations-table" className="w-full text-left text-sm">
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
        {items.map((o) => (
          <tr key={o.metadata.name} data-testid="migration-migration-row" className={rowClass}>
            <td className={cellClass}>
              <button
                type="button"
                data-testid={`migration-open-${o.metadata.name}`}
                className="text-[var(--color-accent)] underline"
                onClick={() => void navigate({ to: '/migration/migrations/$name', params: { name: o.metadata.name } })}
              >
                {o.metadata.name}
              </button>
            </td>
            {migrationCells(o).map((c, i) => (
              <td key={COLUMNS[i + 1]} className={cellClass}>
                {c}
              </td>
            ))}
          </tr>
        ))}
      </tbody>
    </table>
  )
}
