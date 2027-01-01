/**
 * MachineOpsLayout.tsx — the route group /machine-operations of the console
 * (INF-490): one tab strip over the objects of bp-machine-operations, each tab
 * at its own address.
 *
 *   /machine-operations                 Windows              when a patch may touch a machine
 *   /machine-operations/patch-policies  Patch policies       which machines are patched, in which window, ring by ring
 *   /machine-operations/scan-policies   Scan policies        which machines are scanned, with which profiles
 *   /machine-operations/baselines       Hardening baselines  the benchmark a scan judges a machine by
 *   /machine-operations/runs            Runs                 every patch and scan run and how it ended
 *   /machine-operations/sources         Sources              where the machines come from
 *   /machine-operations/workers         Workers              the machines the Sovereign did not create that work in its cluster
 *   /machine-operations/test-scopes     Test scopes          what an agent may test, the runs asked for, approve and kill
 *
 * A change is a commit into the folder of every region; each region applies it
 * on its next reconcile and shows its own copy and status.
 */

import { useNavigate } from '@tanstack/react-router'
import { useResolvedDeploymentId } from '@/shared/lib/useResolvedDeploymentId'
import { TABS, tabOf, type TabId } from './machineOps.api'
import { MachineOpsListPage } from './MachineOpsListPage'
import { TestScopesPage } from './TestScopesPage'

/** The tab of the test scopes (INF-520): its own page, not a list of TABS. */
const TEST_SCOPES = { id: 'test-scopes', label: 'Test scopes', path: '/machine-operations/test-scopes' } as const

export function MachineOpsLayout({ tab }: { tab: TabId | typeof TEST_SCOPES.id }) {
  const navigate = useNavigate()
  const { deploymentId, isLoading } = useResolvedDeploymentId()
  const id = deploymentId ?? ''

  let body
  if (id === '') {
    body = isLoading ? (
      <p data-testid="machine-ops-loading" className="text-sm text-[var(--color-text-dim)]">
        Reading the Sovereign…
      </p>
    ) : (
      <p data-testid="machine-ops-no-sovereign" className="text-sm text-[var(--color-text-dim)]">
        No Sovereign is selected.
      </p>
    )
  } else if (tab === TEST_SCOPES.id) {
    body = <TestScopesPage key={tab} id={id} />
  } else {
    body = <MachineOpsListPage key={tab} id={id} tab={tabOf(tab)} />
  }

  return (
    <div data-testid="machine-ops-page" className="p-4">
      <h1 className="text-lg font-semibold text-[var(--color-text-strong)]">Machine operations</h1>
      <p className="mb-3 text-sm text-[var(--color-text-dim)]">
        The windows, policies and baselines that patch, scan and harden the machines of this Sovereign, and the runs they start.
      </p>
      <nav role="tablist" className="mb-4 flex gap-2 border-b border-[var(--color-border)]">
        {TABS.map((t) => (
          <button
            key={t.id}
            type="button"
            role="tab"
            data-testid={`machine-ops-tab-${t.id}`}
            aria-selected={tab === t.id}
            onClick={() => void navigate({ to: t.path })}
            className={`px-3 py-1.5 text-sm ${tab === t.id ? 'border-b-2 border-[var(--color-accent)] font-semibold' : 'text-[var(--color-text-dim)]'}`}
          >
            {t.label}
          </button>
        ))}
        <button
          type="button"
          role="tab"
          data-testid={`machine-ops-tab-${TEST_SCOPES.id}`}
          aria-selected={tab === TEST_SCOPES.id}
          onClick={() => void navigate({ to: TEST_SCOPES.path })}
          className={`px-3 py-1.5 text-sm ${tab === TEST_SCOPES.id ? 'border-b-2 border-[var(--color-accent)] font-semibold' : 'text-[var(--color-text-dim)]'}`}
        >
          {TEST_SCOPES.label}
        </button>
      </nav>
      {body}
    </div>
  )
}
