/**
 * ClustersTab — screen S12 of the posture hub (CMP-150), Clusters: is every
 * region equipped and reporting?
 *
 * Route R18 lists every region of the Sovereign (the Region filter keeps
 * one): the answer of its findings, its five producers (the policy engine,
 * the scanner, the runtime sensor, the backup tool and the machine
 * controller) with the version of
 * the workload and the last report, the intent-lock violations, the results
 * of the conformance suite as their own group "Platform conformance" (never
 * scored) and the platform exemptions of the region's model. Every number
 * has three answers: the number; not reporting; not known, with the reason.
 * A region whose findings are not delivered is named with its reason, and a
 * count over regions that are not all known reads n/a with the reason of
 * the first: nothing reads as zero for want of a measurement. The view is
 * pushed (useClusters); a read that fails says so.
 *
 * Break-glass uses (CMP-152): the writes made with the console's break-glass,
 * under the region each wrote to, in the order of the regions, with those
 * whose region is not known beside them; a number, None, or not known with
 * the reason. One sentence says what is counted and what is not. No tile,
 * tone, score or order reads them.
 *
 * Access (CMP-155): per region, the grants active now, the targets whose
 * policy requires no approval and the session findings without a
 * disposition; a number, Not installed in this region, or not known with the
 * reason. Shown, never scored: no tile, tone or order reads them.
 *
 * Secrets (CMP-154): per region, the three secrets signals, each a count with
 * its limit ("over the limit" in the warning tone above it), not installed, or
 * not known with the reason. Shown, never scored: no tile or order reads them.
 *
 * Tiles: producers reporting (a filter: the others), intent-lock violations,
 * conformance failing.
 */
import { colsOf, toggleTile } from './state'
import { errorSentence, useClusters, type AccessAnswer, type AccessCount, type BreakGlassAnswer, type ClusterRow, type ProducerRow, type SecretCount, type SecretsAnswer } from './api'
import type { Hub } from './PostureLayout'
import { DataTable } from './kit/DataTable'
import { Tile, Tiles } from './kit/Tile'
import type { Column } from './kit/table'

/** The name of each producer in a sentence. */
export const PRODUCER_TITLES: Record<ProducerRow['producer'], string> = {
  engine: 'Policy engine',
  scanner: 'Scanner',
  sensor: 'Runtime sensor',
  backup: 'Backup tool',
  machines: 'Machine controller',
}

/** One cell of the matrix: a producer of a region. */
type Cell = ProducerRow & { region: string }

const COLUMNS: Column<Cell>[] = [
  { id: 'region', label: 'Region', value: (c) => c.region },
  { id: 'producer', label: 'Producer', value: (c) => PRODUCER_TITLES[c.producer] },
  { id: 'state', label: 'State', value: (c) => c.state },
  { id: 'version', label: 'Version', value: (c) => c.version || null },
  { id: 'ready', label: 'Ready', value: (c) => (c.ready === null ? null : c.ready ? 'yes' : 'no') },
  { id: 'lastReport', label: 'Last report', value: (c) => c.lastReport },
  { id: 'reason', label: 'Reason', value: (c) => c.reason || null },
]

/** A sum over the regions, or null and the first reason when a region has no number. */
function sum(items: ClusterRow[], of: (i: ClusterRow) => [number | null, string]): [number | null, string] {
  let n = 0
  for (const i of items) {
    const [v, reason] = of(i)
    if (v === null) return [null, `${i.cluster}: ${reason}`]
    n += v
  }
  return [n, '']
}

/** The answer of an API that does not count the break-glass uses (older than CMP-152). */
const NOT_ANSWERED: BreakGlassAnswer = { uses: null, reason: 'This API does not answer the break-glass uses' }

/** A number of break-glass uses as a sentence: the number, None, or not known with the reason. */
function usesText(a: BreakGlassAnswer = NOT_ANSWERED): string {
  if (a.uses === null) return `Not known: ${a.reason}.`
  if (a.uses === 0) return 'None'
  return a.uses === 1 ? '1 use' : `${a.uses} uses`
}

/** The access signals of a region, in their order, with their names. */
const ACCESS_SIGNALS: Array<[keyof AccessAnswer, string]> = [
  ['grantsActive', 'Grants active now'],
  ['targetsNoApproval', 'Targets without approval'],
  ['findingsUndisposed', 'Session findings without a disposition'],
]

