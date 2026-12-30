/**
 * HardeningView — a screen of the posture hub (CMP-093), Security ›
 * Hardening: can a compromised container escape, and are guardrails on?
 *
 * Reads: route R2 (the checks of axis hardening, every region of the
 * request or the one region= names), route R3 (the failing findings of a
 * check and of the role check) and route R15 (the benchmark frameworks of the
 * model, judged by the scanner's benchmark reports of the cluster of the
 * request only, at the scope of the Sovereign only). No route of the API
 * reads the pod-security level of a namespace: the tile and the view
 * Namespaces say so and count nothing.
 *
 * Tiles: misconfigurations critical, namespaces without an enforced
 * pod-security level, risky roles, benchmark controls failing. Views
 * (view=): Misconfigurations, Namespaces, Roles, Benchmark. A check opens
 * its failing workloads (open=<check>).
 */
import { errorSentence } from '../api'
import type { Hub } from '../PostureLayout'
import { Tile, Tiles } from '../kit/Tile'
import { CheckDrawer, CheckTable, FailingTable } from './CheckList'
import { failingOf, measured, notKnownRegions, otherCluster, useBenchmarks, useCheckAnswer, useFailing, useRequestCluster, type Benchmark } from './reads'

/** The checks of the configuration audit and of the roles in the model. */
export const CONFIG_CRITICAL = 'config-audit-critical'
export const ROLE_CHECK = 'rbac-no-critical'

/** The source of the role assessment: its check is listed under Roles, not under Misconfigurations. */
const ROLE_SOURCE = 'trivy-rbac'

/** No route of the API reads the pod-security level of a namespace. */
export const NO_NAMESPACE_ROUTE = 'No route of the API reads the pod-security level of a namespace, so the namespaces without an enforced level are not counted.'

const BENCHMARK_ROUTE = 'the benchmark route'

const VIEWS: Array<['' | 'namespaces' | 'roles' | 'benchmark', string]> = [
  ['', 'Misconfigurations'],
  ['namespaces', 'Namespaces'],
  ['roles', 'Roles'],
  ['benchmark', 'Benchmark'],
]

/** The failing controls of the benchmarks, or null with the reason when none is judged. */
function benchmarkFailing(bs: Benchmark[]): { value: number | null; reason: string; partial: string } {
  if (bs.length === 0) return { value: null, reason: 'The compliance model has no benchmark framework.', partial: '' }
  const judgedOf = (b: Benchmark) => b.framework.controls.pass + b.framework.controls.fail > 0
  const unknown = bs.filter((b) => !judgedOf(b)).map((b) => `${b.framework.title}: ${b.framework.reason || 'no judged control'}`)
  const judged = bs.filter(judgedOf)
  if (judged.length === 0) return { value: null, reason: `${unknown.join('; ')}.`, partial: '' }
  // A benchmark with no judged control is not counted as passing: the hint names it as not known.
  return { value: judged.reduce((n, b) => n + b.framework.controls.fail, 0), reason: '', partial: unknown.length ? `not known: ${unknown.join('; ')}` : '' }
}

