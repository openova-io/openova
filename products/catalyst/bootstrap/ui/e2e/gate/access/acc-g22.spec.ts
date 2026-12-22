// Gate check ACC-G22, the graphical database tool (ACC-213), in the primary region and a namespace of its own. The
// PostgreSQL instance of the fixture of ACC-G08 (tests/acceptance/sovereign/fixtures/access/db-target.yaml) binds
// its database app to OpenBao in modes ro and rw; the check's own target of kind database names the tool desktop.
// The target is Ready; a session under a grant for ro, opened from /connect, connects over VNC and shows the
// graphical client (pgweb in a kiosk browser), which is logged in to the instance as an OpenBao user that is a member
// of app_ro and not of app_rw, under the session's application name, and serves its page to the browser logged in
// (pgweb's answer 200 to the page's request for /api/objects, in the tool's log). The container tool runs the desktop image,
// holds no credential and mounts the session's /tmp alone; the credentials are mounted, read-only, into db-proxy
// alone; the session's own policy reaches the instance on 5432 and nothing through the exec gateway. The end closes
// the session and removes its pod.
//
// What a pass needs beyond this story: the desktop image published by the build of the session agent on main (its
// digest set as images.toolDbDesktop of the chart bp-guacamole, ACCESS_IMAGE_TOOL_DB_DESKTOP of the controller).
// Without that digest a session to a target that names the tool desktop fails at plan time ("the images of the
// database proxy and of the desktop client are not set") and never connects.

