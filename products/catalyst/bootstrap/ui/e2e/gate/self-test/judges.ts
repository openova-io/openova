/**
 * e2e/gate/self-test/judges.ts — the judges of the regression rows (applications, operations and organizations
 * judge.ts, FND-659): each accepts the shape an installation of today has and refuses the same shape with a fault in
 * it. The shapes are the ones the charts and controllers of this repository make. Run by run.sh; exits 1 on a wrong
 * answer.
 */

import { readFileSync } from 'node:fs'
import { agentHomeFaults, chartRegistry, cloudRegions, isNodeRegionOf, isPlatformImage, registryLogin, tokenAddress, type AgentPod } from '../applications/judge.ts'
import { admittedNamespaces, cloudSweepKeys, continuumFaults, helmReleaseName, isGovernedContinuum, releasesOf } from '../operations/judge.ts'
import { orgNamespaceFaults, showsBannedWord } from '../organizations/judge.ts'

const wrong: string[] = []
const is = (what: string, got: unknown, want: unknown) => {
  if (JSON.stringify(got) !== JSON.stringify(want)) wrong.push(`${what}: ${JSON.stringify(got)}, not ${JSON.stringify(want)}`)
}

// M4: the public registry, the proxy project of a Sovereign's own registry, and no other registry. The names are data
// that no Pod is started from; a name in a source of the gate is an image the release has to carry
// (tools/guards/internal/gateimages).
interface ImageCase { what: string; ref: string; platform: boolean }
const images = JSON.parse(readFileSync(new URL('./testdata/images.json', import.meta.url), 'utf8')) as ImageCase[]
is('the image cases of both answers', [true, false].map((p) => images.filter((i) => i.platform === p).length), [3, 2])
for (const i of images) is(i.what, isPlatformImage(i.ref), i.platform)

// R19: the agent's home.
const agent = (): AgentPod => ({
  spec: {
    containers: [{ name: 'chepherd', env: [{ name: 'CHEPHERD_DEFAULT_MODEL' }], volumeMounts: [{ name: 'state', mountPath: '/home/chepherd/.claude' }] }],
    volumes: [{ name: 'state', persistentVolumeClaim: { claimName: 'state-agenity-0' } }],
  },
  status: { initContainerStatuses: [{ name: 'workspace-home', state: { terminated: { exitCode: 0 } } }, { name: 'tool-identity-init', state: { terminated: { exitCode: 0 } } }] },
})
is('a prepared home', agentHomeFaults(agent()), [])
const seeded = agent()
seeded.spec?.containers?.[0].env?.push({ name: 'ANTHROPIC_API_KEY' })
is('a seeded credential', agentHomeFaults(seeded), ['container chepherd is handed ANTHROPIC_API_KEY'])
const lost = agent()
if (lost.spec) lost.spec.volumes = [{ name: 'state' }]
is('a home that is lost with the Pod', agentHomeFaults(lost), ['~/.claude is not on a persistent volume'])
const broken = agent()
if (broken.status) broken.status.initContainerStatuses = [{ name: 'tool-identity-init', state: { terminated: { exitCode: 1 } } }]
is('a failed init container', agentHomeFaults(broken), ['no init container workspace-home', 'init container tool-identity-init ended with 1'])

// G6: the region list in its three forms, and the canonical name of a node's region.
is('regions as objects', cloudRegions('[{"cloudRegion":"eu-west-1"},{"cloudRegion":"eu-central-1"}]'), ['eu-west-1', 'eu-central-1'])
is('regions as names, quoted once more', cloudRegions(JSON.stringify('["eu-west-1"]')), ['eu-west-1'])
is('no regions', cloudRegions(''), [])
is('the node of a region', isNodeRegionOf('aws-eu-west-1-rtz-prod', 'eu-west-1'), true)
is('the node of another region', isNodeRegionOf('aws-eu-west-1-rtz-prod', 'west-1'), false)
is('a region that only begins alike', isNodeRegionOf('aws-eu-west-12-rtz-prod', 'eu-west-1'), false)

