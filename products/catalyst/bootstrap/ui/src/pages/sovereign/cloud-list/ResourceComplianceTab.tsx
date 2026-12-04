/**
 * ResourceComplianceTab — the Compliance tab of a resource (CMP-052): the
 * resource as a subject of the compliance read model (route R5), its score
 * and one row per check of the model, pushed by the compliance stream. The
 * same workload in the posture hub (wl=) is one link away.
 *
 * Route R5 names the subject in its cluster: the cluster the routes of this
 * Sovereign read, which route R1 reports. A resource that is not a subject
 * (a Pod that a workload owns, a Secret) answers 404 and the tab says so.
 */
import { Link } from '@tanstack/react-router'
import { errorSentence, PostureError, SOVEREIGN, usePosture, useSubject } from '@/pages/sovereign/posture/api'
import { FindingDetail } from '@/pages/sovereign/posture/WorkloadPanel'
import { ScoreCell } from '@/pages/sovereign/posture/kit/ScoreCell'

export interface ResourceComplianceTabProps {
  /** Sovereign id (deploymentId on chroot). */
  sovereignId: string
  /** Canonical (singular) kind, e.g. "deployment"; the route matches a kind without regard to case. */
  kind: string
  /** Namespace ('' for cluster-scoped). */
  ns: string
  /** Resource name. */
  name: string
}

export function ResourceComplianceTab({ sovereignId, kind, ns, name }: ResourceComplianceTabProps) {
  const sovereign = usePosture(sovereignId, SOVEREIGN, '')
  const cluster = sovereign.data?.cluster ?? ''
  const wl = cluster && kind && name ? `${cluster}/${ns || '_'}/${kind}/${name}` : ''
  const detail = useSubject(sovereignId, wl)
  const d = detail.data
  const error = sovereign.error ?? detail.error
  return (
    <div data-testid="resource-detail-compliance" className="space-y-4">
      {error ? (
        <p data-testid="resource-compliance-error" className="text-sm text-[var(--color-text-dim)]">
          {error instanceof PostureError && error.code === 'scope-not-found'
            ? `This ${kind} is not a subject of the compliance model: a Pod that a workload owns is judged with that workload.`
            : errorSentence(error)}
        </p>
      ) : !d ? (
        <p className="text-sm text-[var(--color-text-dim)]">Reading the compliance of this {kind}…</p>
      ) : (
        <>
          <div className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg-2)] p-4">
            <h3 className="mb-1 text-sm font-semibold text-[var(--color-text-strong)]">Score</h3>
            <ScoreCell testId="resource-compliance-score" value={d.subject.score} level={d.subject.level} reason="No check of this resource has a result." />
            <p className="text-xs text-[var(--color-text-dim)]">
              {d.subject.counts.fail} failing · {d.subject.counts.pass} passing · {d.subject.counts.notMeasured} not measured
              {d.subject.capped ? ' · capped: a mandatory check fails' : ''}
            </p>
          </div>
          <ul className="space-y-3" data-testid="resource-compliance-checks">
            {d.findings.map((f) => (
              <li key={f.check} data-testid="resource-compliance-check" data-check={f.check} data-result={f.result} className="rounded-md border border-[var(--color-border)] p-3">
                <p className="mb-1 text-sm font-medium">{f.check}</p>
                <FindingDetail f={f} />
              </li>
            ))}
          </ul>
        </>
      )}
      {wl ? (
        <Link to="/posture" search={{ wl } as never} data-testid="resource-detail-compliance-drilldown" className="inline-block text-xs">
          Open in the posture hub →
        </Link>
      ) : null}
    </div>
  )
}
