/**
 * ClusterClassChooser — the cluster class of a region is a choice (NET-328,
 * ADR-0037).
 *
 * The sovereign-admin picks what the region hosts (the Sovereign control
 * plane, or Organization workloads) and then a class from the classes
 * admitted on this Sovereign's cloud. A class that cannot host that role
 * stays in the list, disabled, with the reason the class file gives; it is
 * never hidden. The panel of the chosen class lists every feature: a feature
 * whose capability is false on the class is shown as not available with the
 * reason, never hidden and never offered.
 */

import { useEffect, useState } from 'react'

import {
  fetchClusterClasses,
  ROLE_FEATURE,
  type AdmittedClusterClasses,
  type ClusterClass,
  type ClusterClassFeature,
  type RegionRole,
} from './clusterClasses.api'

const ROLE_TITLE: Record<RegionRole, string> = {
  'control-plane': 'the Sovereign control plane',
  'organization-workloads': 'Organization workloads',
}

const ROLES: readonly RegionRole[] = ['organization-workloads', 'control-plane']

/**
 * The feature of id on class c. The route lists every feature of every class,
 * so a class without it breaks the route's contract: that is an error, never
 * a feature made up here.
 */
function featureOf(c: ClusterClass, id: string): ClusterClassFeature {
  const f = c.features.find((x) => x.id === id)
  if (f === undefined) throw new Error(`cluster-classes: the class ${c.name} lists no feature ${id}`)
  return f
}

export interface ClusterClassChooserProps {
  /** Reads the admitted classes; the route by default, a stub in tests. */
  load?: () => Promise<AdmittedClusterClasses>
  testId?: string
}

export function ClusterClassChooser({ load = fetchClusterClasses, testId = 'cluster-class' }: ClusterClassChooserProps) {
  const [admitted, setAdmitted] = useState<AdmittedClusterClasses | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [role, setRole] = useState<RegionRole>('organization-workloads')
  const [chosen, setChosen] = useState('')

  useEffect(() => {
    let live = true
    load().then(
      (a) => live && setAdmitted(a),
      (e: unknown) => live && setError(e instanceof Error ? e.message : String(e)),
    )
    return () => {
      live = false
    }
  }, [load])

  if (error !== null) {
    return (
      <p role="alert" className="text-sm text-[var(--color-danger)]" data-testid={`${testId}-error`}>
        The cluster classes could not be read: {error}
      </p>
    )
  }
  if (admitted === null) {
    return (
      <p className="text-sm text-[var(--color-text-dim)]" data-testid={`${testId}-loading`}>
        Loading cluster classes…
      </p>
    )
  }
  if (admitted.classes.length === 0) {
    return (
      <p className="text-sm text-[var(--color-text-dim)]" data-testid={`${testId}-empty`}>
        No cluster class is admitted on {admitted.provider}.
      </p>
    )
  }

  const eligible = (c: ClusterClass) => featureOf(c, ROLE_FEATURE[role]).available
  // A class chosen for one role and refused for the other is not shown as
  // chosen while that role is set; `chosen` keeps its name, so the choice
  // shows again when the role is set back.
  const current = admitted.classes.find((c) => c.name === chosen && eligible(c))

  return (
    <div className="flex flex-col gap-4 text-sm" data-testid={testId}>
      <p className="text-[var(--color-text-dim)]">
        The classes admitted on {admitted.provider}. A class that cannot host the role stays listed with the reason.
      </p>

      <fieldset data-testid={`${testId}-role`}>
        <legend className="mb-1 font-semibold text-[var(--color-text-strong)]">The region hosts</legend>
        {ROLES.map((r) => (
          <label key={r} className="mr-4 inline-flex items-center gap-1">
            <input
              type="radio"
              name={`${testId}-role`}
              value={r}
              checked={role === r}
              onChange={() => setRole(r)}
              data-testid={`${testId}-role-${r}`}
            />
            {ROLE_TITLE[r]}
          </label>
        ))}
      </fieldset>

      <fieldset data-testid={`${testId}-classes`}>
        <legend className="mb-1 font-semibold text-[var(--color-text-strong)]">Cluster class</legend>
        <ul className="flex flex-col gap-2">
          {admitted.classes.map((c) => {
            const ok = eligible(c)
            return (
              <li key={c.name} data-testid={`${testId}-option-${c.name}`} data-eligible={ok ? 'true' : 'false'}>
                <label className={`inline-flex items-center gap-2 ${ok ? '' : 'opacity-60'}`}>
                  <input
                    type="radio"
                    name={`${testId}-class`}
                    value={c.name}
                    disabled={!ok}
                    checked={current?.name === c.name}
                    onChange={() => setChosen(c.name)}
                    data-testid={`${testId}-radio-${c.name}`}
                  />
                  <span className="font-mono">{c.name}</span>
                  <span className="text-[var(--color-text-dim)]">
                    {c.kind} · {c.distribution} · {c.provider}
                  </span>
                </label>
                {!ok ? (
                  <p className="ml-6 text-xs text-[var(--color-text-dim)]" data-testid={`${testId}-refused-${c.name}`}>
                    Refused for {ROLE_TITLE[role]}: {featureOf(c, ROLE_FEATURE[role]).reason}
                  </p>
                ) : null}
              </li>
            )
          })}
        </ul>
      </fieldset>

      {current ? (
        <section data-testid={`${testId}-features`}>
          <h3 className="mb-1 font-semibold text-[var(--color-text-strong)]">Features of {current.name}</h3>
          {current.notes ? <p className="mb-2 text-xs text-[var(--color-text-dim)]">{current.notes}</p> : null}
          <ul className="flex flex-col gap-1">
            {current.features.map((f) => (
              <li
                key={f.id}
                data-testid={`${testId}-feature-${f.id}`}
                data-available={f.available ? 'true' : 'false'}
              >
                <span className="font-medium">{f.title}</span>
                {' — '}
                {f.available ? (
                  <span>Available</span>
                ) : (
                  <span className="text-[var(--color-text-dim)]">Not available on this class: {f.reason}</span>
                )}
              </li>
            ))}
          </ul>
        </section>
      ) : (
        <p className="text-[var(--color-text-dim)]" data-testid={`${testId}-prompt`}>
          Choose a class to see the features it allows.
        </p>
      )}

      <p className="text-xs text-[var(--color-text-dim)]" data-testid={`${testId}-limit`}>
        Creating a region on the chosen class is not yet offered from this page.
      </p>
    </div>
  )
}