// R21: where the charts are and how the registry wants to be asked.
is('the chart registry', chartRegistry('oci://registry.t10.omani.works/openova-io/'), { host: 'registry.t10.omani.works', path: 'openova-io' })
is('a source that is no registry', chartRegistry('https://charts.example.org'), null)
const basic = Buffer.from('robot:word').toString('base64')
is('a login as one value', registryLogin(JSON.stringify({ auths: { 'https://ghcr.io': { auth: basic } } }), 'ghcr.io'), basic)
is('a login as name and password', registryLogin(JSON.stringify({ auths: { 'ghcr.io': { username: 'robot', password: 'word' } } }), 'ghcr.io'), basic)
is('no login for the host', registryLogin(JSON.stringify({ auths: { 'ghcr.io': { auth: basic } } }), 'registry.t10.omani.works'), '')
is('the token address', tokenAddress('Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:openova-io/bp-x:pull"'),
  'https://ghcr.io/token?service=ghcr.io&scope=repository%3Aopenova-io%2Fbp-x%3Apull')
is('no token address of a basic registry', tokenAddress('Basic realm="registry"'), '')
is('no login sent in the clear', tokenAddress('Bearer realm="http://ghcr.io/token",service="ghcr.io"'), '')

// 108: the release of an Application.
const hr = (name: string, spec: Record<string, unknown>, labels: Record<string, string> = {}, namespace = 'acme') => ({ metadata: { name, namespace, labels }, spec })
is('a release by its own name', helmReleaseName(hr('blog-rtz-a', {})), 'blog-rtz-a')
is('a release with a target namespace', helmReleaseName(hr('blog', { targetNamespace: 'acme-prod' })), 'acme-prod-blog')
is('a release that names itself', helmReleaseName(hr('bp-x', { releaseName: 'x', targetNamespace: 'y' })), 'x')
const long = helmReleaseName(hr('a'.repeat(60), {}))
is('a long release name', [long.length, long.startsWith(`${'a'.repeat(40)}-`), /-[0-9a-f]{12}$/.test(long)], [53, true, true])
const all = [hr('blog-rtz-a', {}, { 'catalyst.openova.io/app': 'blog' }), hr('blog-rtz-a', {}, { 'catalyst.openova.io/app': 'blog' }, 'other'), hr('shop-rtz-a', {}, { 'catalyst.openova.io/app': 'shop' }),
  hr('bp-postgres-shared', { releaseName: 'shared-pg', targetNamespace: 'shared-data' }, {}, 'flux-system')]
is('the releases of an Application', releasesOf({ metadata: { name: 'blog', namespace: 'acme' } }, all), [{ release: 'blog-rtz-a', namespace: 'acme' }])
is('the release an Application adopted', releasesOf({ metadata: { name: 'shared-pg', namespace: 'shared-data' }, spec: { helmRelease: { name: 'bp-postgres-shared', namespace: 'flux-system' } } }, all), [{ release: 'shared-pg', namespace: 'shared-data' }])

// G3: a Continuum as the application-controller writes it.
const [ra, rb] = ['aws-eu-west-1-rtz-prod', 'hz-fsn-rtz-prod']
const cont = (spec: object, status: object) => ({ metadata: { name: 'dr-shared-pg', namespace: 'shared-data' }, spec: { regions: [ra, rb], desiredPrimaryRegion: ra, transition: { repo: { name: 'sovereign-regions' } }, ...spec }, status: { phase: 'Healthy', converged: true, ...status } })
is('a Healthy Continuum', continuumFaults(cont({}, {})), [])
is('a Continuum without a standby', continuumFaults(cont({ regions: [ra] }, {})), [`spec.regions names no standby (${ra})`])
is('a primary outside the regions', continuumFaults(cont({ desiredPrimaryRegion: 'x' }, {})), ['the desired primary "x" is none of its regions'])
is('a Continuum that moves', continuumFaults(cont({}, { phase: 'Transitioning', converged: false })), ['phase Transitioning', 'not converged'])
is('a governed Continuum', isGovernedContinuum(cont({}, {})), true)
is('a Continuum that is only reported', isGovernedContinuum(cont({ transition: undefined }, {})), false)

