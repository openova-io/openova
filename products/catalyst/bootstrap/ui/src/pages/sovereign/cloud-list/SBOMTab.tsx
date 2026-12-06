/**
 * SBOMTab — the vulnerability tab of a Pod on the resource detail page
 * (CMP-093): the vulnerabilities of the workload the Pod belongs to, read
 * from route R12 of the compliance routes at the scope of that workload
 * (scope=workload, the id of the Pod's top owner), pushed by the compliance
 * stream like every screen of the posture hub.
 *
 * The Pod's top owner is read once from the resource tree of the Pod: the
 * owner of a Pod does not change while it lives. Route R12 reads the scanner's
 * reports in the cluster of the request only, the cluster the resource routes
 * read too; the tab names it.
 *
 * Every element has three answers: a count; none, from a workload the scanner
 * has reported on; n/a with the reason, for a workload no report names, a
 * workload that is not a subject of the compliance model, or a read that
 * failed. The bill of materials is served by no route: the tab says so.
 */
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { errorSentence, PostureError } from '@/pages/sovereign/posture/api'
import { useRequestCluster, useVulnView, useWorkloadVulns, type VulnWorkloadRow } from '@/pages/sovereign/posture/security/reads'
import { getResourceTree, type ResourceTreeNode } from './resource.api'

export interface SBOMTabProps {
  /** Sovereign id (deploymentId on chroot). */
  sovereignId: string
  /** Pod namespace. */
  namespace: string
  /** Pod name. */
  podName: string
}

/** The top owner of a resource: its first owner, then that owner's, up to one with none (a bare Pod is its own). */
function topOwner(n: ResourceTreeNode): ResourceTreeNode {
  let x = n
  for (let depth = 0; x.owners && x.owners.length > 0 && depth < 16; depth++) x = x.owners[0]
  return x
}

const SEVERITIES: Array<[keyof VulnWorkloadRow['counts'], string]> = [
  ['critical', 'Critical'],
  ['high', 'High'],
  ['medium', 'Medium'],
  ['low', 'Low'],
  ['unknown', 'Unknown'],
]

