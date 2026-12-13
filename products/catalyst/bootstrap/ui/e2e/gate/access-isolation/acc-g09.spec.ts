// Gate check ACC-G09, Organization isolation (ACC-133), on the two test Organizations of the network area's isolation
// journey (NET-G07): the check creates Organizations A and B through the console API, as that journey does, and in the
// tenant namespace of each applies one PostgreSQL instance of bp-postgres and a target of kind database
// (tests/acceptance/sovereign/fixtures/access/g09/db-target.yaml), whose recordings are reviewed by sovereign-viewers in
// A and by sovereign-admins in B. Four things hold. An identity whose tier is in A (an org-admin console session of A)
// sees no target, grant or session of B through the console API, not even a grant of B that names it as subject: every
// list answers 403 or no row naming B's namespace, target, session or session UID, every direct get 403 or 404, where
// the run's user, as a control, sees them, and the identity of A sees the target of A and its own grant in A, a grant
// that names it as subject. A grant in A that names the target of B is Invalid,
// TargetNotFound: a grant names a target of its own namespace alone. A member of the reviewer group of A, who replays
// A's recording, cannot read a manifest under org/<B>/: the recording of B refuses it, and a prefix of B is no way to
// A's or B's manifest. A session pod of A cannot reach the database of B: from an ephemeral container of the session
// pod, with the network area's dial image, the control and A's instance connect and B's instance times out (a refusal
// or an error is no proof of the barrier). The session pod of B is dialled the same way towards A. Every object the
// check applies carries the label acc-check: acc-g09 and is deleted at the end, with both Organizations.

import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import type { APIRequestContext, BrowserContext, Page } from '@playwright/test'
import { test, expect, consoleURL, hostURL, openHost, pressInCanvas, typeIntoCanvas } from '../fixtures.ts'
import { deleteOrg, mintSession, selfId, sessionContext, until, waitGone, whoami } from '../organizations/lib.ts'
import { apply, kubectl, read } from '../access/helpers.ts'

const REGION = 'a' // the access controller runs in the primary region only (decision A21)
const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../../../../../..')
const FIXTURE = join(REPO_ROOT, 'tests/acceptance/sovereign/fixtures/access/g09/db-target.yaml')
const CHART = join(REPO_ROOT, 'platform/postgres/chart/Chart.yaml')
const FLUX = '--as=system:serviceaccount:flux-system:kustomize-controller'
const CLUSTER = 'acc-g09-pg'
const LABEL = 'acc-check=acc-g09'
// The network area's dial image (tests/acceptance/sovereign/internal/suite/sec_probe.go, secProbeImage, the tag
// alpine:3.20), pinned to the digest of alpine:3.20 that core/controllers/access/Containerfile names.
const DIAL_IMAGE = 'harbor.openova.io/proxy-dockerhub/library/alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc'
// The control of every dial: the cluster's DNS service, which every pod reaches.
const CONTROL = ['kube-dns.kube-system.svc.cluster.local', '53']
// The dial script of ACC-G05 and NET-G06: `sh -c <script> sh <control host> <control port> [<host> <port>]...`
// prints, per dial, the exit code of nc and its output on one line, and judges nothing.
const DIAL_SCRIPT = `dial() {
  out=$(nc -z -vv -w 5 "$2" "$3" 2>&1)
  rc=$?
  echo "$1_rc=$rc"
  echo "$1_out=$(printf '%s' "$out" | tr '\\n' ' ')"
}
dial control "$1" "$2"
shift 2
i=0
while [ $# -ge 2 ]; do
  dial "r$i" "$1" "$2"
  i=$((i + 1))
  shift 2
done
`

/** One of the check's two Organizations, as the check learns it. */
interface Org {
  label: 'A' | 'B'
  slug: string
  target: string
  reviewers: string
  file: string
  id: string
  namespace: string
  session: string
  uid: string
  prefix: string
}

/**
 * A list of the console API, every page of it: the first answer that is not 200, or 200 and the text of every page,
 * with each row of every page as its own JSON text.
 */
interface Listed { status: number; text: string; list: boolean; rows: string[] }

