// Gate check ACC-G21, the sign-in fill of a web target (ACC-212), in the primary region and a namespace of its
// own. The check writes two run-unique values below the namespace in OpenBao (tier B, keys username and password),
// applies a target of kind web whose signIn names that path and the selectors of the sign-in page
// (tests/acceptance/sovereign/fixtures/access/web-signin-target.yaml) and opens a session under an Active grant.
// The session lands signed in: the agent filled the form over the browser launcher's protocol pipe, the success
// selector appeared, and only then did the agent report ready, so the gate reads connected. The browser container
// holds neither value and mounts the session's /tmp alone (no credential volume, no variable, no argument), the
// agent mounts the credential volume and that /tmp, read-only, where the launcher's socket lives, and no argument
// opens a debugging port. A marker typed after the sign-in is in the key stream of the sealed recording, which a
// second member of sovereign-admins reads, and neither value is: the fill sent no keystroke through guacd.
//
// What a pass needs beyond this story: a sign-in page as the fixture describes on a host with a certificate of a
// public authority (ACC_G21_SITE, its https URL), which the validation phase provides; without it the check uses
// the namespace's own site, which serves no page the browser trusts, and the session ends sign-in-failed. And the
// browser image published by the build of the session agent (its digest set as images.browser of the chart
// bp-guacamole, ACCESS_IMAGE_BROWSER of the controller).