export function SBOMTab({ sovereignId, namespace, podName }: SBOMTabProps) {
  const tree = useQuery({
    queryKey: ['pod-top-owner', sovereignId, namespace, podName],
    queryFn: ({ signal }) => getResourceTree(sovereignId, 'pod', namespace, podName, signal),
    enabled: !!sovereignId && !!namespace && !!podName,
    staleTime: Infinity,
    retry: false,
  })
  const req = useRequestCluster(sovereignId)
  const owner = tree.data ? topOwner(tree.data) : null
  const wl = owner && req.cluster ? `${req.cluster}/${owner.ns || namespace}/${owner.kind}/${owner.name}` : ''
  const workload = useVulnView<VulnWorkloadRow>(sovereignId, wl ? { scope: 'workload', id: wl } : null, 'workloads')
  const row = workload.data?.items[0]
  const { images, vulns } = useWorkloadVulns(sovereignId, row?.scanned ? wl : '')
  const named = row ? `${row.subject.kind} ${row.subject.namespace}/${row.subject.name}` : owner ? `${owner.kind} ${owner.ns || namespace}/${owner.name}` : ''

  const blocked = tree.error
    ? `The workload this Pod belongs to is not known: ${tree.error instanceof Error ? tree.error.message : String(tree.error)}.`
    : req.error
      ? `The cluster the vulnerability route reads is not known: ${errorSentence(req.error)}`
      : workload.error instanceof PostureError && workload.error.code === 'scope-not-found'
        ? `The workload ${named} is not a subject of the compliance model, so its vulnerabilities are not counted.`
        : workload.error
          ? errorSentence(workload.error)
          : workload.data && !row
            ? `The vulnerability route lists no workload ${named}.`
            : ''

  return (
    <div data-testid="sbom-tab-panel" className="space-y-4 p-2">
      <header className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg-2)] p-3">
        <h2 className="text-base font-semibold text-[var(--color-text-strong)]">
          Vulnerabilities — <code className="font-mono">{namespace}/{podName}</code>
        </h2>
        <p className="mt-0.5 text-[11px] text-[var(--color-text-dim)]" data-testid="sbom-tab-subtitle">
          {named && req.cluster
            ? `Of the workload ${named}, which this Pod belongs to, read from the cluster ${req.cluster}: the vulnerability route reads that cluster only.`
            : 'Reading the workload this Pod belongs to…'}
        </p>
      </header>

      {blocked ? (
        <p data-testid="sbom-tab-error" className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg-2)] p-3 text-xs text-[var(--color-text-dim)]">{blocked}</p>
      ) : !row ? (
        <p className="text-xs text-[var(--color-text-dim)]">Reading the vulnerabilities…</p>
      ) : !row.scanned ? (
        <p data-testid="sbom-tab-not-scanned" className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg-2)] p-3 text-xs text-[var(--color-text-dim)]">
          n/a — not scanned: no report of the scanner names {named}, so this Pod has no vulnerability count.
        </p>
      ) : (
        <>
          <div data-testid="sbom-tab-totals" className="flex flex-wrap gap-2 text-xs">
            {SEVERITIES.map(([k, label]) => (
              <span key={k} data-testid={`sbom-tab-totals-${k}`} className="rounded-md border border-[var(--color-border)] px-2 py-0.5">
                {label} {row.counts[k]}
              </span>
            ))}
            <span data-testid="sbom-tab-totals-fixable" className="rounded-md border border-[var(--color-border)] px-2 py-0.5">Fixable {row.fixable}</span>
            <span data-testid="sbom-tab-totals-overdue" className="rounded-md border border-[var(--color-border)] px-2 py-0.5">Past deadline {row.overdue}</span>
          </div>
          <section>
            <h3 className="mb-1 text-sm font-medium text-[var(--color-text-strong)]">Images</h3>
            {images.error ? (
              <p data-testid="sbom-tab-images-error" className="text-xs">{errorSentence(images.error)}</p>
            ) : !images.data ? (
              <p className="text-xs">Reading the images…</p>
            ) : images.data.items.length === 0 ? (
              <p data-testid="sbom-tab-images-none" className="text-xs">No image of this workload has a vulnerability.</p>
            ) : (
              <table data-testid="sbom-tab-images" className="w-full text-[11px]">
                <thead>
                  <tr className="text-left text-[var(--color-text-dim)]">
                    <th>Image</th>
                    <th>Critical</th>
                    <th>High</th>
                    <th>Fixable</th>
                    <th>Past deadline</th>
                  </tr>
                </thead>
                <tbody>
                  {images.data.items.map((i) => (
                    <tr key={`${i.image}@${i.digest}`} data-testid="sbom-tab-image">
                      <td className="font-mono">{i.image}</td>
                      <td>{i.counts.critical}</td>
                      <td>{i.counts.high}</td>
                      <td>{i.fixable}</td>
                      <td>{i.overdue}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </section>
          <section>
            <h3 className="mb-1 text-sm font-medium text-[var(--color-text-strong)]">Vulnerabilities</h3>
            {vulns.error ? (
              <p data-testid="sbom-tab-vulns-error" className="text-xs">{errorSentence(vulns.error)}</p>
            ) : !vulns.data ? (
              <p className="text-xs">Reading the vulnerabilities…</p>
            ) : vulns.data.items.length === 0 ? (
              <p data-testid="sbom-tab-vulns-none" className="text-xs">No vulnerability in the images of this workload.</p>
            ) : (
              <table data-testid="sbom-tab-vulns" className="w-full text-[11px]">
                <thead>
                  <tr className="text-left text-[var(--color-text-dim)]">
                    <th>Identifier</th>
                    <th>Severity</th>
                    <th>Fixed version</th>
                    <th>Published</th>
                    <th>Past deadline</th>
                  </tr>
                </thead>
                <tbody>
                  {vulns.data.items.map((v) => (
                    <tr key={`${v.severity}|${v.id}`} data-testid="sbom-tab-vuln">
                      <td>{v.id}</td>
                      <td>{v.severity}</td>
                      <td>{v.fixedVersion || 'none'}</td>
                      <td>{v.publishedDate || 'not known'}</td>
                      <td>{v.overdue > 0 ? 'yes' : 'no'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </section>
        </>
      )}
      <p data-testid="sbom-tab-no-bom" className="text-[11px] text-[var(--color-text-dim)]">
        The bill of materials of the images is not shown: no route of the API serves it.
      </p>
      {wl ? (
        <Link to="/posture/security/vulnerabilities" search={{ wl } as never} data-testid="sbom-tab-posture" className="inline-block text-xs">
          Open in Security › Vulnerabilities →
        </Link>
      ) : null}
    </div>
  )
}
