/**
 * ComplianceTab — the Compliance tab of an Application (CMP-052): the
 * posture of the Application's scope (route R1) and the checks failing on
 * its workloads (route R3), read from the compliance read model and pushed
 * by the compliance stream. The full view is the posture hub narrowed to the
 * Application, one link away.
 *
 * The scope is <organization>/<application>: the Organization and the
 * Application that the labels of each workload name. A platform Application
 * has no Organization ('').
 */
import { Link } from '@tanstack/react-router'
import { errorSentence, useFindings, usePosture } from '@/pages/sovereign/posture/api'
import { writeState } from '@/pages/sovereign/posture/state'
import { ScoreCell } from '@/pages/sovereign/posture/kit/ScoreCell'
import { ORGANIZATION_HUB } from '@/lib/liveStream'

export interface ComplianceTabProps {
  /** Sovereign id (deploymentId on chroot, mother); ORGANIZATION_HUB in an Organization's console; '' reads nothing. */
  sovereignId: string
  /** The Application's name, as the labels of its workloads carry it. */
  applicationName: string
  /**
   * The read of the Application: no data while it is read or when it failed, null when the Sovereign has no
   * Application of that name (404). Its Organization is its namespace, '' for a platform Application.
   */
  application: { data?: { namespace: string; bootstrap?: boolean } | null; error: Error | null }
}

export function ComplianceTab({ sovereignId, applicationName, application: { data: app, error } }: ComplianceTabProps) {
  const organization = app ? (app.bootstrap ? '' : app.namespace) : undefined
  const scope = organization === undefined || !applicationName ? null : { scope: 'application', id: `${organization}/${applicationName}` }
  const posture = usePosture(sovereignId, scope, '')
  const failing = useFindings(sovereignId, scope, '', { result: 'fail', limit: 100 })
  const p = posture.data
  const unread = app === null ? `${sovereignId === ORGANIZATION_HUB ? 'This Organization' : 'This Sovereign'} has no Application “${applicationName}”, so there is no posture to read.` : !app && error ? `The Application is not read (${error.message}), so neither is its posture.` : ''
  return (
    <div className="app-tabpanel space-y-3" data-testid="app-compliance-tab">
      {unread ? (
        <p data-testid="app-compliance-error" className="text-sm text-[var(--color-text-dim)]">{unread}</p>
      ) : posture.error ? (
        <p data-testid="app-compliance-error" className="text-sm text-[var(--color-text-dim)]">
          {errorSentence(posture.error)} The scope read is Organization “{organization}”, Application “{applicationName}”.
        </p>
      ) : !p ? (
        <p className="text-sm text-[var(--color-text-dim)]">Reading the posture of the Application…</p>
      ) : (
        <div className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg-2)] p-4" data-testid="app-compliance-posture">
          <h3 className="mb-1 text-sm font-semibold text-[var(--color-text-strong)]">Posture</h3>
          <ScoreCell testId="app-compliance-score" value={p.overall} level={p.level} reason={p.axes.find((a) => a.reason)?.reason ?? 'No axis is measured.'} />
          <p className="text-xs text-[var(--color-text-dim)]">
            {p.subjects} workloads judged, {p.subjectsFailing} with a failing check{p.partial ? '; a group of axes is not measured' : ''}.
          </p>
          <ul className="mt-2 space-y-1 text-xs">
            {p.axes.map((a) => (
              <li key={a.id} data-testid={`app-compliance-axis-${a.id}`}>
                <span className="mr-2">{a.title || a.id}</span>
                <ScoreCell value={a.value} level={a.level} reason={a.reason} />
              </li>
            ))}
          </ul>
        </div>
      )}
      {failing.error ? (
        <p data-testid="app-compliance-failing-error" className="text-xs text-[var(--color-text-dim)]">The failing checks are not read: {errorSentence(failing.error)}</p>
      ) : failing.data && failing.data.items.length > 0 ? (
        <table className="w-full text-xs" data-testid="app-compliance-failing">
          {failing.data.nextCursor ? (
            <caption data-testid="app-compliance-failing-more" className="caption-bottom text-left text-[var(--color-text-dim)]">
              The first {failing.data.items.length}{p ? ` of ${p.counts.fail}` : ''} failing checks; the posture hub reads the rest.
            </caption>
          ) : null}
          <thead className="text-left text-[var(--color-text-dim)]">
            <tr>
              <th>Workload</th>
              <th>Check</th>
              <th>What was found</th>
              <th>Fix</th>
              <th>Who fixes</th>
            </tr>
          </thead>
          <tbody>
            {failing.data.items.map((f) => (
              <tr key={`${f.subject.kind}/${f.subject.namespace}/${f.subject.name}/${f.check}`} data-testid="app-compliance-failing-row" className="border-t border-[var(--color-border)] align-top">
                <td>{f.subject.kind} {f.subject.namespace}/{f.subject.name}</td>
                <td>{f.check}</td>
                <td>{f.message}</td>
                <td>{f.remediation}</td>
                <td>{f.ownerSide === 'sovereign' ? 'sovereign-admin' : 'Organization'}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : failing.data ? (
        <p data-testid="app-compliance-failing-none" className="text-xs text-[var(--color-text-dim)]">No check fails on a workload of this Application.</p>
      ) : null}
      <Link to="/posture" search={writeState({ org: organization ?? '', app: applicationName }) as never} data-testid="app-compliance-hub" className="text-xs">
        Open in the posture hub →
      </Link>
    </div>
  )
}
