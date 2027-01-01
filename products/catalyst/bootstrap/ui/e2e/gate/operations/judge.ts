/**
 * e2e/gate/operations/judge.ts — how FND-G21 judges what it read (FND-659). Each function takes plain values and
 * names the file of the repository that decides the answer, so that a change there leads here. It imports nothing of
 * the harness: the self-test (self-test/judges.ts) runs the functions against recorded shapes without a cluster.
 */

import { createHash } from 'node:crypto'

interface Named {
  metadata: { name: string; namespace?: string; labels?: Record<string, string> }
  spec?: Record<string, unknown>
  status?: Record<string, unknown>
}

const text = (v: unknown) => (typeof v === 'string' ? v : '')
const items = (v: unknown): Array<Record<string, unknown>> => (Array.isArray(v) ? (v as Array<Record<string, unknown>>) : [])

/**
 * The name Helm gives the release of a HelmRelease, which its Pods carry as app.kubernetes.io/instance and the treemap
 * shows as the block (core/controllers/application/internal/render/release_fence.go, HelmReleaseName).
 */
export function helmReleaseName(hr: Named): string {
  const target = text(hr.spec?.targetNamespace)
  const name = text(hr.spec?.releaseName) || (target ? `${target}-${hr.metadata.name}` : hr.metadata.name)
  return name.length <= 53 ? name : `${name.slice(0, 40)}-${createHash('sha256').update(name).digest('hex').slice(0, 12)}`
}

/**
 * The releases of an Application, as release name and the namespace of its Pods: the HelmReleases the
 * application-controller rendered for it, one per region and named <app>-rtz-<letter>, which carry its name as the label
 * catalyst.openova.io/app (core/controllers/application/internal/render/fanout.go), and the one it adopted
 * (spec.helmRelease).
 */
export function releasesOf(app: Named, helmReleases: Named[]): Array<{ release: string; namespace: string }> {
  const adopted = (app.spec?.helmRelease ?? {}) as { name?: string; namespace?: string }
  return helmReleases
    .filter((h) => (h.metadata.namespace === app.metadata.namespace && h.metadata.labels?.['catalyst.openova.io/app'] === app.metadata.name) ||
      (adopted.name !== undefined && h.metadata.name === adopted.name && h.metadata.namespace === adopted.namespace))
    .map((h) => ({ release: helmReleaseName(h), namespace: text(h.spec?.targetNamespace) || (h.metadata.namespace ?? '') }))
}

/**
 * What keeps a Continuum that is delivered from Git from protecting its Application
 * (products/continuum/chart/crds/continuum.yaml; the phases: core/controllers/continuum/internal/controller/controller.go,
 * phaseFor): a standby is a second region of spec.regions, and Healthy is the phase of a converged one only.
 */
export function continuumFaults(c: Named): string[] {
  const out: string[] = []
  const regions = Array.isArray(c.spec?.regions) ? c.spec.regions.map((r) => (typeof r === 'string' ? r : text((r as Record<string, unknown>).name))) : []
  if (new Set(regions).size < 2) out.push(`spec.regions names no standby (${regions.join(', ') || 'none'})`)
  const desired = text(c.spec?.desiredPrimaryRegion)
  if (!regions.includes(desired)) out.push(`the desired primary "${desired}" is none of its regions`)
  if (text(c.status?.phase) !== 'Healthy') out.push(`phase ${text(c.status?.phase) || 'unset'}`)
  if (c.status?.converged !== true) out.push('not converged')
  return out
}

/** True for a Continuum the controller acts on: spec.transition.repo names its Git source; one without is reported only. */
export function isGovernedContinuum(c: Named): boolean {
  const transition = (c.spec?.transition ?? {}) as Record<string, unknown>
  return transition.repo !== undefined && transition.repo !== null
}

/** The namespaces whose every Pod an ingress rule of the policies admits on a port ('*' for the whole cluster). */
export function admittedNamespaces(policies: Array<{ metadata: { namespace?: string }; spec?: unknown; specs?: unknown }>, port: string): Set<string> {
  const out = new Set<string>()
  for (const p of policies) {
    for (const spec of [p.spec, ...items(p.specs)].filter((s) => s !== undefined && s !== null) as Array<Record<string, unknown>>) {
      for (const rule of items(spec.ingress)) {
        const ports = items(rule.toPorts).flatMap((t) => items(t.ports).map((x) => String(x.port)))
        if (ports.length > 0 && !ports.includes(port) && !ports.includes('0')) continue
        for (const e of Array.isArray(rule.fromEntities) ? rule.fromEntities : []) if (e === 'cluster' || e === 'all') out.add('*')
        for (const ep of items(rule.fromEndpoints)) {
          const labels = Object.entries((ep.matchLabels ?? {}) as Record<string, string>).map(([k, v]) => [k.replace(/^(k8s|any)[:.]/, ''), v])
          // The key of the cluster says "of either region"; any other further condition admits a part of the namespace only.
          const part = items(ep.matchExpressions).some((x) => !text(x.key).endsWith('io.cilium.k8s.policy.cluster'))
          if (labels.length === 0 && !part) out.add(p.metadata.namespace ?? '')
          if (labels.length === 1 && labels[0][0] === 'io.kubernetes.pod.namespace' && !part) out.add(labels[0][1])
        }
      }
    }
  }
  return out
}

/** The janitor's own disk sweeps, which delete whenever they run; every other orphan… key is a cloud sweep's. */
const DISK_SWEEPS = ['orphanKubeconfigsDeleted', 'orphanTofuWorkdirsDeleted']

/**
 * The cloud sweeps a janitor pass reports, by key. A pass without one swept no cloud: a provider for which this
 * catalyst-api holds no credentials is skipped, and only a swept kind gets a key
 * (products/catalyst/bootstrap/api/internal/handler/janitor.go, cleanCloudOrphans).
 */
export function cloudSweepKeys(pass: Record<string, unknown>): string[] {
  return Object.keys(pass).filter((k) => /^orphan.+(WouldReap|Deleted)$/.test(k) && !DISK_SWEEPS.includes(k))
}
