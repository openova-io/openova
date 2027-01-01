// Gate check FND-G20 (FND-162): the applications an Organization runs, reached on their own hosts, and the
// hand-over landing. One test per ledger row; the title is the row id and its clause.
import { test, expect, consoleURL } from '../fixtures.ts'
import { fqdn } from '../env.ts'
import { createSign, randomUUID } from 'node:crypto'
import { promises as dns } from 'node:dns'
import { arr, field, kube, list, str, type Obj } from './lib.ts'

/**
 * A hand-over URL of this Sovereign for its owner. The token has the claims of handoverjwt.MintToken and is
 * signed with the Sovereign's own signer, which /auth/handover accepts besides the parent's key (#4101); the
 * gate workflow mints the run's sessions with the same signer. The issuer is the one catalyst-api stamps
 * (handoverjwt/signer.go, OwnIssuer: https://console.<SOVEREIGN_FQDN> unless CATALYST_HANDOVER_JWT_ISSUER names another),
 * the owner the one it elevates (sovereign-fqdn orgEmail).
 */
async function ownerHandover(): Promise<{ url: string; owner: string }> {
  const deploy = JSON.parse(await kube('a', ['-n', 'catalyst-system', 'get', 'deploy', 'catalyst-api', '-o', 'json'])) as Obj
  const env = new Map(arr(deploy, 'spec.template.spec.containers').flatMap((c) => arr(c, 'env')).map((e) => [str(e, 'name'), str(e, 'value')]))
  const issuer = env.get('CATALYST_HANDOVER_JWT_ISSUER') || `https://console.${fqdn()}`
  const signer = env.get('CATALYST_HANDOVER_SIGNER_PATH') ?? ''
  expect(signer, 'catalyst-api names its hand-over signer (CATALYST_HANDOVER_SIGNER_PATH)').toMatch(/^\//)
  const cm = JSON.parse(await kube('a', ['-n', 'catalyst-system', 'get', 'configmap', 'sovereign-fqdn', '-o', 'json'])) as Obj
  const owner = str(cm, 'data.orgEmail').trim()
  expect(owner, 'the owner of the Sovereign (ConfigMap catalyst-system/sovereign-fqdn, key orgEmail)').toMatch(/^[^@\s]+@[^@\s]+$/)
  const key = await kube('a', ['-n', 'catalyst-system', 'exec', 'deploy/catalyst-api', '--', 'cat', signer])
  const now = Math.floor(Date.now() / 1000)
  const part = (v: object) => Buffer.from(JSON.stringify(v)).toString('base64url')
  const signed = `${part({ alg: 'RS256', typ: 'JWT' })}.${part({
    iss: issuer, sub: owner, aud: [new URL(consoleURL('/')).origin], iat: now, exp: now + 300, jti: randomUUID(),
    email: owner, email_verified: true, sovereign_fqdn: fqdn(), deployment_id: str(cm, 'data.selfDeploymentId'), role: 'sovereign-admin',
  })}`
  const token = `${signed}.${createSign('RSA-SHA256').update(signed).sign(key, 'base64url')}`
  return { url: consoleURL(`/auth/handover?token=${encodeURIComponent(token)}`), owner }
}

/** The HelmReleases of Organizations whose name matches, with their namespace. */
async function orgReleases(match: RegExp): Promise<Obj[]> {
  return (await list('a', 'helmreleases.helm.toolkit.fluxcd.io')).filter((h) => match.test(h.metadata.name) && !['flux-system', 'catalyst', 'catalyst-system'].includes(h.metadata.namespace ?? ''))
}

async function hostsIn(ns: string, match: RegExp): Promise<{ host: string; route: Obj }[]> {
  return (await list('a', 'httproutes.gateway.networking.k8s.io', ns)).flatMap((r) => arr(r, 'spec.hostnames').map(String).filter((h) => match.test(h)).map((host) => ({ host, route: r })))
}

function podReady(p: Obj): boolean {
  return str(p, 'status.phase') === 'Running' && arr(p, 'status.containerStatuses').length > 0 && arr(p, 'status.containerStatuses').every((c) => (c as { ready?: boolean }).ready === true)
}

async function resolve(host: string): Promise<string[]> {
  return dns.resolve4(host).catch(() => [])
}

test('123 Handover URL lands on /dashboard already signed-in as the owner (avatar E), no login form', async ({ browser }) => {
  const { url, owner } = await ownerHandover()
  const ctx = await browser.newContext()
  try {
    const page = await ctx.newPage()
    await page.goto(url)
    await expect(page).toHaveURL(/\/dashboard(\?|$)/, { timeout: 60_000 })
    await expect(page.locator('input[type="password"], input[type="email"]')).toHaveCount(0)
    await expect(page.getByTestId('profile-menu-signin')).toHaveCount(0)
    await expect(page.getByTestId('profile-menu-avatar'), 'the avatar of the owner').toHaveText(owner.charAt(0).toUpperCase())
    await expect(page.getByTestId('profile-menu-avatar'), 'signed in as the owner').toHaveAttribute('title', owner)
  } finally {
    await ctx.close()
  }
})

test('233 On a fresh funnel Org, WordPress serves HTTP 200: its PostgreSQL cluster is healthy and every instance Running, the HTTPRoute parents the console gateway, the host resolves to the console-ELB EIP', async ({ request }) => {
  const hrs = await orgReleases(/wordpress/)
  expect(hrs.length, 'an Organization runs WordPress').toBeGreaterThan(0)
  const ns = hrs[0].metadata.namespace ?? ''
  // The chart makes a CNPG Cluster (platform/wordpress-tenant/chart/templates/cnpg-cluster.yaml) that asks for less than
  // its limit on purpose (values.yaml, resources of the database), so no quality-of-service class is asserted.
  const dbs = (await list('a', 'clusters.postgresql.cnpg.io', ns)).filter((c) => c.metadata.labels?.['catalyst.openova.io/blueprint'] === 'bp-wordpress-tenant')
  expect(dbs.length, 'the WordPress database cluster').toBeGreaterThan(0)
  for (const db of dbs) {
    expect(Number(field(db, 'spec.instances')), `${db.metadata.name}: instances`).toBeGreaterThan(0)
    expect(field(db, 'status.readyInstances'), `${db.metadata.name}: every instance is ready`).toBe(field(db, 'spec.instances'))
    const pods = (await list('a', 'pods', ns)).filter((p) => p.metadata.labels?.['cnpg.io/cluster'] === db.metadata.name && p.metadata.labels?.['cnpg.io/podRole'] === 'instance')
    expect(pods.length, `${db.metadata.name}: instance Pods`).toBeGreaterThan(0)
    expect(pods.filter((p) => !podReady(p)).map((p) => p.metadata.name), `${db.metadata.name}: instances not Running`).toEqual([])
  }
  const hosts = await hostsIn(ns, /^wordpress\./)
  expect(hosts.length, 'the WordPress HTTPRoute').toBeGreaterThan(0)
  const { host, route } = hosts[0]
  expect(arr(route, 'spec.parentRefs').map((p) => str(p, 'name')), 'the route parents the console gateway').toContain('cilium-gateway-console')
  const r = await request.get(`https://${host}/`)
  expect(r.status(), `https://${host}/`).toBe(200)
  const consoleIPs = await resolve(`console.${host.slice('wordpress.'.length)}`)
  const wpIPs = await resolve(host)
  expect(consoleIPs.length, 'the console host of the Org resolves').toBeGreaterThan(0)
  expect(wpIPs.filter((ip) => consoleIPs.includes(ip)), `${host} resolves to the console EIP ${consoleIPs.join(', ')}`).toEqual(wpIPs)
  expect(wpIPs.length).toBeGreaterThan(0)
})

test('234 On a funnel Org that provisioned Stalwart mail, mail.<slug>.<pool-tld>/ serves HTTP 200 (SnappyMail); the bp-stalwart-tenant pod Running; the webmail HTTPRoute present (no bare envoy 404)', async ({ request }) => {
  const hrs = await orgReleases(/stalwart/)
  expect(hrs.length, 'an Organization runs bp-stalwart-tenant').toBeGreaterThan(0)
  const ns = hrs[0].metadata.namespace ?? ''
  const pods = (await list('a', 'pods', ns)).filter((p) => /stalwart/.test(p.metadata.name))
  expect(pods.some(podReady), 'a Running bp-stalwart-tenant pod').toBe(true)
  const hosts = await hostsIn(ns, /^mail\./)
  expect(hosts.length, 'the webmail HTTPRoute').toBeGreaterThan(0)
  const r = await request.get(`https://${hosts[0].host}/`)
  expect(r.status(), `https://${hosts[0].host}/`).toBe(200)
  expect(await r.text(), 'the SnappyMail page').toMatch(/snappymail/i)
})