/** The answer of an API that does not count the access signals (older than CMP-155). */
const ACCESS_NOT_ANSWERED: AccessCount = { state: 'not-known', count: null, reason: 'This API does not answer the access signals' }

/** An access signal as a sentence: the number, not installed, or not known with the reason. */
function accessText(a: AccessCount = ACCESS_NOT_ANSWERED): string {
  if (a.state === 'counted' && a.count !== null) return String(a.count)
  if (a.state === 'not-installed') return 'Not installed in this region'
  return `Not known: ${a.reason || 'the API gives no reason'}.`
}

/** The secrets signals of a region, in their order, with their names. */
const SECRETS_SIGNALS: Array<[keyof SecretsAnswer, string]> = [
  ['unregistered', 'Secrets not in the exception register'],
  ['reviewsOverdue', 'Register entries with an overdue review'],
  ['staticOverAge', 'Static secrets older than their rotation period'],
]

/** The answer of an API that does not count the secrets signals (older than CMP-154). */
const SECRETS_NOT_ANSWERED: SecretCount = { state: 'not-known', reason: 'This API does not answer the secrets signals' }

/** A secrets signal: the count with its limit, not installed, or not known with the reason. */
function SecretSignal({ of: a = SECRETS_NOT_ANSWERED }: { of?: SecretCount }) {
  if (a.state === 'not-installed') return 'Not installed in this region'
  if (a.state !== 'counted' || a.count === undefined || a.limit === undefined) return `Not known: ${a.reason || 'the API gives no reason'}.`
  return (
    <>
      {`${a.count} (limit ${a.limit})`}
      {a.over && <span className="text-[var(--color-warn,#b45309)]">, over the limit</span>}
      {a.withoutPeriod !== undefined && `; ${a.withoutPeriod} with no stated rotation period`}
    </>
  )
}

/** What the break-glass uses count, and what they do not, in one sentence. */
function breakGlassScope(since: string | null): string {
  return (
    `Counts the writes made with the console's break-glass${since ? ` since ${since}` : ''}, each under the region it wrote to; ` +
    "it does not count a direct write to a cluster with the break-glass group, which only the API server's audit log records, " +
    'nor a pod session opened with break-glass.'
  )
}