/** GET of a list through a request context, following its continue; list says every page is JSON with an array items. */
async function listed(req: APIRequestContext, path: string): Promise<Listed> {
  let text = ''
  let next = ''
  const rows: string[] = []
  for (let n = 0; n < 100; n++) {
    const url = next === '' ? path : `${path}${path.includes('?') ? '&' : '?'}continue=${encodeURIComponent(next)}`
    const r = await req.get(consoleURL(url), { headers: { Accept: 'application/json' }, timeout: 120_000 })
    const body = await r.text()
    if (r.status() !== 200) return { status: r.status(), text: body, list: false, rows }
    text += body
    let v: unknown = null
    try {
      v = JSON.parse(body)
    } catch {
      return { status: 200, text, list: false, rows }
    }
    const items = typeof v === 'object' && v !== null ? (v as { items?: unknown }).items : undefined
    if (!Array.isArray(items)) return { status: 200, text, list: false, rows }
    rows.push(...items.map((i) => JSON.stringify(i)))
    const more = (v as { continue?: unknown }).continue
    next = typeof more === 'string' ? more : ''
    if (next === '') return { status: 200, text, list: true, rows }
  }
  throw new Error(`GET ${path}: more than 100 pages`)
}

/** The outcome of one dial, from nc's exit code and output (dialOutcome of the network area). */
function outcome(rc = '', out = ''): string {
  if (rc === '0') return 'connected'
  if (out.includes('timed out')) return 'timed-out'
  if (out.includes('Connection refused')) return 'refused'
  if (out.includes('bad address')) return 'unresolved'
  return 'error'
}

/**
 * Adds one ephemeral container to a pod, which dials the control and then each address once and ends; the outcome of
 * the control and of each address, in that order, and the log they were read from.
 */
async function dial(ns: string, pod: string, container: string, to: Array<[string, number]>): Promise<{ outcomes: string[]; log: string }> {
  await kubectl(REGION, ['-n', ns, 'debug', `pod/${pod}`, `--image=${DIAL_IMAGE}`, '--profile=restricted', `--container=${container}`,
    '--', 'sh', '-c', DIAL_SCRIPT, 'sh', ...CONTROL, ...to.flatMap(([host, port]) => [host, String(port)])])
  await expect.poll(async () => {
    const p = JSON.parse(await kubectl(REGION, ['-n', ns, 'get', 'pod', pod, '-o', 'json'])) as
      { status?: { ephemeralContainerStatuses?: Array<{ name?: string; state?: { terminated?: unknown } }> } }
    return (p.status?.ephemeralContainerStatuses ?? []).some((s) => s.name === container && s.state?.terminated !== undefined)
  }, { message: `the ephemeral container ${container} of ${ns}/${pod} ends`, timeout: 120_000 }).toBe(true)
  const log = await kubectl(REGION, ['-n', ns, 'logs', pod, '-c', container])
  const v = new Map<string, string>()
  for (const line of log.split('\n')) {
    const i = line.indexOf('=')
    if (i > 0) v.set(line.slice(0, i), line.slice(i + 1).trim())
  }
  const keys = ['control', ...to.map((_, i) => `r${i}`)]
  return { outcomes: keys.map((k) => outcome(v.get(`${k}_rc`), v.get(`${k}_out`))), log: log.trim() }
}

