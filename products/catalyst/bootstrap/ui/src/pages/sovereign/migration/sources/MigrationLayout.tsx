/**
 * MigrationLayout.tsx — the route group /migration of bp-vm-migration: one tab
 * strip, one address a tab. The left menu has no fixed entry for it: the
 * Blueprint's consoleUI block offers one menu candidate, Migration.
 */
import { useNavigate } from '@tanstack/react-router'
import { useResolvedDeploymentId } from '@/shared/lib/useResolvedDeploymentId'
import { SourcesPage } from './SourcesPage'
import { PlansPage } from '../plans/PlansPage'
import { PlanDetailPage } from '../plans/PlanDetailPage'
import { MigrationsPage } from '../migrations/MigrationsPage'
import { MigrationDetailPage } from '../migrations/MigrationDetailPage'
import { buttonClass } from './fields'
import { MigrationError, NOT_INSTALLED, useMigrationList, type ListKind } from './migration.api'
import { MIGRATION_TABS, type MigrationTab } from './model'

/** The kind each tab lists; its page reads the same query, so the layout adds no request. */
const KIND_OF: Record<MigrationTab, ListKind> = { sources: 'sourceprovider', plans: 'migrationplan', migrations: 'migration' }

/** The page of a tab, or the one state every tab shares while bp-vm-migration is not installed. */
function TabBody({ sovereignId, tab, plan, migration }: { sovereignId: string; tab: MigrationTab; plan?: string; migration?: string }) {
  const q = useMigrationList(sovereignId, KIND_OF[tab])
  if (q.error instanceof MigrationError && q.error.code === NOT_INSTALLED) {
    return (
      <div data-testid="migration-not-installed" className="text-sm">
        <p className="font-semibold">Migration is not installed on this Sovereign.</p>
        <p className="text-[var(--color-text-dim)]">Install the Blueprint bp-vm-migration to move virtual machines from a source onto this Sovereign.</p>
        <button type="button" className={buttonClass} onClick={() => void q.refetch()}>
          Read again
        </button>
      </div>
    )
  }
  if (tab === 'sources') return <SourcesPage sovereignId={sovereignId} />
  if (tab === 'migrations') return migration ? <MigrationDetailPage sovereignId={sovereignId} name={migration} /> : <MigrationsPage sovereignId={sovereignId} />
  return plan ? <PlanDetailPage sovereignId={sovereignId} name={plan} /> : <PlansPage sovereignId={sovereignId} />
}

export function MigrationLayout({ tab, plan, migration }: { tab: MigrationTab; plan?: string; migration?: string }) {
  const navigate = useNavigate()
  const { deploymentId, isLoading } = useResolvedDeploymentId()

  let body
  if (isLoading) body = <p data-testid="migration-loading" className="text-sm text-[var(--color-text-dim)]">Reading the Sovereign…</p>
  else if (!deploymentId) body = <p data-testid="migration-no-sovereign" className="text-sm text-[var(--color-text-dim)]">No Sovereign is selected.</p>
  else body = <TabBody sovereignId={deploymentId} tab={tab} plan={plan} migration={migration} />

  return (
    <div className="p-4" data-testid="migration-page">
      <h1 className="text-lg font-semibold text-[var(--color-text-strong)]">Migration</h1>
      <p className="mb-3 text-sm text-[var(--color-text-dim)]">
        Virtual machines moved from a source onto the Sovereign: the sources they are read from, the plans that name them and the migrations that move them.
      </p>
      <nav role="tablist" className="mb-4 flex gap-2 border-b border-[var(--color-border)]">
        {MIGRATION_TABS.map((t) => {
          const sel = t.id === tab
          return (
            <button
              key={t.id}
              type="button"
              role="tab"
              aria-selected={sel}
              data-testid={`migration-tab-${t.id}`}
              className={`px-3 py-1.5 text-sm ${sel ? 'border-b-2 border-[var(--color-accent)] font-semibold' : 'text-[var(--color-text-dim)]'}`}
              onClick={() => void navigate({ to: t.path })}
            >
              {t.label}
            </button>
          )
        })}
      </nav>
      {body}
    </div>
  )
}