export function ClustersTab({ hub }: { hub: Hub }) {
  const { sov, state: s, region, go } = hub
  const view = useClusters(sov)
  if (view.error) return <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(view.error)}</p>
  if (!view.data) return <p data-testid="posture-clusters-reading" className="text-sm text-[var(--color-text-dim)]">Reading the regions…</p>
  const items = view.data.items.filter((i) => !region || i.cluster === region)
  const breakGlass = view.data.breakGlass ?? { since: null, regionNotKnown: NOT_ANSWERED }
  if (items.length === 0) {
    return (
      <p data-testid="posture-clusters-none" className="text-sm text-[var(--color-text-dim)]">
        {region ? `The region ${region} is not a region of this Sovereign.` : 'The API lists no region of this Sovereign.'}
      </p>
    )
  }
  const cells: Cell[] = items.flatMap((i) => i.producers.map((p) => ({ ...p, region: i.cluster })))
  const reporting = cells.filter((c) => c.state === 'reporting').length
  const [lock, lockReason] = sum(items, (i) => [i.lockViolations, i.lockReason])
  const [failing, failingReason] = sum(items, (i) => [i.conformance.counts?.fail ?? null, i.conformance.reason])
  const rows = s.tile === 'not-reporting' ? cells.filter((c) => c.state !== 'reporting') : cells
  return (
    <div data-testid="posture-clusters">
      <Tiles>
        <Tile
          id="clusters-reporting"
          label="Producers reporting"
          value={reporting}
          hint={`of ${cells.length}; a click lists the others`}
          active={s.tile === 'not-reporting'}
          onToggle={() => go(toggleTile(s, 'not-reporting'))}
        />
        <Tile id="clusters-lock" label="Intent-lock violations" value={lock} reason={lockReason} />
        <Tile id="clusters-conformance" label="Conformance failing" value={failing} reason={failingReason} hint="results fail of the conformance suite" />
      </Tiles>
      {items.some((i) => i.state !== 'delivered') ? (
        <ul data-testid="posture-clusters-left-out" className="mb-3 text-xs text-[var(--color-text-dim)]">
          {items.filter((i) => i.state !== 'delivered').map((i) => (
            <li key={i.cluster} data-testid="posture-clusters-region-left-out">
              <span className="font-medium">{i.cluster}</span>: its findings are {i.state === 'not-delivered' ? 'not delivered' : 'not known'}, so the figures of the hub leave it out: {i.reason}.
            </li>
          ))}
        </ul>
      ) : null}
      <DataTable
        testId="posture-clusters-producers"
        rows={rows}
        columns={COLUMNS}
        rowKey={(c) => `${c.region}|${c.producer}`}
        sort={s.sort}
        group={s.group}
        cols={colsOf(s)}
        onTable={(c) => go(c)}
        exportName="posture-clusters-producers"
        empty="Every producer of the regions in view reports."
      />
      <h2 className="mb-2 mt-4 text-sm font-semibold">Platform conformance</h2>
      {items.map((i) => (
        <section key={i.cluster} data-testid="posture-clusters-conformance" className="mb-3 text-xs">
          <h3 className="font-medium">{i.cluster}</h3>
          {i.conformance.results ? (
            <table className="w-full">
              <tbody>
                {i.conformance.results.map((r) => (
                  <tr key={`${r.report}|${r.check}`} data-testid="posture-clusters-conformance-result">
                    <td>{r.check}</td>
                    <td>{r.result}</td>
                    <td>{r.severity || '—'}</td>
                    <td>{r.message}</td>
                    <td>{r.observedAt ?? 'Not known'}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : (
            <p data-testid="posture-clusters-conformance-reason">{i.conformance.state === 'not-known' ? 'Not known' : 'Not reporting'}: {i.conformance.reason}.</p>
          )}
        </section>
      ))}
      <h2 className="mb-2 mt-4 text-sm font-semibold">Platform exemptions</h2>
      {items.map((i) => (
        <section key={i.cluster} data-testid="posture-clusters-exemptions" className="mb-3 text-xs">
          <h3 className="font-medium">{i.cluster}</h3>
          {i.exemptions === null ? (
            <p data-testid="posture-clusters-exemptions-reason">Not known: {i.reason}.</p>
          ) : i.exemptions.length === 0 ? (
            <p data-testid="posture-clusters-exemptions-reason">The model of this region exempts no namespace.</p>
          ) : (
            <ul>
              {i.exemptions.map((e) => (
                <li key={e.namespace} data-testid="posture-clusters-exemption">
                  {e.namespace}: {e.checks.join(', ')}; {e.reason} ({e.owner})
                </li>
              ))}
            </ul>
          )}
        </section>
      ))}
      <h2 className="mb-2 mt-4 text-sm font-semibold">Break-glass uses</h2>
      <section data-testid="posture-clusters-break-glass" className="mb-3 text-xs">
        <p data-testid="posture-clusters-break-glass-scope" className="mb-1 text-[var(--color-text-dim)]">{breakGlassScope(breakGlass.since)}</p>
        <ul>
          {items.map((i) => (
            <li key={i.cluster} data-testid="posture-clusters-break-glass-region">
              <span className="font-medium">{i.cluster}</span>: {usesText(i.breakGlass)}
            </li>
          ))}
          {region ? null : (
            <li data-testid="posture-clusters-break-glass-unknown-region">
              <span className="font-medium">Uses whose region is not known</span>: {usesText(breakGlass.regionNotKnown)}
            </li>
          )}
        </ul>
      </section>
      <h2 className="mb-2 mt-4 text-sm font-semibold">Access</h2>
      {items.map((i) => (
        <section key={i.cluster} data-testid="posture-clusters-access" className="mb-3 text-xs">
          <h3 className="font-medium">{i.cluster}</h3>
          <ul>
            {ACCESS_SIGNALS.map(([k, label]) => (
              <li key={k} data-testid={`posture-clusters-access-${k}`}>
                {label}: {accessText(i.access?.[k])}
              </li>
            ))}
          </ul>
        </section>
      ))}
      <h2 className="mb-2 mt-4 text-sm font-semibold">Secrets</h2>
      {items.map((i) => (
        <section key={i.cluster} data-testid="posture-clusters-secrets" className="mb-3 text-xs">
          <h3 className="font-medium">{i.cluster}</h3>
          <ul>
            {SECRETS_SIGNALS.map(([k, label]) => (
              <li key={k} data-testid={`posture-clusters-secrets-${k}`}>
                {label}: <SecretSignal of={i.secrets?.[k]} />
              </li>
            ))}
          </ul>
        </section>
      ))}
    </div>
  )
}