export function HardeningView({ hub }: { hub: Hub }) {
  const { sov, state: s, scope, region, go } = hub
  const answer = useCheckAnswer(sov, scope, region)
  const req = useRequestCluster(sov)
  const benchGap = scope?.scope !== 'sovereign' ? 'Benchmark controls are judged for a whole cluster: clear the narrowing filters to read them.' : otherCluster(req.cluster, region, scope, BENCHMARK_ROUTE)
  const benches = useBenchmarks(sov, !!req.cluster && !benchGap)
  const view = VIEWS.find(([v]) => v === s.view)?.[0] ?? ''
  const rows = answer.data?.items.filter((c) => c.axis === 'hardening') ?? []
  const misconfig = rows.filter((c) => c.source !== ROLE_SOURCE)
  const roleRow = rows.find((c) => c.id === ROLE_CHECK)
  const roles = useFailing(sov, scope, region, view === 'roles' && roleRow && measured(roleRow.counts) ? ROLE_CHECK : '')
  const checksError = answer.error ? errorSentence(answer.error) : ''
  const fromChecks = (id: string) => {
    if (checksError) return { value: null, reason: checksError }
    if (!answer.data) return { value: undefined, reason: '' }
    return failingOf(rows.find((c) => c.id === id), id)
  }
  const critical = fromChecks(CONFIG_CRITICAL)
  const risky = fromChecks(ROLE_CHECK)
  const benchError = req.error ? `The cluster the benchmark route reads is not known: ${errorSentence(req.error)}` : benchGap || (benches.error ? errorSentence(benches.error) : '')
  const bench = benchError ? { value: null, reason: benchError, partial: '' } : benches.data ? benchmarkFailing(benches.data) : { value: undefined, reason: '', partial: '' }
  const others = notKnownRegions(req.cluster, req.regions, region, BENCHMARK_ROUTE)

  return (
    <div data-testid="posture-hardening">
      <Tiles>
        <Tile id="hard-critical" label="Misconfigurations critical" value={critical.value} reason={critical.reason} hint="workloads with a failed critical check of the configuration audit" />
        <Tile id="hard-namespaces" label="Namespaces without an enforced pod-security level" value={null} reason={NO_NAMESPACE_ROUTE} />
        <Tile id="hard-roles" label="Risky roles" value={risky.value} reason={risky.reason} hint="roles with a failed critical or high assessment" />
        <Tile id="hard-benchmark" label="Benchmark controls failing" value={bench.value} reason={bench.reason} hint={bench.partial || (req.cluster ? `in ${req.cluster}` : undefined)} />
      </Tiles>
      <div role="tablist" className="mb-2 flex gap-2 text-xs">
        {VIEWS.map(([v, label]) => (
          <button key={label} type="button" role="tab" aria-selected={view === v} data-testid={`posture-hard-view-${v || 'misconfigurations'}`} onClick={() => go({ view: v, group: '', sort: '', cols: '', open: '' })}>
            {label}
          </button>
        ))}
      </div>
      {view === '' ? (
        checksError ? (
          <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{checksError}</p>
        ) : (
          <CheckTable testId="posture-hard-checks" rows={misconfig} read={!!answer.data} s={s} go={go} empty="The compliance model has no hardening check of a workload." />
        )
      ) : view === 'namespaces' ? (
        <p data-testid="posture-hard-namespaces" className="text-sm text-[var(--color-text-dim)]">Not known: {NO_NAMESPACE_ROUTE}</p>
      ) : view === 'roles' ? (
        <div data-testid="posture-hard-roles">
          {checksError ? (
            <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{checksError}</p>
          ) : !answer.data ? (
            <p className="text-sm">Reading the roles…</p>
          ) : risky.value === null ? (
            <p data-testid="posture-hard-roles-unknown" className="text-sm text-[var(--color-text-dim)]">Not known: {risky.reason}</p>
          ) : roles.error ? (
            <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(roles.error)}</p>
          ) : !roles.data ? (
            <p className="text-sm">Reading the roles…</p>
          ) : roles.data.length === 0 ? (
            <p data-testid="posture-hard-roles-none" className="text-sm">No role of this scope fails its assessment.</p>
          ) : (
            <FailingTable testId="posture-hard-role" rows={roles.data} />
          )}
        </div>
      ) : (
        <div data-testid="posture-hard-benchmark">
          {benchError ? (
            <p data-testid="posture-hard-benchmark-unknown" className="text-sm text-[var(--color-text-dim)]">Not known: {benchError}</p>
          ) : !benches.data ? (
            <p className="text-sm">Reading the benchmarks…</p>
          ) : (
            <>
              <p data-testid="posture-hard-benchmark-cluster" className="mb-1 text-xs text-[var(--color-text-dim)]">Controls of the cluster {req.cluster}: {BENCHMARK_ROUTE} reads that cluster only.</p>
              {others.map((o) => (
                <p key={o.cluster} data-testid="posture-hard-other-region" className="text-xs text-[var(--color-text-dim)]">
                  <span className="font-medium">{o.cluster}</span>: {o.sentence}
                </p>
              ))}
              {benches.data.length === 0 ? <p data-testid="posture-hard-benchmark-none" className="text-sm">The compliance model has no benchmark framework.</p> : null}
              {benches.data.map((b) => (
                <section key={b.framework.id} data-testid="posture-hard-framework" data-id={b.framework.id} className="mb-3">
                  <h4 className="text-sm font-semibold">{b.framework.title}</h4>
                  {b.framework.reason ? (
                    <p data-testid="posture-hard-framework-unknown" className="text-xs text-[var(--color-text-dim)]">Not known: {b.framework.reason}.</p>
                  ) : (
                    <table className="w-full text-xs">
                      <thead>
                        <tr className="text-left">
                          <th>Control</th>
                          <th>Title</th>
                          <th>Result</th>
                        </tr>
                      </thead>
                      <tbody>
                        {b.controls.map((c) => (
                          <tr key={c.id} data-testid="posture-hard-control">
                            <td>{c.id}</td>
                            <td>{c.title}</td>
                            <td>{c.status}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  )}
                  {b.framework.notAssessed > 0 ? <p className="text-xs text-[var(--color-text-dim)]">{b.framework.notAssessed} controls are not assessed.</p> : null}
                </section>
              ))}
            </>
          )}
        </div>
      )}
      <CheckDrawer hub={hub} rows={misconfig} read={!!answer.data} error={checksError} />
    </div>
  )
}
