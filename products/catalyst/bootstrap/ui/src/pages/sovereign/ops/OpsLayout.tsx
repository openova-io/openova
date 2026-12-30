/**
 * OpsLayout.tsx — the route group /ops of the console (AIP-228): the screens
 * of the incidents and the judgements of ops-records, one tab strip over the
 * pages, each at its own address.
 *
 *   /ops                  Incidents   the incidents, the newest first, narrowed by state
 *   /ops/incidents/$id    (Incidents) one incident: its timeline, its signals and the actions on it
 *   /ops/judgements       Judgements  the questions the rule path asked a judge and their outcomes
 */

import type { ReactNode } from 'react'
import { useNavigate } from '@tanstack/react-router'

export type OpsTab = 'incidents' | 'judgements'

const TABS: { id: OpsTab; label: string; to: string }[] = [
  { id: 'incidents', label: 'Incidents', to: '/ops' },
  { id: 'judgements', label: 'Judgements', to: '/ops/judgements' },
]

export function OpsLayout({ tab, children }: { tab: OpsTab; children: ReactNode }) {
  const navigate = useNavigate()
  return (
    <div data-testid="ops-page" className="p-4">
      <h1 className="text-lg font-semibold text-[var(--color-text-strong)]">Operations</h1>
      <p className="mb-3 text-sm text-[var(--color-text-dim)]">
        Signals become incidents by rules and by judges; a person acknowledges, sets the severity, merges, detaches a signal and resolves.
      </p>
      <nav role="tablist" className="mb-4 flex gap-2 border-b border-[var(--color-border)]">
        {TABS.map((t) => (
          <button
            key={t.id}
            type="button"
            role="tab"
            data-testid={`ops-tab-${t.id}`}
            aria-selected={tab === t.id}
            onClick={() => void navigate({ to: t.to })}
            className={`px-3 py-1.5 text-sm ${tab === t.id ? 'border-b-2 border-[var(--color-accent)] font-semibold' : 'text-[var(--color-text-dim)]'}`}
          >
            {t.label}
          </button>
        ))}
      </nav>
      {children}
    </div>
  )
}
