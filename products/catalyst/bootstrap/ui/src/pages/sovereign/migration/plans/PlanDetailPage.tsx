/**
 * PlanDetailPage.tsx — one migration plan and what the controller found when
 * it inspected each machine: its firmware, its guest, its disks and network
 * cards, and every concern, the critical ones first.
 */
import { useNavigate } from '@tanstack/react-router'
import { conditionOf, readyText, rec, sentenceOf, str, useMigrationList } from '../sources/migration.api'
import { buttonClass } from '../sources/fields'
import { inspectedOf, validatedText } from './model'

export function PlanDetailPage({ sovereignId, name }: { sovereignId: string; name: string }) {
  const navigate = useNavigate()
  const q = useMigrationList(sovereignId, 'migrationplan')
  const back = (
    <button type="button" data-testid="migration-plan-back" className={buttonClass} onClick={() => void navigate({ to: '/migration/plans' })}>
      All plans
    </button>
  )

  if (q.isLoading) return <p data-testid="migration-plan-loading" className="text-sm text-[var(--color-text-dim)]">Reading the plan…</p>
  if (q.isError)
    return (
      <div data-testid="migration-plan-error" role="alert" className="text-sm">
        <p>The plan could not be read: {sentenceOf(q.error)}</p>
        <button type="button" className={buttonClass} onClick={() => void q.refetch()}>
          Read again
        </button>
      </div>
    )
  const o = q.data?.find((p) => p.metadata.name === name)
  if (!o)
    return (
      <div className="text-sm">
        <p data-testid="migration-plan-missing" className="mb-2">
          No plan is named {name}.
        </p>
        {back}
      </div>
    )

  const spec = o.spec ?? {}
  const target = rec(spec.target)
  const validated = conditionOf(o, 'Validated')
  const vms = inspectedOf(o)
  return (
    <section data-testid="migration-plan-detail">
      <div className="mb-3 flex items-center justify-between">
        <h2 className="text-base font-semibold">{name}</h2>
        {back}
      </div>
      <dl className="mb-4 grid grid-cols-[10rem_1fr] gap-x-3 gap-y-1 text-sm">
        <dt className="text-[var(--color-text-dim)]">Source</dt>
        <dd data-testid="migration-plan-source">{str(spec.provider) || '—'}</dd>
        <dt className="text-[var(--color-text-dim)]">Type</dt>
        <dd>{str(spec.type) || '—'}</dd>
        <dt className="text-[var(--color-text-dim)]">Lands in</dt>
        <dd>{[str(target.region), str(target.zone), str(target.organization)].filter(Boolean).join(' / ') || '—'}</dd>
        <dt className="text-[var(--color-text-dim)]">Ready</dt>
        <dd data-testid="migration-plan-ready" title={conditionOf(o, 'Ready')?.message}>
          {readyText(o)}
        </dd>
        <dt className="text-[var(--color-text-dim)]">Validated</dt>
        <dd data-testid="migration-plan-validated" title={validated?.message}>
          {validatedText(o)}
        </dd>
      </dl>
      {!vms ? (
        <p data-testid="migration-plan-unvalidated" className="text-sm text-[var(--color-text-dim)]">
          The plan has not been validated yet: the machines have not been inspected.
        </p>
      ) : (
        vms.map((v) => (
          <article key={v.id || v.name} data-testid="migration-plan-machine" className="mb-3 rounded border border-[var(--color-border)] p-2 text-sm">
            <h3 className="font-semibold">{v.name || v.id}</h3>
            <p data-testid="migration-plan-machine-facts" className="mb-1 text-xs text-[var(--color-text-dim)]">
              {[
                v.firmware ? `firmware ${v.firmware}` : '',
                v.guestFamily ? `guest ${v.guestFamily}` : '',
                v.disks !== undefined ? `${v.disks} disk${v.disks === 1 ? '' : 's'}` : '',
                v.nics !== undefined ? `${v.nics} network card${v.nics === 1 ? '' : 's'}` : '',
              ]
                .filter(Boolean)
                .join(', ') || '—'}
            </p>
            {v.concerns.length ? (
              <ul className="list-disc pl-5">
                {v.concerns.map((c, i) => (
                  <li key={`${c.code}-${i}`} data-testid="migration-plan-concern" data-category={c.category} title={c.code}>
                    {c.category}: {c.message || c.code}
                  </li>
                ))}
              </ul>
            ) : (
              <p data-testid="migration-plan-clean" className="text-xs">
                No concern.
              </p>
            )}
          </article>
        ))
      )}
    </section>
  )
}