// R7: the rules of platform/network-policies/chart/templates/allow/gitea.yaml, as the API server returns them.
const ns = (name: string, more = {}) => ({ matchLabels: { 'k8s:io.kubernetes.pod.namespace': name, ...more } })
const on = (port: string) => [{ ports: [{ port, protocol: 'TCP' }] }]
const gitea = { metadata: { namespace: 'gitea' }, spec: { ingress: [
  { fromEntities: ['ingress', 'host', 'remote-node'], toPorts: on('3000') },
  { fromEndpoints: [ns('flux-system'), ns('org-services')], toPorts: on('3000') },
  { fromEndpoints: [ns('crossplane-system', { 'k8s:pkg.crossplane.io/provider': 'provider-opentofu' })], toPorts: on('3000') },
  { fromEndpoints: [{ ...ns('catalyst-system'), matchExpressions: [{ key: 'k8s:io.cilium.k8s.policy.cluster', operator: 'Exists' }] }], toPorts: on('3000') },
  { fromEndpoints: [ns('cnpg-system')], toPorts: on('8000') },
] } }
is('who may dial gitea on 3000', [...admittedNamespaces([gitea], '3000')], ['flux-system', 'org-services', 'catalyst-system'])
is('the whole cluster', [...admittedNamespaces([{ metadata: { namespace: 'gitea' }, spec: { ingress: [{ fromEntities: ['cluster'] }] } }], '3000')], ['*'])

// R1, G4, G5, 228: a pass that swept a cloud, and one of a catalyst-api without that cloud's credentials.
const pass = { destructive: false, reaped: 0, orphanKubeconfigsDeleted: 0, orphanTofuWorkdirsDeleted: 0 }
is('a pass without a cloud sweep', cloudSweepKeys(pass), [])
is('a log-only pass', cloudSweepKeys({ ...pass, orphanVPCsWouldReap: 0 }), ['orphanVPCsWouldReap'])
is('a deleting pass', cloudSweepKeys({ ...pass, orphanVPCsDeleted: 2 }), ['orphanVPCsDeleted'])

// 106: the namespaces of two Organizations, one of which runs in both regions.
const own = (organization: string, name = organization) => ({ name, organization })
is('namespaces in order', orgNamespaceFaults(['acme', 'beta'], [own('acme'), own('beta')], [own('acme')]), [])
is('a missing namespace', orgNamespaceFaults(['acme', 'beta'], [own('acme')], []), ['region a: 0 namespaces of beta'])
is('two namespaces in the other region', orgNamespaceFaults(['acme'], [own('acme')], [own('acme'), own('acme', 'acme-2')]), ['region b: 2 namespaces of acme'])
is('orphans', orgNamespaceFaults(['acme'], [own('acme'), own('gone')], [own('gone')]), ['region a: gone belongs to no Organization', 'region b: gone belongs to no Organization'])

// 214: what the scan catches between two quotes of the bundle, and what a User would read.
const banned = /\b(tenants?|SMEs?)\b/i
const code = ['/v1/tenant/discover?host=${encodeURIComponent(e)}', 'X-Tenant-Host', '/bss/tenants', ',Lt=/^catalyst-tenant-(.+)-intent$/;function Rt(e){let t=e.metadata??{};return Lt.test(t.name??',
  ']),ome=/^\\/(cloud|infrastructure)(\\/|$)/;function sme(e,t=', '}function cme({sovereignFQDN:e}){let t=nr({select:e=>e.location.pathname}),n=sme(t,', ')}function Fg(e,t,n){return(r,i)=>{t(r)}}function Sme(e,t){return t.kind===',
  ',kinds:dme,reduce:(e,t)=>{let n=Sme(e,t);return n===void 0&&', ',"X-Tenant-Host":typeof window<', ';function k4(){return{"X-Tenant-Host":typeof window<', '),orgs:Number(e?.tenants??0),mrrCents:Number(']
for (const s of code) is(`code of the bundle ${s}`, showsBannedWord(s, banned), false)
for (const s of ['SME Tenants', 'Tenants', 'SME', 'Create a tenant', 'Tenant ${e.name} created', 'No tenants yet.', 'Delete this tenant; it cannot be undone', 'Your tenant (acme) is ready']) is(`text ${s}`, showsBannedWord(s, banned), true)
is('text without a banned word', showsBannedWord('Create an Organization', banned), false)

if (wrong.length > 0) {
  console.error(wrong.join('\n'))
  process.exit(1)
}