import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { test, expect, consoleURL, openHost } from '../fixtures.ts'
import { apply, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only
const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../../../../../..')
const FIXTURE = join(REPO_ROOT, 'tests/acceptance/sovereign/fixtures/access/db-target.yaml')
const CHART = join(REPO_ROOT, 'platform/postgres/chart/Chart.yaml')
const FLUX = '--as=system:serviceaccount:flux-system:kustomize-controller'
const CLUSTER = 'acc-g08-pg' // the instance of the fixture
const MOUNT = '/var/run/secrets/openova' // where the CSI driver mounts a session's credentials (kinds.MountDir)

/** As much of a container of the session pod as the check reads. */
interface Container {
  name: string
  image?: string
  command?: string[]
  env?: Array<{ name: string; value?: string; valueFrom?: unknown }>
  envFrom?: unknown[]
  volumeMounts?: Array<{ name: string; mountPath: string; readOnly?: boolean }>
}

test('ACC-G22 A graphical database tool: a target of kind database that names the tool desktop is Ready, a session under a grant for ro connects over VNC to the graphical client, which is logged in as an OpenBao user of app_ro alone under the session\'s application name, its tool container runs the desktop image, holds no credential and mounts the session\'s /tmp alone, its policy reaches the instance on 5432 alone, and the end closes it and removes its pod', async ({ page }) => {
  test.setTimeout(20 * 60_000)
  const run = `g22${Date.now().toString(36)}`
  const ns = `acc-g22-${run}`
  const version = /^version:\s*(\S+)\s*$/m.exec(readFileSync(CHART, 'utf8'))?.[1]
  expect(version, 'the version of bp-postgres in platform/postgres/chart/Chart.yaml').toMatch(/^\d+\.\d+\.\d+$/)
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const file = join(mkdtempSync(join(tmpdir(), 'acc-g22-')), 'db-target.yaml')
  const vars: Record<string, string> = { NAMESPACE: ns, PG_VERSION: version ?? '' }
  writeFileSync(file, readFileSync(FIXTURE, 'utf8').replace(/\$\{([A-Z_]+)\}/g, (_, k: string) => {
    if (!(k in vars)) throw new Error(`the fixture names \${${k}}, which the check does not fill in`)
    return vars[k] ?? ''
  }))
  const at = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const target = { apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessTarget',
    metadata: { name: 'g22-db', namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g22' } }, spec: {
      kind: 'database', displayName: 'Gate check ACC-G22',
      database: { engine: 'postgresql', cluster: CLUSTER, database: 'app', modes: ['ro', 'rw'], tools: ['desktop'] },
      policy: { approval: { required: true, count: 1 }, maxDuration: '55m' } } }
  const grant = { apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant',
    metadata: { name: 'g22', namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g22' } }, spec: {
      targetRef: { name: 'g22-db' }, subject: { email: (me.email ?? '').toLowerCase() }, account: 'ro',
      reason: 'Gate check ACC-G22, a graphical database tool', window: { notBefore: at(-1), notAfter: at(30) },
      approvals: [{ by: 'acc-g22-approver@example.org', at: at(-1) }] } }
  const jsonpath = async (kind: string, name: string, path: string) =>
    (await kubectl(REGION, ['-n', ns, 'get', kind, name, '-o', `jsonpath={${path}}`])).trim()
  const superuser = async (sql: string) =>
    (await kubectl(REGION, ['-n', ns, 'exec', `${CLUSTER}-1`, '-c', 'postgres', '--', 'psql', '-d', 'app', '-tAX', '-c', sql])).trim()
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    // The tier from which OpenBao is reached on 8200 and to which it sends on 5432 (platform/network-policies).
    await kubectl(REGION, [FLUX, 'label', 'namespace', ns, 'openova.io/tier=org'])
    await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g22', '-l', 'acc-g08/part=database', '-f', file])
    await expect.poll(async () => [
      await jsonpath('helmrelease', CLUSTER, '.status.conditions[?(@.type=="Ready")].status'),
      await jsonpath('clusters.postgresql.cnpg.io', CLUSTER, '.status.readyInstances'),
      (await kubectl(REGION, ['-n', ns, 'get', 'jobs', '-l', `secrets.openova.io/db-cluster=${CLUSTER}`, '-o', 'jsonpath={.items[*].status.succeeded}'])).trim(),
    ], { message: 'the release Ready, its one instance ready and its OpenBao binder done', timeout: 600_000 }).toEqual(['True', '1', '1'])
    await apply(REGION, [target], true)
    await expect.poll(async () => (await read(REGION, 'accesstarget', 'g22-db', ns))?.status?.conditions?.find((c) => c.type === 'Ready')?.status,
      { message: 'the target that names the tool desktop, Ready', timeout: 120_000 }).toBe('True')
    await apply(REGION, [grant], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g22', ns))?.status?.phase, { message: 'the grant for ro', timeout: 60_000 }).toBe('Active')

    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g22`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 240_000 })
    await expect(gate.locator('#display canvas').first(), 'the display of the session').toBeVisible()
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0] ?? ''
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? ''
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    expect((await read(REGION, 'accesssession', name, ns))?.status?.phase, 'the session, connected').toBe('Active')
    // The graphical client is logged in: the instance sees a backend under the session's application name, as a user
    // OpenBao made (v-…, or dbe-… on a Sovereign of several regions), a member of app_ro and not of app_rw.
    await expect.poll(async () => superuser("select usename || '|' || pg_has_role(usename, 'app_ro', 'member') || '|' || " +
      "pg_has_role(usename, 'app_rw', 'member') from pg_stat_activity " +
      `where application_name = 'access-${uid}' and backend_type = 'client backend' limit 1`),
    { message: 'the backend of the graphical client (pg_stat_activity of the instance)', timeout: 120_000 }).toMatch(/^(v|dbe)-[^|\n]+\|true\|false$/)
    // pgweb holds that backend from its start, whether or not a page is shown: the browser shows pgweb's page logged
    // in when pgweb answers it 200 for /api/objects, which the page asks for only once pgweb reports its connection.
    // pgweb logs each request (not its static files) to the tool container's log; access-db-desktop checks pgweb by
    // a TCP connection alone, so the request is the browser's.
    await expect.poll(async () => kubectl(REGION, ['-n', ns, 'logs', `access-${uid}`, '-c', 'tool']),
      { message: "pgweb's page, served to the browser logged in (the tool container's log)", timeout: 120_000 })
      .toMatch(/msg=http_request .*method=GET path=\/api\/objects .*status=200/)

    // The session pod: the graphical client runs in the container tool from the desktop image, holds no credential
    // and mounts the session's /tmp alone; the credentials are mounted, read-only, into db-proxy alone.
    const pod = (await read(REGION, 'pod', `access-${uid}`, ns)) as unknown as { spec?: { containers?: Container[] } } | null
    const containers = pod?.spec?.containers ?? []
    expect(containers.map((c) => c.name).sort(), 'the containers of the session pod').toEqual(['agent', 'db-proxy', 'guacd', 'tool'])
    const tool = containers.find((c) => c.name === 'tool')
    const proxy = containers.find((c) => c.name === 'db-proxy')
    expect(tool?.image, 'the image of the tool').toMatch(/\/access-tool-db-desktop@sha256:[0-9a-f]{64}$/)
    expect(tool?.command, 'the command of the tool').toEqual(['/usr/bin/xinit'])
    expect((tool?.env ?? []).filter((e) => e.valueFrom !== undefined || /PASS/i.test(e.name)).map((e) => e.name),
      'variables of the tool from a Secret or named for a password').toEqual([])
    expect(tool?.envFrom ?? [], 'variables of the tool from a Secret or a ConfigMap').toEqual([])
    expect(tool?.volumeMounts, "the mounts of the tool: the session's /tmp alone").toEqual([{ name: 'tmp', mountPath: '/tmp' }])
    expect((proxy?.volumeMounts ?? []).filter((m) => m.mountPath === MOUNT).map((m) => m.readOnly),
      'the credentials, mounted read-only into db-proxy').toEqual([true])
    // The session's own policy: the controller's port 8081 and the instance's pods on 5432; no exec gateway, the
    // display is VNC from the tool over loopback.
    const policy = (await read(REGION, 'ciliumnetworkpolicy', `access-${uid}`, ns)) as unknown as { spec?: unknown } | null
    expect(policy?.spec, "the session's own policy, written by the controller").toEqual({
      endpointSelector: { matchLabels: { 'access.openova.io/session-uid': uid } },
      egress: [
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': 'guacamole', 'app.kubernetes.io/name': 'access-controller' } }],
          toPorts: [{ ports: [{ port: '8081', protocol: 'TCP' }] }] },
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': ns, 'cnpg.io/cluster': CLUSTER } }],
          toPorts: [{ ports: [{ port: '5432', protocol: 'TCP' }] }] },
      ] })
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status, { message: 'the session', timeout: 60_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'user' })
    await expect.poll(async () => read(REGION, 'pod', `access-${uid}`, ns), { message: 'the session pod', timeout: 60_000 }).toBeNull()
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
