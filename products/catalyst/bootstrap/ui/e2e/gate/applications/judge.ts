/**
 * e2e/gate/applications/judge.ts — how FND-G20 judges what it read (FND-659). Each function takes plain values and
 * names the file of the repository that decides the answer, so that a change there leads here. No import: the
 * self-test (self-test/judges.ts) runs them against recorded shapes without a cluster and without a browser.
 */

/**
 * True for an image of openova-io from the public registry, or from the registry the release names: a path below the
 * proxy project, and the platform's own images (openova-io/openova/...) under their own path
 * (products/agenity/chart/templates/_helpers.tpl, agenity.imageRef).
 */
export function isPlatformImage(image: string): boolean {
  return /^ghcr\.io\/openova-io\//.test(image) || /^[a-z0-9-]+(\.[a-z0-9-]+)+(:\d+)?\/(proxy-ghcr\/openova-io|openova-io\/openova)\//.test(image)
}

/** As much of the agent runtime's Pod as agentHomeFaults reads. */
export interface AgentPod {
  spec?: {
    initContainers?: Array<{ name: string }>
    containers?: Array<{ name: string; env?: Array<{ name: string }>; volumeMounts?: Array<{ name: string; mountPath: string }> }>
    volumes?: Array<{ name: string; persistentVolumeClaim?: { claimName: string } }>
  }
  status?: { initContainerStatuses?: Array<{ name: string; state?: { terminated?: { exitCode?: number } } }> }
}

/**
 * What keeps the agent's home from being prepared for the Organization's own sign-in
 * (products/agenity/chart/templates/statefulset.yaml): every init container ended with 0, workspace-home among them;
 * ~/.claude lies on a persistent volume; and no container is handed a model credential, because the agent signs in with
 * the Organization's own plan (ADR-0030, decisions M6 and M13).
 */
export function agentHomeFaults(pod: AgentPod): string[] {
  const out: string[] = []
  const done = new Map((pod.status?.initContainerStatuses ?? []).map((s) => [s.name, s.state?.terminated?.exitCode]))
  if (!done.has('workspace-home')) out.push('no init container workspace-home')
  for (const [name, code] of done) if (code !== 0) out.push(`init container ${name} ended with ${code ?? 'nothing yet'}`)
  const containers = pod.spec?.containers ?? []
  const home = containers.find((c) => c.name === 'chepherd')?.volumeMounts?.find((m) => m.mountPath.endsWith('/.claude'))
  const volume = (pod.spec?.volumes ?? []).find((v) => v.name === home?.name)
  if (!home) out.push('the container chepherd mounts no ~/.claude')
  else if (!volume?.persistentVolumeClaim) out.push('~/.claude is not on a persistent volume')
  for (const c of containers) {
    for (const e of c.env ?? []) if (/^(ANTHROPIC_(API_KEY|AUTH_TOKEN)|CLAUDE_CODE_OAUTH_TOKEN)$/.test(e.name)) out.push(`container ${c.name} is handed ${e.name}`)
  }
  return out
}

/**
 * The regions of the Sovereign, from the key regionsJson of the ConfigMap catalyst-system/sovereign-fqdn: a list of
 * {"cloudRegion"} or of names, once more quoted where the chart value arrived as a string
 * (core/controllers/pkg/regions/regions.go, Parse).
 */
export function cloudRegions(regionsJson: string): string[] {
  let v: unknown = regionsJson.trim() === '' ? [] : JSON.parse(regionsJson)
  if (typeof v === 'string') v = v.trim() === '' ? [] : JSON.parse(v)
  if (!Array.isArray(v)) return []
  return v.map((r) => (typeof r === 'string' ? r : String((r as { cloudRegion?: unknown } | null)?.cloudRegion ?? '')).trim()).filter((r) => r !== '')
}

/** True when a node label openova.io/region (<provider>-<cloud region>-<building block>-<environment>) is of the region. */
export function isNodeRegionOf(label: string, region: string): boolean {
  return label === region || new RegExp(`^[a-z0-9]+-${region.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}-[a-z0-9]+-[a-z0-9]+$`).test(label)
}

/** The registry host and the path below it of a HelmRepository url oci://<host>/<path>; null for any other form. */
export function chartRegistry(url: string): { host: string; path: string } | null {
  const m = /^oci:\/\/([^/]+)\/(.+?)\/*$/.exec(url)
  return m ? { host: m[1], path: m[2] } : null
}

/** The basic authorization a .dockerconfigjson holds for a registry host, or '' when it names none. */
export function registryLogin(dockerconfigjson: string, host: string): string {
  const auths = (JSON.parse(dockerconfigjson) as { auths?: Record<string, { auth?: string; username?: string; password?: string }> }).auths ?? {}
  const entry = Object.entries(auths).find(([k]) => k.replace(/^https?:\/\//, '').split('/')[0] === host)?.[1]
  if (!entry) return ''
  if (entry.auth) return entry.auth
  return entry.username ? Buffer.from(`${entry.username}:${entry.password ?? ''}`).toString('base64') : ''
}

/** The token address a registry names in WWW-Authenticate (Bearer realm, service, scope), or '' for another scheme. */
export function tokenAddress(challenge: string): string {
  if (!/^bearer\s/i.test(challenge)) return ''
  const part = (k: string) => new RegExp(`${k}="([^"]*)"`, 'i').exec(challenge)?.[1] ?? ''
  if (!part('realm').startsWith('https://')) return ''
  const u = new URL(part('realm'))
  for (const k of ['service', 'scope']) if (part(k) !== '') u.searchParams.set(k, part(k))
  return u.href
}
