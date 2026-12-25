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
import { MIGRATION_TABS, type MigrationTab } from './model'

export function MigrationLayout({ tab, plan, migration }: { tab: MigrationTab; plan?: string; migration?: string }) {
  const navigate = useNavigate()
  const { deploymentId, isLoading } = useResolvedDeploymentId()

  let body
  if (isLoading) body = <p data-testid="migration-loading" className="text-sm text-[var(--color-text-dim)]">Reading the Sovereign…</p>
  else if (!deploymentId) body = <p data-testid="migration-no-sovereign" className="text-sm text-[var(--color-text-dim)]">No Sovereign is selected.</p>
  else if (tab === 'sources') body = <SourcesPage sovereignId={deploymentId} />
  else if (tab === 'migrations') {
    body = migration ? <MigrationDetailPage sovereignId={deploymentId} name={migration} /> : <MigrationsPage sovereignId={deploymentId} />
  } else if (plan) body = <PlanDetailPage sovereignId={deploymentId} name={plan} />
  else body = <PlansPage sovereignId={deploymentId} />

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
