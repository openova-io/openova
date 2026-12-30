/**
 * AccessLayout.tsx — the route group /access of the console (ACC-122): one
 * tab strip over four pages, each at its own address.
 *
 *   /access            Targets    the pods a person may ask to reach
 *   /access/requests   Requests   the grants that wait for an approval
 *   /access/mine       My access  the grants of the signed-in person, with Connect
 *   /access/sessions   Sessions   the sessions of the access tool and how they ended
 *
 * The pages read the access routes of catalyst-api as live queries. A Sovereign
 * without bp-guacamole answers 404 access-not-installed: the group says so
 * once, for every tab, instead of four empty lists.
 */

import { useNavigate } from '@tanstack/react-router'
import { useResolvedDeploymentId } from '@/shared/lib/useResolvedDeploymentId'
import { AccessError, NOT_INSTALLED, useAccessTargets } from './access.api'
import { Loading } from './parts'
import { AccessTargetsPage } from './AccessTargetsPage'
import { AccessRequestsPage } from './AccessRequestsPage'
import { MyAccessPage } from './MyAccessPage'
import { AccessSessionListPage } from './AccessSessionListPage'

export type AccessTab = 'targets' | 'requests' | 'mine' | 'sessions'

const TABS: { id: AccessTab; label: string; to: string }[] = [
  { id: 'targets', label: 'Targets', to: '/access' },
  { id: 'requests', label: 'Requests', to: '/access/requests' },
  { id: 'mine', label: 'My access', to: '/access/mine' },
  { id: 'sessions', label: 'Sessions', to: '/access/sessions' },
]

export function AccessLayout({ tab }: { tab: AccessTab }) {
  const navigate = useNavigate()
  const { deploymentId, isLoading } = useResolvedDeploymentId()
  const id = deploymentId ?? ''
  const targets = useAccessTargets(id)
  const notInstalled = targets.error instanceof AccessError && targets.error.code === NOT_INSTALLED

  let body
  if (id === '') {
    body = isLoading ? (
      <Loading what="the Sovereign" />
    ) : (
      <p data-testid="access-no-sovereign" className="text-sm text-[var(--color-text-dim)]">
        No Sovereign is selected.
      </p>
    )
  } else if (notInstalled) {
    body = (
      <div data-testid="access-not-installed" className="text-sm">
        <p className="font-semibold">Access is not installed on this Sovereign.</p>
        <p className="text-[var(--color-text-dim)]">
          Install the Blueprint bp-guacamole to grant time-bound, approved and recorded access to the pods of this Sovereign.
        </p>
      </div>
    )
  } else if (tab === 'targets') {
    body = <AccessTargetsPage id={id} />
  } else if (tab === 'requests') {
    body = <AccessRequestsPage id={id} />
  } else if (tab === 'mine') {
    body = <MyAccessPage id={id} />
  } else {
    body = <AccessSessionListPage id={id} />
  }

  return (
    <div data-testid="access-page" className="p-4">
      <h1 className="text-lg font-semibold text-[var(--color-text-strong)]">Access</h1>
      <p className="mb-3 text-sm text-[var(--color-text-dim)]">
        A person asks for time-bound access to a target, another person approves it, and the session is recorded.
      </p>
      <nav role="tablist" className="mb-4 flex gap-2 border-b border-[var(--color-border)]">
        {TABS.map((t) => (
          <button
            key={t.id}
            type="button"
            role="tab"
            data-testid={`access-tab-${t.id}`}
            aria-selected={tab === t.id}
            onClick={() => void navigate({ to: t.to })}
            className={`px-3 py-1.5 text-sm ${tab === t.id ? 'border-b-2 border-[var(--color-accent)] font-semibold' : 'text-[var(--color-text-dim)]'}`}
          >
            {t.label}
          </button>
        ))}
      </nav>
      {body}
    </div>
  )
}