import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { test, expect, consoleURL, hostURL, openHost, typeIntoCanvas } from '../fixtures.ts'
import { apply, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only
const IMAGE = 'harbor.openova.io/proxy-dockerhub/alpine/socat:1.8.0.0'
const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../../../../../..')
const FIXTURE = join(REPO_ROOT, 'tests/acceptance/sovereign/fixtures/access/web-signin-target.yaml')
const FLUX = '--as=system:serviceaccount:flux-system:kustomize-controller'

/** The instructions of a Guacamole stream: each element is LENGTH.VALUE in code points, followed by ',' or,
 * after the last element of an instruction, ';'. */
const instructions = (text: string) => {
  const cs = Array.from(text)
  const out: string[][] = []
  let cur: string[] = []
  let i = 0
  while (i < cs.length) {
    let dot = i
    while (dot < cs.length && cs[dot] !== '.') dot++
    const n = Number(cs.slice(i, dot).join(''))
    if (dot >= cs.length || !Number.isInteger(n) || n < 0) throw new Error(`not a Guacamole instruction at ${i}: ${text.slice(i, i + 80)}`)
    cur.push(cs.slice(dot + 1, dot + 1 + n).join(''))
    if (cs[dot + 1 + n] === ';') { out.push(cur); cur = [] }
    i = dot + 2 + n
  }
  return out
}

/** The character of a key symbol: Latin-1 symbols are their code point, 0x01000000 + c is the Unicode c. */
const character = (sym: number) => ((sym >= 0x20 && sym <= 0x7e) || (sym >= 0xa0 && sym <= 0xff) ? String.fromCodePoint(sym)
  : sym > 0x01000000 && sym <= 0x0110ffff ? String.fromCodePoint(sym - 0x01000000) : '')

/** What the check reads of the session pod. */
interface Container { name: string; args?: string[]; env?: unknown[]; volumeMounts?: Array<{ name: string; mountPath: string; readOnly?: boolean }> }
interface SessionPod { spec?: { volumes?: Array<{ name: string }>; containers?: Container[] } }
interface Manifest { streams: Array<{ name: string; chunks: number; bytes: number; chain: string }> }

test('ACC-G21 A web sign-in fill: a session to a web target with signIn lands signed in, the browser container holds neither credential value and mounts no credential volume, no debugging port is opened, and the sealed recording\'s key stream holds a typed marker and neither value', async ({ page, signIn }) => {
  test.setTimeout(12 * 60_000)
  const run = `g21${Date.now().toString(36)}`
  const ns = `acc-g21-${run}`
  const site = process.env.ACC_G21_SITE ?? ''
  const own = `acc-g21-site.${ns}.svc.cluster.local`
  const url = site === '' ? `https://${own}/` : site
  const host = new URL(url).hostname
  // Run-unique values: letters and digits, so that a key symbol of each is its own character.
  const valueOne = `u${run}${Math.random().toString(36).slice(2, 10)}`
  const valueTwo = `w${run}${Math.random().toString(36).slice(2, 10)}`
  const mark = `m${run}`
  const path = `${ns}/shared/acc-g21/signin`
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const file = join(mkdtempSync(join(tmpdir(), 'acc-g21-')), 'web-signin-target.yaml')
  const vars: Record<string, string> = { NAMESPACE: ns, IMAGE, URL: url, HOST: host }
  writeFileSync(file, readFileSync(FIXTURE, 'utf8').replace(/\$\{([A-Z_]+)\}/g, (_, k: string) => {
    if (!(k in vars)) throw new Error(`the fixture names \${${k}}, which the check does not fill in`)
    return vars[k] ?? ''
  }))
  const at = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const grant = { apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant',
    metadata: { name: 'g21', namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g21' } }, spec: {
      targetRef: { name: 'g21-web' }, subject: { email: (me.email ?? '').toLowerCase() },
      reason: 'Gate check ACC-G21, a web sign-in fill', window: { notBefore: at(-1), notAfter: at(30) },
      approvals: [{ by: 'acc-g21-approver@example.org', at: at(-1) }] } }
  // OpenBao as the namespace's reader (service account eso-reader, role eso-ns: create below its own namespace of
  // mounted/, read and delete the metadata there), the script run with the path and the values as its arguments.
  const bao = async (script: string, ...args: string[]) => {
    const jwt = (await kubectl(REGION, ['-n', ns, 'create', 'token', 'eso-reader', '--duration', '10m'])).trim()
    return kubectl(REGION, ['-n', 'openbao', 'exec', 'openbao-0', '-c', 'openbao', '--', 'sh', '-c',
      'export BAO_ADDR=http://127.0.0.1:8200; BAO_TOKEN=$(bao write -field=token auth/kubernetes/login role=eso-ns jwt="$1") || exit 1; ' +
      `export BAO_TOKEN; shift; ${script}`, 'sh', jwt, ...args])
  }
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await kubectl(REGION, ['-n', ns, 'create', 'serviceaccount', 'eso-reader'])
    await bao('bao kv put -mount=mounted -cas=0 "$1" username="$2" password="$3" >/dev/null', path, valueOne, valueTwo)
    if (site === '') {
      await kubectl(REGION, ['apply', '--server-side', '--field-manager=acc-g21', '-l', 'acc-g21/part=site', '-f', file])
      await expect.poll(async () => (await read(REGION, 'pod', 'acc-g21-site', ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True'),
        { message: 'the site Ready', timeout: 180_000 }).toBe(true)
    }
    await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g21', '-l', 'acc-g21/part=target', '-f', file])
    await expect.poll(async () => (await read(REGION, 'accesstarget', 'g21-web', ns))?.status?.conditions?.find((c) => c.type === 'Ready')?.status,
      { message: 'the target Ready', timeout: 120_000 }).toBe('True')
    await apply(REGION, [grant], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g21', ns))?.status?.phase, { message: 'the grant', timeout: 60_000 }).toBe('Active')

    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g21`)
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    const names = async () => (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ').filter((n) => n !== '')
    await expect.poll(async () => (await names()).length, { message: 'the session of the namespace', timeout: 60_000 }).toBe(1)
    const name = (await names())[0] ?? ''
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? '', { message: 'the session UID', timeout: 60_000 }).toMatch(/^[0-9a-f-]{36}$/)
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? ''
    // The session pod as admitted, read while the fill runs: the browser mounts the session's /tmp alone and holds
    // neither value anywhere (mounts, variables, arguments), the agent holds the credential volume and reads the
    // launcher's socket through that /tmp, read-only, and no argument opens a debugging port.
    await expect.poll(async () => (await read(REGION, 'pod', `access-${uid}`, ns)) !== null, { message: 'the session pod', timeout: 120_000 }).toBe(true)
    const pod = JSON.parse(await kubectl(REGION, ['-n', ns, 'get', 'pod', `access-${uid}`, '-o', 'json'])) as SessionPod
    expect((pod.spec?.volumes ?? []).map((v) => v.name).sort(), 'the volumes of the session pod').toEqual(['config', 'creds', 'rec', 'tmp'])
    const browser = (pod.spec?.containers ?? []).find((c) => c.name === 'browser')
    const agent = (pod.spec?.containers ?? []).find((c) => c.name === 'agent')
    expect(browser?.volumeMounts, "the browser's mounts: the session's /tmp alone, no credential volume").toEqual([{ name: 'tmp', mountPath: '/tmp' }])
    expect(agent?.volumeMounts, "the agent's mounts").toEqual(expect.arrayContaining([
      expect.objectContaining({ name: 'creds' }), { name: 'tmp', mountPath: '/run/browser', readOnly: true }]))
    for (const value of [valueOne, valueTwo]) expect(JSON.stringify(pod).includes(value), 'a credential value in the session pod').toBe(false)
    const args = browser?.args ?? []
    expect(args.slice(0, 5), "the launcher's arguments, with the fill").toEqual(['/usr/local/bin/access-browser-launcher',
      '-socket=/tmp/fill/fill.sock', '-policy=/etc/access-browser/session.json', '-managed=/tmp/policies', '-fill'])
    expect(args.filter((a) => a.startsWith('--remote-debugging-port') || a.startsWith('--remote-allow-origins')), 'a debugging port').toEqual([])

    // Ready only after the fill: connected means the success selector appeared and the protocol closed.
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 240_000 })
    expect((await read(REGION, 'accesssession', name, ns))?.status?.phase, 'the session, signed in').toBe('Active')
    // The launcher's own account in the browser container's log: the fill connected, the page went unreachable under
    // the policy and the pipe was closed. Neither value is in that log or in the agent's.
    const logOf = (c: string) => kubectl(REGION, ['-n', ns, 'logs', `access-${uid}`, '-c', c])
    for (const line of ['msg="the fill connected; the socket is removed"', 'msg="the page is unreachable"', 'msg="the pipe is closed"']) {
      await expect.poll(async () => (await logOf('browser')).includes(line), { message: `the browser container's log holds ${line}`, timeout: 30_000 }).toBe(true)
    }
    const launcherLog = await logOf('browser')
    const agentLog = await logOf('agent')
    for (const value of [valueOne, valueTwo]) {
      expect(launcherLog.includes(value) || agentLog.includes(value), 'a credential value in a log of the session pod').toBe(false)
    }
    await typeIntoCanvas(gate.locator('#display'), mark)
    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status?.recording?.state,
      { message: 'the recording of the session', timeout: 180_000 }).toBe('sealed')

    // The key stream, read by a second member of sovereign-admins (the subject is no reviewer of its own session).
    const second = await signIn('second')
    const route = (p = '') => hostURL('guacamole', `/api/v1/recordings/${uid}${p}`)
    const manifest = await second.request.get(route())
    expect(manifest.status(), 'the manifest route, for the reviewer').toBe(200)
    const screens = ((await manifest.json()) as Manifest).streams.filter((s) => /^screen-\d+$/.test(s.name))
    expect(screens.length, 'the screen streams').toBeGreaterThan(0)
    let keys = ''
    let raw = ''
    for (const s of screens) {
      const bytes = await second.request.get(route(`/streams/${s.name}`))
      expect(bytes.status(), `the stream ${s.name}, for the reviewer`).toBe(200)
      const text = (await bytes.body()).toString('utf8')
      raw += text
      for (const ins of instructions(text)) if (ins[0] === 'key' && ins[2] === '1') keys += character(Number(ins[1]))
    }
    expect(keys.includes(mark), 'the typed marker in the key stream: keys are recorded').toBe(true)
    for (const value of [valueOne, valueTwo]) {
      expect(keys.includes(value), 'a credential value in the key stream').toBe(false)
      expect(raw.includes(value), 'a credential value in the recording').toBe(false)
    }
  } finally {
    await bao('bao kv metadata delete -mount=mounted "$1" >/dev/null', path).catch(() => '')
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