test('ACC-G09 Organization isolation: an identity of Organization A sees no target, grant or session of Organization B through the console API, a grant in A naming the target of B is Invalid with TargetNotFound, a reviewer of A cannot read a manifest under org/<B>/, and a session pod of A cannot reach the database of B: the dial from its ephemeral container times out', async ({ page, browser, signIn }) => {
  test.setTimeout(80 * 60_000)
  const stamp = Date.now().toString(36)
  const run = `g09${stamp}`
  const version = /^version:\s*(\S+)\s*$/m.exec(readFileSync(CHART, 'utf8'))?.[1]
  expect(version, 'the version of bp-postgres in platform/postgres/chart/Chart.yaml').toMatch(/^\d+\.\d+\.\d+$/)
  const me = (await whoami(page)).email
  expect(me, 'the run user has an address').toMatch(/@/)
  const org = (label: 'A' | 'B', reviewers: string): Org => ({ label, slug: `acc-g09-${label.toLowerCase()}-${stamp}`,
    target: `g09-${label.toLowerCase()}-db`, reviewers, file: '', id: '', namespace: '', session: '', uid: '', prefix: '' })
  const a = org('A', '[sovereign-viewers]')
  const b = org('B', '[sovereign-admins]')
  const orgs = [a, b]
  const at = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const grant = (o: Org, name: string, target: string, subject = me) => ({ apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant',
    metadata: { name, namespace: o.namespace, labels: { 'acc-check': 'acc-g09' } }, spec: {
      targetRef: { name: target }, subject: { email: subject.toLowerCase() }, account: 'ro',
      reason: 'Gate check ACC-G09, Organization isolation', window: { notBefore: at(-1), notAfter: at(45) },
      approvals: [{ by: 'acc-g09-approver@example.org', at: at(-1) }] } })
  const jsonpath = async (o: Org, kind: string, name: string, path: string) =>
    (await kubectl(REGION, ['-n', o.namespace, 'get', kind, name, '-o', `jsonpath={${path}}`])).trim()
  // The address of the primary instance of an Organization, read with the pod asserted Ready at that moment: a timeout
  // towards an instance that does not listen proves nothing (ACC-G05 refuses such a dial for that reason).
  const primaryIP = async (o: Org) => {
    const pods = JSON.parse(await kubectl(REGION, ['-n', o.namespace, 'get', 'pods', '-l', `cnpg.io/cluster=${CLUSTER},cnpg.io/instanceRole=primary`, '-o', 'json'])) as
      { items?: Array<{ metadata?: { name?: string }; status?: { podIP?: string; conditions?: Array<{ type?: string; status?: string }> } }> }
    const found = (pods.items ?? []).map((p) => [p.metadata?.name ?? '', p.status?.conditions?.find((c) => c.type === 'Ready')?.status ?? ''])
    expect(found, `the primary instance of ${o.label}: one pod, Ready`).toEqual([[expect.stringMatching(/./), 'True']])
    return pods.items?.[0]?.status?.podIP ?? ''
  }

  // A session under the grant g09 of an Organization, opened from /connect as the run's user, with a typed query.
  const connect = async (o: Org): Promise<Page> => {
    const gate = await openHost(page, 'guacamole', `/connect?namespace=${o.namespace}&grant=g09`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    const names = (await kubectl(REGION, ['-n', o.namespace, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ').filter(Boolean)
    expect(names, `the sessions of the namespace of ${o.label}`).toHaveLength(1)
    o.session = names[0] ?? ''
    o.uid = (await read(REGION, 'accesssession', o.session, o.namespace))?.metadata?.uid ?? ''
    expect(o.uid, `the session UID of ${o.label}`).toMatch(/^[0-9a-f-]{36}$/)
    await typeIntoCanvas(gate.locator('#display'), `select '${run}';`)
    await pressInCanvas(gate.locator('#display'), 'Enter')
    return gate
  }
  // From the session pod of one Organization: the control and its own instance connect, the other's instance times out.
  // The other's instance is asserted Ready, and its address read, last, right before the dial.
  const isolated = async (from: Org, to: Org) => {
    const own = await primaryIP(from)
    const other = await primaryIP(to)
    expect([own, other], `the addresses of the instances of ${from.label} and ${to.label}`).toEqual([expect.stringMatching(/^[0-9a-f.:]+$/), expect.stringMatching(/^[0-9a-f.:]+$/)])
    const got = await dial(from.namespace, `access-${from.uid}`, `g09-dial-${from.label.toLowerCase()}`, [[own, 5432], [other, 5432]])
    expect(got.outcomes, `from the session pod of ${from.label}: the control, its own instance ${own}:5432, the instance of ${to.label} ${other}:5432 (log: ${got.log})`)
      .toEqual(['connected', 'connected', 'timed-out'])
  }
  // The end by the person: the session Closed, its recording sealed under the prefix of its Organization.
  const end = async (o: Org, gate: Page) => {
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', o.session, o.namespace))?.status, { message: `the session of ${o.label}`, timeout: 60_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'user' })
    await expect.poll(async () => (await read(REGION, 'accesssession', o.session, o.namespace))?.status?.recording?.state,
      { message: `the recording of the session of ${o.label}`, timeout: 180_000 }).toBe('sealed')
    o.prefix = (await read(REGION, 'accesssession', o.session, o.namespace))?.status?.recording?.prefix ?? ''
    expect(o.prefix, `the recording prefix of ${o.label}, under its Organization`).toMatch(new RegExp(`^org/${o.slug}/\\d{4}/\\d{2}/\\d{2}/${o.uid}/$`))
  }

  let ctxA: BrowserContext | undefined
  let passed = false
  try {
    // The two Organizations, through the console API, as the network area's isolation journey creates them.
    for (const o of orgs) {
      const r = await page.request.post(consoleURL('/api/v1/organizations'), { headers: { 'Content-Type': 'application/json' },
        data: { subdomain: o.slug, admin_email: `${o.slug}@acceptance.invalid`, kind: 'internal', plan_slug: 'm' }, timeout: 120_000 })
      expect(r.status(), `POST /api/v1/organizations (${o.label}, ${o.slug}): ${(await r.text()).slice(0, 300)}`).toBe(202)
      const v = (await r.json()) as { org_tenant_id?: string; tenant_namespace?: string }
      o.id = v.org_tenant_id ?? ''
      o.namespace = v.tenant_namespace ?? ''
      expect([o.id, o.namespace], `the id and the tenant namespace of ${o.label}`).toEqual([expect.stringMatching(/./), expect.stringMatching(/./)])
    }
    for (const o of orgs) {
      const state = await until(`the Organization ${o.slug} done or failed`, async () => {
        const r = await page.request.get(consoleURL(`/api/v1/organizations/${encodeURIComponent(o.id)}`), { headers: { Accept: 'application/json' }, timeout: 120_000 })
        if (r.status() !== 200) return null
        const v = (await r.json()) as { state?: string; last_error?: string }
        return v.state === 'done' || v.state === 'failed' ? v : null
      }, 30 * 60_000, 10_000)
      expect(state, `the Organization ${o.label} (${o.slug})`).toMatchObject({ state: 'done' })
      expect((await kubectl(REGION, ['get', 'namespace', o.namespace, '-o', 'jsonpath={.metadata.labels.openova\\.io/organization}'])).trim(),
        `the Organization of the namespace ${o.namespace}`).toBe(o.slug)
    }

    // The database and its target in each Organization.
    for (const o of orgs) {
      o.file = join(mkdtempSync(join(tmpdir(), 'acc-g09-')), 'db-target.yaml')
      const vars: Record<string, string> = { NAMESPACE: o.namespace, PG_VERSION: version ?? '', TARGET: o.target, REVIEWERS: o.reviewers }
      writeFileSync(o.file, readFileSync(FIXTURE, 'utf8').replace(/\$\{([A-Z_]+)\}/g, (_, k: string) => {
        if (!(k in vars)) throw new Error(`the fixture names \${${k}}, which the check does not fill in`)
        return vars[k] ?? ''
      }))
      await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g09', '-l', 'acc-g09/part=database', '-f', o.file])
    }
    for (const o of orgs) {
      await expect.poll(async () => [
        await jsonpath(o, 'helmrelease', CLUSTER, '.status.conditions[?(@.type=="Ready")].status'),
        await jsonpath(o, 'clusters.postgresql.cnpg.io', CLUSTER, '.status.readyInstances'),
        (await kubectl(REGION, ['-n', o.namespace, 'get', 'jobs', '-l', `secrets.openova.io/db-cluster=${CLUSTER}`, '-o', 'jsonpath={.items[*].status.succeeded}'])).trim(),
      ], { message: `${o.label}: the release Ready, its one instance ready and its OpenBao binder done`, timeout: 600_000 }).toEqual(['True', '1', '1'])
      await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g09', '-l', 'acc-g09/part=target', '-f', o.file])
      await expect.poll(async () => (await read(REGION, 'accesstarget', o.target, o.namespace))?.status?.conditions?.find((c) => c.type === 'Ready')?.status,
        { message: `the target of ${o.label} Ready`, timeout: 120_000 }).toBe('True')
    }

    // A grant in A that names the target of B: a grant names a target of its own namespace alone.
    await apply(REGION, [grant(a, 'g09-cross', b.target)], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g09-cross', a.namespace))?.status,
      { message: 'a grant in A naming the target of B', timeout: 60_000 }).toMatchObject({ phase: 'Invalid', reason: 'TargetNotFound' })
    for (const o of orgs) {
      await apply(REGION, [grant(o, 'g09', o.target)], true)
      await expect.poll(async () => (await read(REGION, 'accessgrant', 'g09', o.namespace))?.status?.phase,
        { message: `the grant of ${o.label}`, timeout: 60_000 }).toBe('Active')
    }

    // B: a session, its pod dialled towards A, its end and its recording.
    const gateB = await connect(b)
    await isolated(b, a)
    await end(b, gateB)

    // An identity whose tier is in A: an org-admin console session of A, scoped to A by the console. A grant in B names
    // that identity as its subject, so that a list of grants filtered by subject alone shows it something of B.
    // A grant in A names that identity too: the control that it lists its own grants.
    const idA = `${a.slug}@acceptance.invalid`
    const ofA = 'g09-of-a'
    const toA = 'g09-to-a'
    await apply(REGION, [grant(b, ofA, b.target, idA), grant(a, toA, a.target, idA)], true)
    ctxA = await sessionContext(browser, await mintSession(idA,
      { tier: 'org-admin', realm_access: { roles: ['org-admin'] }, org: a.slug, org_id: a.slug }))
    const asA = ctxA.request
    const whoA = await asA.get(consoleURL('/api/v1/whoami'), { headers: { Accept: 'application/json' }, timeout: 120_000 })
    expect(whoA.status(), 'GET /api/v1/whoami as the identity of A').toBe(200)
    expect(await whoA.json(), 'the identity of A, scoped to A').toMatchObject({ orgScoped: true, org: a.slug })
    const base = `/api/v1/sovereigns/${encodeURIComponent(await selfId(page))}`
    const lists = [
      `${base}/access/targets`, `${base}/access/targets?namespace=${b.namespace}`,
      `${base}/access/grants`, `${base}/access/grants?namespace=${b.namespace}`,
      ...['accesstarget', 'accessgrant', 'accesssession'].flatMap((k) => [`${base}/k8s/${k}?limit=5000`, `${base}/k8s/${k}?limit=5000&namespace=${b.namespace}`]),
    ]
    // What of B a row may carry, whatever its namespace says: B's namespace, target, session and session UID, and the
    // grant of B that names A. A's own grant g09-cross names B's target too: its row, in A's namespace, is A's.
    const traces = [b.namespace, b.target, b.session, b.uid, ofA].filter((s) => s !== '')
    const crossOfA = (row: string) => row.includes('"g09-cross"') && row.includes(`"${a.namespace}"`) && !row.includes(b.namespace)
    const rowOfB = (row: string) => !crossOfA(row) && traces.some((s) => row.includes(s))
    for (const path of lists) {
      const marks = [b.namespace, path.includes('session') ? b.session : b.target, ...(path.includes('grant') ? [ofA] : [])]
      await expect.poll(async () => {
        const r = await listed(page.request, path)
        return r.status === 200 && r.list && marks.every((s) => r.rows.some((row) => row.includes(s)))
      }, { message: `GET ${path} as the run's user lists rows naming ${marks.join(' and ')}`, timeout: 120_000 }).toBe(true)
      const r = await listed(asA, path)
      const leak = r.rows.find(rowOfB)
      const verdict = r.status === 403 ? 'refused'
        : r.status !== 200 ? `answered ${r.status}: ${r.text.slice(0, 200)}`
          : !r.list ? `answered 200 with no list: ${r.text.slice(0, 200)}`
            : leak !== undefined ? `shows B: ${leak.slice(0, 300)}`
              : [b.namespace, b.session, b.uid, ofA].some((s) => s !== '' && r.text.includes(s)) ? `shows B: ${r.text.slice(0, 300)}` : 'nothing of B'
      expect(verdict, `GET ${path} as the identity of A`).toMatch(/^(refused|nothing of B)$/)
    }
    // The control of the identity of A in the grants leg: it lists its own grant in A, and not the grant of B that names
    // it. The list of grants is one page (no continue), so its text is one document.
    const ownGrants = await listed(asA, `${base}/access/grants`)
    const grantRows = ownGrants.status === 200 && ownGrants.list ? (JSON.parse(ownGrants.text) as { items: Array<{ namespace?: string; name?: string }> }).items : []
    expect([ownGrants.status, grantRows.some((g) => g.namespace === a.namespace && g.name === toA), grantRows.some((g) => g.name === ofA)],
      `GET ${base}/access/grants as the identity of A lists ${a.namespace}/${toA} and not ${ofA}: ${ownGrants.text.slice(0, 300)}`).toEqual([200, true, false])
    // The control of the identity of A: the console answers it, and it sees the target of its own Organization. The list
    // of targets is one page (no continue), so its text is one document.
    const mine = await listed(asA, `${base}/access/targets`)
    const rows = mine.status === 200 && mine.list ? (JSON.parse(mine.text) as { items: Array<{ namespace?: string; name?: string }> }).items : []
    expect([mine.status, rows.some((t) => t.namespace === a.namespace && t.name === a.target)],
      `GET ${base}/access/targets as the identity of A lists ${a.namespace}/${a.target}: ${mine.text.slice(0, 300)}`).toEqual([200, true])
    const gets = [`${base}/k8s/accesstarget/${b.namespace}/${b.target}`, `${base}/k8s/accessgrant/${b.namespace}/g09`,
      `${base}/k8s/accessgrant/${b.namespace}/${ofA}`, `${base}/k8s/accesssession/${b.namespace}/${b.session}`]
    for (const path of gets) {
      const asRun = await page.request.get(consoleURL(path), { headers: { Accept: 'application/json' }, timeout: 120_000 })
      expect(asRun.status(), `GET ${path} as the run's user`).toBe(200)
      const r = await asA.get(consoleURL(path), { headers: { Accept: 'application/json' }, timeout: 120_000 })
      expect([403, 404], `GET ${path} as the identity of A: ${r.status()} ${(await r.text()).slice(0, 200)}`).toContain(r.status())
    }

    // A: a session, its pod dialled towards B, its end and its recording.
    const gateA = await connect(a)
    await isolated(a, b)
    await end(a, gateA)

    // A member of sovereign-viewers alone, the reviewer group of A: A's manifest as the control, then nothing under org/<B>/.
    const viewer = (await signIn('viewer')).request
    const manifest = async (uid: string, prefix?: string) => {
      const r = await viewer.get(hostURL('guacamole', `/api/v1/recordings/${uid}${prefix === undefined ? '' : `?prefix=${encodeURIComponent(prefix)}`}`))
      const v = (await r.json().catch(() => ({}))) as { error?: string; message?: string; sessionUID?: string; reviewerGroups?: string[] }
      return { status: r.status(), ...v }
    }
    const ownA = await manifest(a.uid)
    expect([ownA.status, ownA.sessionUID, ownA.reviewerGroups], 'the manifest of A, for a reviewer of A').toEqual([200, a.uid, ['sovereign-viewers']])
    const refusal = [403, 'not-reviewer', 'only a member of sovereign-admins replays this recording']
    const ofB = await manifest(b.uid)
    expect([ofB.status, ofB.error, ofB.message], 'the manifest of B, for a reviewer of A').toEqual(refusal)
    const ofBAt = await manifest(b.uid, b.prefix)
    expect([ofBAt.status, ofBAt.error, ofBAt.message], `the manifest of B under ${b.prefix}, for a reviewer of A`).toEqual(refusal)
    const aAtB = await manifest(a.uid, b.prefix)
    expect([aAtB.status, aAtB.error], `the manifest of A asked under ${b.prefix}`).toEqual([404, 'not-found'])
    const moved = a.prefix.replace(`org/${a.slug}/`, `org/${b.slug}/`)
    const aUnderB = await manifest(a.uid, moved)
    expect([aUnderB.status, aUnderB.error], `the manifest of A asked under ${moved}`).toEqual([404, 'not-found'])
    passed = true
  } finally {
    const left: string[] = []
    for (const o of orgs.filter((x) => x.namespace !== '')) {
      try {
        await kubectl(REGION, [FLUX, '-n', o.namespace, 'delete', 'accessgrants,accesstargets,ciliumnetworkpolicies,helmreleases',
          '-l', LABEL, '--ignore-not-found', '--wait=false'])
      } catch (e) {
        left.push(String(e))
      }
    }
    for (const o of orgs) {
      try {
        await deleteOrg(page, o.slug)
      } catch (e) {
        left.push(`delete the Organization ${o.slug}: ${String(e)}`)
      }
    }
    for (const o of orgs) {
      try {
        await waitGone(o.slug, 15 * 60_000)
      } catch (e) {
        left.push(String(e))
      }
    }
    await ctxA?.close()
    if (passed) expect(left, 'what the check could not delete').toEqual([])
  }
})
