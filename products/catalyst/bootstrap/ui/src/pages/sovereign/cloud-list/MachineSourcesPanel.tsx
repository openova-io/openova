/**
 * MachineSourcesPanel — the machine sources of the Machines page (INF-340).
 *
 * One card per MachineSource, read only:
 *
 *   - its type (spec.type) and, on a Sovereign of more than one region, its
 *     region;
 *   - its last enumeration (status.lastEnumeration): the id, the time it
 *     finished, whether it was complete, the sightings, the Machines it
 *     created and the ones it marked stale; "No enumeration yet." before the
 *     first one;
 *   - the scopes the enumeration could not read, each with its error;
 *   - a held sweep (status.held): the enumeration that would mark Machines
 *     stale, how many of how many live ones, and since when.
 *
 * The panel carries no button. A hold is released by a Git commit that sets
 * spec.stale.releaseHoldFor on the source to the held enumeration, never from
 * this screen.
 */

import { regionLabel } from './k8sColumns'

// The fields the inventory always writes (no omitempty in machines/apis/v1alpha1/types.go) carry no fallback
// here: a field that is missing shows as missing, never as a plausible 0.
export interface LastEnumeration {
  id: string
  finishedAt: string
  complete: boolean
  sightings: number
  created: number
  markedStale: number
  scopes?: Array<{ name: string; readable: boolean; error?: string }>
}

export interface HeldSweep {
  enumerationId: string
  wouldMarkStale: number
  live: number
  since: string
}

export interface MachineSource {
  metadata?: { name?: string; namespace?: string }
  spec?: { type?: string }
  status?: { lastEnumeration?: LastEnumeration; held?: HeldSweep }
  cluster?: string
}

/** The sentence of the last enumeration of a source. */
function enumerationText(s: MachineSource): string {
  const e = s.status?.lastEnumeration
  if (!e) return 'No enumeration yet.'
  return `Last enumeration ${e.id} finished ${e.finishedAt}: ${e.complete ? 'complete' : 'incomplete'}, ${e.sightings} sightings, ${e.created} created, ${e.markedStale} marked stale.`
}

/** The scopes the last enumeration could not read, each with its error. */
function unreadableText(e: LastEnumeration): string {
  const scopes = (e.scopes ?? []).filter((x) => !x.readable).map((x) => (x.error ? `${x.name} (${x.error})` : x.name))
  return `Unreadable scopes: ${scopes.join('; ') || 'none'}.`
}

/** The sentence of a held sweep with its numbers and how it is released: by the hold's own enumeration id, not the last one. */
function heldText(h: HeldSweep): string {
  return (
    `Sweep held since ${h.since}: enumeration ${h.enumerationId} would mark ${h.wouldMarkStale} of ${h.live} live machines stale. ` +
    `It is released by a Git commit that sets spec.stale.releaseHoldFor to ${h.enumerationId} on this source.`
  )
}

const keyOf = (s: MachineSource) => `${s.cluster ?? ''}|${s.metadata?.namespace ?? ''}|${s.metadata?.name ?? ''}`

export function MachineSourcesPanel({ sources }: { sources: MachineSource[] }) {
  const sorted = [...sources].sort((a, b) => keyOf(a).localeCompare(keyOf(b)))
  const regions = sources.some((s) => s.cluster)
  return (
    <section className="mb-4" data-testid="machines-sources" aria-label="Machine sources">
      <h3 className="mb-2 text-sm font-semibold text-[var(--color-text-strong)]">Sources</h3>
      {sorted.length === 0 ? (
        <div className="rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)] p-3 text-sm text-[var(--color-text-dim)]" data-testid="machines-sources-empty">
          No MachineSource objects on this Sovereign.
        </div>
      ) : (
        <div className="grid gap-3 md:grid-cols-2">
          {sorted.map((s) => {
            const e = s.status?.lastEnumeration
            const h = s.status?.held
            const name = `${s.metadata?.namespace ?? ''}/${s.metadata?.name ?? ''}`
            return (
              <div
                key={keyOf(s)}
                data-testid="machines-source"
                data-source={name}
                className={`rounded-lg border bg-[var(--color-bg-2)] p-3 text-sm text-[var(--color-text)] ${h ? 'border-[var(--color-warn)]' : 'border-[var(--color-border)]'}`}
              >
                <div className="mb-1 flex flex-wrap gap-2">
                  <span className="font-medium" data-testid="machines-source-name">
                    {name}
                  </span>
                  <span className="text-[var(--color-text-dim)]" data-testid="machines-source-type">
                    type {s.spec?.type}
                  </span>
                  {regions ? (
                    <span className="text-[var(--color-text-dim)]" data-testid="machines-source-region">
                      {regionLabel(s.cluster ?? '')}
                    </span>
                  ) : null}
                </div>
                <p data-testid="machines-source-enumeration">{enumerationText(s)}</p>
                {e ? <p data-testid="machines-source-unreadable">{unreadableText(e)}</p> : null}
                {h ? (
                  <p role="status" className="mt-1 text-[var(--color-warn)]" data-testid="machines-source-held">
                    {heldText(h)}
                  </p>
                ) : null}
              </div>
            )
          })}
        </div>
      )}
    </section>
  )
}
