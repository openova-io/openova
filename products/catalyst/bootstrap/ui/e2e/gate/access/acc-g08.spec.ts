// Gate check ACC-G08, a database session without a visible credential (ACC-132), in the primary region and a
// namespace of its own. A PostgreSQL instance of bp-postgres (tests/acceptance/sovereign/fixtures/access/db-target.yaml)
// binds its database app to OpenBao for the service account access-session, in modes ro and rw; its target of kind
// database offers ro and rw. The target is Ready with no OpenBao role and no finalizer; a grant for a mode the target
// does not offer is Invalid; a grant for ro, opened from /connect, runs the typed query as an OpenBao user that is a
// member of app_ro and not of app_rw, under the session's application name, while the tool container that runs psql
// holds no credential, mounts nothing and has no shell; the session's own policy lets it reach the instance on 5432
// and the exec gateway on 8443 alone; the end closes the session and removes its pod. The session's database user ends
// with the session: inside it the person sets the user's password, which logs in from elsewhere (the instance's own
// loopback) while the session lasts; after each close the check can produce, the person's end and the session pod
// deleted, the user and its connections are gone and that password is refused, because the controller revokes the
// session's OpenBao login and with it the lease of the user.

import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { test, expect, consoleURL, openHost, pressInCanvas, typeIntoCanvas } from '../fixtures.ts'
import { apply, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only (decision A21)
const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../../../../../..')
const FIXTURE = join(REPO_ROOT, 'tests/acceptance/sovereign/fixtures/access/db-target.yaml')
const CHART = join(REPO_ROOT, 'platform/postgres/chart/Chart.yaml')
const FLUX = '--as=system:serviceaccount:flux-system:kustomize-controller'
const CLUSTER = 'acc-g08-pg'
const MOUNT = '/var/run/secrets/openova' // where the CSI driver mounts a session's credentials (kinds.MountDir)

/** As much of a container of the session pod as the check reads. */
interface Container {
  name: string
  command?: string[]
  env?: Array<{ name: string; value?: string; valueFrom?: unknown }>
  envFrom?: unknown[]
  volumeMounts?: Array<{ name: string; mountPath: string; readOnly?: boolean }>
}

test('ACC-G08 A database session without a visible credential: the target of kind database is Ready with no OpenBao role, a grant for a mode it does not offer is Invalid, a session under a grant for ro runs the typed query as an OpenBao user of app_ro alone under its own application name, its tool container holds no credential, mounts nothing and has no shell, its policy reaches the instance on 5432 and the exec gateway on 8443 alone, and the end closes it and removes its pod; the database user, whose password the person set inside, is gone after the person ends a session and after a session pod is deleted, and that password is refused', async ({ page }) => {
  test.setTimeout(25 * 60_000)
  const run = `g08${Date.now().toString(36)}`
  const ns = `acc-g08-${run}`
  const marker = `acc-g08-${run}`
  const version = /^version:\s*(\S+)\s*$/m.exec(readFileSync(CHART, 'utf8'))?.[1]
  expect(version, 'the version of bp-postgres in platform/postgres/chart/Chart.yaml').toMatch(/^\d+\.\d+\.\d+$/)
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const file = join(mkdtempSync(join(tmpdir(), 'acc-g08-')), 'db-target.yaml')
  const vars: Record<string, string> = { NAMESPACE: ns, PG_VERSION: version ?? '' }
  writeFileSync(file, readFileSync(FIXTURE, 'utf8').replace(/\$\{([A-Z_]+)\}/g, (_, k: string) => {
    if (!(k in vars)) throw new Error(`the fixture names \${${k}}, which the check does not fill in`)
    return vars[k] ?? ''
  }))
  const at = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const grant = (name: string, account: string) => ({ apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant',
    metadata: { name, namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g08' } }, spec: {
      targetRef: { name: 'g08-db' }, subject: { email: (me.email ?? '').toLowerCase() }, account,
      reason: 'Gate check ACC-G08, a database session without a visible credential', window: { notBefore: at(-1), notAfter: at(45) },
      approvals: [{ by: 'acc-g08-approver@example.org', at: at(-1) }] } })
  const jsonpath = async (kind: string, name: string, path: string) =>
    (await kubectl(REGION, ['-n', ns, 'get', kind, name, '-o', `jsonpath={${path}}`])).trim()
  // The instance's own view, as its superuser over the local socket: the backends that run the marked query.
  const backends = async () => (await kubectl(REGION, ['-n', ns, 'exec', `${CLUSTER}-1`, '-c', 'postgres', '--',
    'psql', '-d', 'app', '-tAX', '-c',
    "select usename, pg_has_role(usename, 'app_ro', 'member'), pg_has_role(usename, 'app_rw', 'member'), application_name " +
    `from pg_stat_activity where query like '%${marker}%' and pid <> pg_backend_pid()`])).trim()
  const superuser = async (sql: string) =>
    (await kubectl(REGION, ['-n', ns, 'exec', `${CLUSTER}-1`, '-c', 'postgres', '--', 'psql', '-d', 'app', '-tAX', '-c', sql])).trim()
  // A login from elsewhere: as the session's user with a password, over TCP on the instance's own loopback.
  const elsewhere = (user: string, password: string, sql: string) => kubectl(REGION, ['-n', ns, 'exec', `${CLUSTER}-1`, '-c', 'postgres',
    '--', 'env', `PGPASSWORD=${password}`, 'PGAPPNAME=elsewhere', 'PGCONNECT_TIMEOUT=10',
    'psql', '-h', '127.0.0.1', '-U', user, '-d', 'app', '-tAX', '-c', sql])
  // Inside the session the person sets the user's password: SET ROLE NONE undoes the binder's ALTER ROLE ... SET role,
  // RESET ROLE brings it back. The password logs in from elsewhere while the session lasts.
  const setInside = async (uid: string, display: Parameters<typeof typeIntoCanvas>[0], password: string) => {
    await typeIntoCanvas(display, `set role none; alter role current_user password '${password}'; reset role;`)
    await pressInCanvas(display, 'Enter')
    let user = ''
    await expect.poll(async () => (user = await superuser('select usename from pg_stat_activity ' +
      `where application_name = 'access-${uid}' and backend_type = 'client backend'`)),
    { message: 'the user of the session (pg_stat_activity of the instance)', timeout: 60_000 }).toMatch(/^(v|dbe)-[^|\n]+$/)
    await expect.poll(async () => elsewhere(user, password, 'select current_user').then((o) => o.trim(), (e: Error) => e.message),
      { message: 'the password set inside the session, from elsewhere', timeout: 60_000 }).toBe(user)
    return { user, oid: await superuser(`select oid from pg_roles where rolname = '${user}'`) }
  }
  // After a close: the user and its connections are gone, and the password set inside is refused.
  const ended = async (kind: string, s: { user: string; oid: string }, password: string) => {
    await expect.poll(async () => superuser(`select (select count(*) from pg_roles where rolname = '${s.user}') || '/' || ` +
      `(select count(*) from pg_stat_activity where usesysid = ${s.oid})`),
    { message: `${kind}: the user and its connections (pg_roles/pg_stat_activity)`, timeout: 180_000 }).toBe('0/0')
    await expect(elsewhere(s.user, password, 'select 1'), `${kind}: the password set inside, after the close`)
      .rejects.toThrow(`password authentication failed for user "${s.user}"`)
  }
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    // The tier from which OpenBao is reached on 8200 and to which it sends on 5432 (platform/network-policies).
    await kubectl(REGION, [FLUX, 'label', 'namespace', ns, 'openova.io/tier=org'])
    await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g08', '-l', 'acc-g08/part=database', '-f', file])
    await expect.poll(async () => [
      await jsonpath('helmrelease', CLUSTER, '.status.conditions[?(@.type=="Ready")].status'),
      await jsonpath('clusters.postgresql.cnpg.io', CLUSTER, '.status.readyInstances'),
      (await kubectl(REGION, ['-n', ns, 'get', 'jobs', '-l', `secrets.openova.io/db-cluster=${CLUSTER}`, '-o', 'jsonpath={.items[*].status.succeeded}'])).trim(),
    ], { message: 'the release Ready, its one instance ready and its OpenBao binder done', timeout: 600_000 }).toEqual(['True', '1', '1'])
    await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g08', '-l', 'acc-g08/part=target', '-f', file])
    await expect.poll(async () => (await read(REGION, 'accesstarget', 'g08-db', ns))?.status?.conditions?.find((c) => c.type === 'Ready')?.status,
      { message: 'the target Ready', timeout: 120_000 }).toBe('True')
    expect(await jsonpath('accesstarget', 'g08-db', '.status.openbaoRole'), 'a target of kind database has no OpenBao role of its own').toBe('')
    expect(await jsonpath('accesstarget', 'g08-db', '.metadata.finalizers'), 'nor a finalizer').toBe('')
    await apply(REGION, [grant('g08-admin', 'admin')], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g08-admin', ns))?.status, { message: 'a grant for a mode the target does not offer', timeout: 60_000 })
      .toMatchObject({ phase: 'Invalid', reason: 'AccountNotAllowed' })
    await apply(REGION, [grant('g08', 'ro')], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g08', ns))?.status?.phase, { message: 'the grant for ro', timeout: 60_000 }).toBe('Active')
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g08`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0] ?? ''
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? ''
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    expect(await jsonpath('accesssession', name, '.spec.account'), 'the session mode, from the grant').toBe('ro')
    expect((await read(REGION, 'accesssession', name, ns))?.status?.phase, 'the session, connected').toBe('Active')
    const first = await setInside(uid, gate.locator('#display'), `${run}-end`)
    // A query that lasts two minutes, typed into psql: the instance sees it from one backend, logged in as a user
    // OpenBao made (v-…, or dbe-… on a Sovereign of several regions), a member of app_ro and not of app_rw, with the
    // application name of this session.
    await typeIntoCanvas(gate.locator('#display'), `select '${marker}' as marker, session_user, current_user, pg_sleep(120);`)
    await pressInCanvas(gate.locator('#display'), 'Enter')
    await expect.poll(backends, { message: 'the backend of the typed query (pg_stat_activity of the instance)', timeout: 60_000 })
      .toMatch(new RegExp(`^(v|dbe)-[^|\\n]+\\|t\\|f\\|access-${uid}$`))
    // The session pod: psql runs in the container tool, which holds no credential, mounts nothing and has no shell;
    // the credentials are mounted, read-only, into the container db-proxy alone.
    const pod = (await read(REGION, 'pod', `access-${uid}`, ns)) as unknown as { spec?: { containers?: Container[] } } | null
    const containers = pod?.spec?.containers ?? []
    const tool = containers.find((c) => c.name === 'tool')
    const proxy = containers.find((c) => c.name === 'db-proxy')
    expect(tool, 'the container tool of the session pod').toBeDefined()
    expect(proxy, 'the container db-proxy of the session pod').toBeDefined()
    const env = Object.fromEntries((tool?.env ?? []).map((e) => [e.name, e.value]))
    expect(env, 'psql reaches db-proxy over loopback as the fixed user session').toMatchObject({
      PGHOST: '127.0.0.1', PGPORT: '6432', PGUSER: 'session', PGDATABASE: 'app', PGAPPNAME: `access-${uid}` })
    expect((tool?.env ?? []).filter((e) => e.valueFrom !== undefined || /PASS/i.test(e.name)).map((e) => e.name),
      'variables of the tool from a Secret or named for a password').toEqual([])
    expect(tool?.envFrom ?? [], 'variables of the tool from a Secret or a ConfigMap').toEqual([])
    expect(tool?.volumeMounts ?? [], 'the mounts of the tool').toEqual([])
    expect((proxy?.volumeMounts ?? []).filter((m) => m.mountPath === MOUNT).map((m) => m.readOnly),
      'the credentials, mounted read-only into db-proxy').toEqual([true])
    expect(await kubectl(REGION, ['-n', ns, 'exec', `access-${uid}`, '-c', 'tool', '--', '/usr/bin/psql', '--version']),
      'psql in the container tool').toMatch(/^psql \(PostgreSQL\) \d+/)
    // No shell: the container runtime's own refusal of a missing /bin/sh (runc, under k3s), not any failure of exec.
    await expect(kubectl(REGION, ['-n', ns, 'exec', `access-${uid}`, '-c', 'tool', '--', '/bin/sh', '-c', 'true']),
      'a shell in the container tool').rejects.toThrow('exec: "/bin/sh": stat /bin/sh: no such file or directory')
    // The session's own policy, the whole object the controller wrote, read while the session is Active: its pod
    // alone, the controller's port 8081, the instance's pods in the target's namespace on 5432, and the exec gateway
    // through which guacd runs psql on 8443.
    const policy = (await read(REGION, 'ciliumnetworkpolicy', `access-${uid}`, ns)) as unknown as { spec?: unknown } | null
    expect(policy?.spec, "the session's own policy, written by the controller").toEqual({
      endpointSelector: { matchLabels: { 'access.openova.io/session-uid': uid } },
      egress: [
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': 'guacamole', 'app.kubernetes.io/name': 'access-controller' } }],
          toPorts: [{ ports: [{ port: '8081', protocol: 'TCP' }] }] },
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': ns, 'cnpg.io/cluster': CLUSTER } }],
          toPorts: [{ ports: [{ port: '5432', protocol: 'TCP' }] }] },
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': 'catalyst-system', 'app.kubernetes.io/instance': 'k8s-ws-proxy' } }],
          toPorts: [{ ports: [{ port: '8443', protocol: 'TCP' }] }] },
      ] })
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status, { message: 'the session', timeout: 60_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'user' })
    await expect.poll(async () => read(REGION, 'pod', `access-${uid}`, ns), { message: 'the session pod', timeout: 60_000 }).toBeNull()
    await ended("the person's end", first, `${run}-end`)
    // The other close the check can produce: a second session under the same grant, whose pod is deleted.
    const again = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g08`)
    await expect(again.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await again.locator('#accept').click()
    await expect(again.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    const others = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim()
      .split(' ').filter((n) => n !== '' && n !== name)
    expect(others, 'the second session of the namespace').toHaveLength(1)
    const name2 = others[0] ?? ''
    const uid2 = (await read(REGION, 'accesssession', name2, ns))?.metadata?.uid ?? ''
    expect(uid2, 'the second session UID').toMatch(/^[0-9a-f-]{36}$/)
    const second = await setInside(uid2, again.locator('#display'), `${run}-pod`)
    await kubectl(REGION, ['-n', ns, 'delete', 'pod', `access-${uid2}`, '--wait=false'])
    await expect.poll(async () => (await read(REGION, 'accesssession', name2, ns))?.status, { message: 'the session whose pod was deleted', timeout: 120_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'pod-failed' })
    await ended('the pod deleted', second, `${run}-pod`)
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
