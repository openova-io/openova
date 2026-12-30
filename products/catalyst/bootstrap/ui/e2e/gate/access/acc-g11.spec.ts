// Gate check ACC-G11, a web session: a recorded browser for one session (ACC-211), in the primary region and a
// namespace of its own. Two sites on 443 (tests/acceptance/sovereign/fixtures/access/web-target.yaml) log every
// connection they accept; a target of kind web opens the first and allows its host alone. The target is Ready; a
// grant that names an account is Invalid, since a web target offers none; a grant without one, opened from
// /connect, draws the browser's screen over VNC with no error. The session's own policy is the whole object the
// controller writes: the controller on 8081 and, for the allowed host (a Service of the target's namespace), the
// pods of that namespace on 443. The browser runs /usr/bin/xinit with the argument list the controller writes,
// word for word, in a pod with no volume of its own, and the first site logs a connection from the session pod's
// address. A host that is not allowed fails to load: the browser's own flags, run headless in the browser
// container, reach the first site and never the second. The end closes the session and removes its pod, and the
// deleted target goes.
//
// What the gate proves about the controller's own egress policy: the fixture holds no egress policy (its one
// policy admits session pods into the sites, ingress alone), so what carries the session pod to the site on 443
// is the controller's namespace rule; the cluster-wide base policy adds DNS and the controller's port only. The
// same rule admits every pod of the namespace on 443, the second site too (docs/ledger/plan/found/ACC-211.md): the
// browser's resolver and proxy rules keep the second site closed, not the policy. The gate does not prove the
// controller's toFQDNs rule, which carries a host outside the cluster: that needs a site with a certificate of a
// public authority, which the validation phase proves.
//
// What a pass needs beyond this story: the browser image published by the build of the session agent (its digest
// set as images.browser of the chart bp-guacamole, ACCESS_IMAGE_BROWSER of the controller).

import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { test, expect, consoleURL, openHost } from '../fixtures.ts'
import { apply, kubectl, read } from './helpers.ts'

const REGION = 'a' // the controller runs in the primary region only
const IMAGE = 'harbor.openova.io/proxy-dockerhub/alpine/socat:1.8.0.0'
const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../../../../../..')
const FIXTURE = join(REPO_ROOT, 'tests/acceptance/sovereign/fixtures/access/web-target.yaml')
const FLUX = '--as=system:serviceaccount:flux-system:kustomize-controller'

/** The opcodes of the Guacamole instructions of a frame: each element is LENGTH.VALUE in code points, followed by
 * ',' or, after the last element of an instruction, ';'; the first element of an instruction is its opcode. */
const opcodes = (frame: string) => {
  const cs = Array.from(frame)
  const out: string[] = []
  let i = 0
  let first = true
  while (i < cs.length) {
    let dot = i
    while (dot < cs.length && cs[dot] !== '.') dot++
    const n = Number(cs.slice(i, dot).join(''))
    if (dot >= cs.length || !Number.isInteger(n) || n < 0) throw new Error(`not a Guacamole instruction at ${i}: ${frame.slice(0, 80)}`)
    if (first) out.push(cs.slice(dot + 1, dot + 1 + n).join(''))
    const end = cs[dot + 1 + n]
    first = end === ';'
    i = dot + 2 + n
  }
  return out
}

/** What the check reads of the session pod. */
interface SessionPod {
  spec?: {
    volumes?: Array<{ name: string }>
    containers?: Array<{ name: string; command?: string[]; args?: string[]; volumeMounts?: Array<{ name: string; mountPath: string; readOnly?: boolean }> }>
  }
  status?: { podIP?: string }
}

test('ACC-G11 A web session: the target of kind web is Ready, a grant that names an account is Invalid, a session under a grant without one draws the browser\'s screen over VNC with no error under the policy the controller writes (the controller, and the target namespace\'s pods on 443), the browser runs with the controller\'s arguments word for word and no volume of its own, the site logs the connection from the session pod, a host that is not allowed does not load, and the end closes the session, removes its pod and lets the deleted target go', async ({ page }) => {
  test.setTimeout(10 * 60_000)
  const run = `g11${Date.now().toString(36)}`
  const ns = `acc-g11-${run}`
  const host = `acc-g11-site.${ns}.svc.cluster.local`
  const other = `acc-g11-other.${ns}.svc.cluster.local` // a site of the same namespace that the target does not allow
  const me = (await (await page.request.get(consoleURL('/api/v1/whoami'))).json()) as { email?: string }
  expect(me.email, 'the run user has an address').toMatch(/@/)
  const file = join(mkdtempSync(join(tmpdir(), 'acc-g11-')), 'web-target.yaml')
  const vars: Record<string, string> = { NAMESPACE: ns, IMAGE }
  writeFileSync(file, readFileSync(FIXTURE, 'utf8').replace(/\$\{([A-Z_]+)\}/g, (_, k: string) => {
    if (!(k in vars)) throw new Error(`the fixture names \${${k}}, which the check does not fill in`)
    return vars[k] ?? ''
  }))
  const at = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString().replace(/\.\d+Z$/, 'Z')
  const grant = (name: string, account?: string) => ({ apiVersion: 'access.openova.io/v1alpha1', kind: 'AccessGrant',
    metadata: { name, namespace: ns, labels: { 'app.kubernetes.io/name': 'acc-g11' } }, spec: {
      targetRef: { name: 'g11-web' }, subject: { email: (me.email ?? '').toLowerCase() }, ...(account ? { account } : {}),
      reason: 'Gate check ACC-G11, a web session', window: { notBefore: at(-1), notAfter: at(30) },
      approvals: [{ by: 'acc-g11-approver@example.org', at: at(-1) }] } })
  const jsonpath = async (kind: string, name: string, path: string) =>
    (await kubectl(REGION, ['-n', ns, 'get', kind, name, '-o', `jsonpath={${path}}`])).trim()
  await kubectl(REGION, ['create', 'namespace', ns])
  try {
    await kubectl(REGION, ['apply', '--server-side', '--field-manager=acc-g11', '-l', 'acc-g11/part=site', '-f', file])
    for (const site of ['acc-g11-site', 'acc-g11-other']) {
      await expect.poll(async () => (await read(REGION, 'pod', site, ns))?.status?.conditions?.some((c) => c.type === 'Ready' && c.status === 'True'),
        { message: `the site ${site} Ready`, timeout: 180_000 }).toBe(true)
    }
    const fixturePolicies = JSON.parse(await kubectl(REGION, ['-n', ns, 'get', 'ciliumnetworkpolicies', '-o', 'json'])) as { items?: Array<{ metadata?: { name?: string }; spec?: { egress?: unknown } }> }
    expect((fixturePolicies.items ?? []).map((p) => [p.metadata?.name, p.spec?.egress]), "the fixture's policies: one, ingress alone, no egress of its own")
      .toEqual([['acc-g11-sites-from-session', undefined]])
    await kubectl(REGION, [FLUX, 'apply', '--server-side', '--field-manager=acc-g11', '-l', 'acc-g11/part=target', '-f', file])
    await expect.poll(async () => (await read(REGION, 'accesstarget', 'g11-web', ns))?.status?.conditions?.find((c) => c.type === 'Ready')?.status,
      { message: 'the target Ready', timeout: 120_000 }).toBe('True')
    await apply(REGION, [grant('g11-root', 'root')], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g11-root', ns))?.status, { message: 'a grant that names an account, which a web target does not offer', timeout: 60_000 })
      .toMatchObject({ phase: 'Invalid', reason: 'AccountNotAllowed' })
    await apply(REGION, [grant('g11')], true)
    await expect.poll(async () => (await read(REGION, 'accessgrant', 'g11', ns))?.status?.phase, { message: 'the grant without an account', timeout: 60_000 }).toBe('Active')

    const gate = await openHost(page, 'guacamole', `/connect?namespace=${ns}&grant=g11`)
    const ops: string[] = []
    gate.on('websocket', (ws) => ws.on('framereceived', ({ payload }) => { ops.push(...opcodes(String(payload))) }))
    await expect(gate.getByText('This session is recorded and reviewed.')).toBeVisible({ timeout: 60_000 })
    await gate.locator('#accept').click()
    await expect(gate.locator('#state')).toHaveText('connected', { timeout: 180_000 })
    await expect.poll(() => ops.filter((o) => o === 'img' || o === 'png').length,
      { message: "image instructions of the browser's screen, drawn over VNC", timeout: 60_000 })
      .toBeGreaterThan(0)
    expect(ops.filter((o) => o === 'error'), 'error instructions of the stream').toEqual([])

    const names = (await kubectl(REGION, ['-n', ns, 'get', 'accesssessions', '-o', 'jsonpath={.items[*].metadata.name}'])).trim().split(' ').filter((n) => n !== '')
    expect(names, 'the sessions of the namespace').toHaveLength(1)
    const name = names[0] ?? ''
    const uid = (await read(REGION, 'accesssession', name, ns))?.metadata?.uid ?? ''
    expect(uid, 'the session UID').toMatch(/^[0-9a-f-]{36}$/)
    expect(await jsonpath('accesssession', name, '.spec.account'), 'the session account: none for a web target').toBe('')
    expect((await read(REGION, 'accesssession', name, ns))?.status?.phase, 'the session, connected').toBe('Active')
    // The session's own policy, the whole object the controller wrote, read while the session is Active: its pod
    // alone, the controller's port 8081, and for the allowed host, a Service of the target's namespace, the pods
    // of that namespace on 443 alone, with no name rule and no entity.
    const policy = (await read(REGION, 'ciliumnetworkpolicy', `access-${uid}`, ns)) as unknown as { spec?: unknown } | null
    expect(policy?.spec, "the session's own policy, written by the controller").toEqual({
      endpointSelector: { matchLabels: { 'access.openova.io/session-uid': uid } },
      egress: [
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': 'guacamole', 'app.kubernetes.io/name': 'access-controller' } }],
          toPorts: [{ ports: [{ port: '8081', protocol: 'TCP' }] }] },
        { toEndpoints: [{ matchLabels: { 'io.kubernetes.pod.namespace': ns } }], toPorts: [{ ports: [{ port: '443', protocol: 'TCP' }] }] },
      ] })
    // The session pod as admitted: the pod's own volumes and no other (no profile volume), the browser's /tmp
    // alone, and the browser's command and arguments word for word as the controller writes them
    // (core/controllers/access/internal/kinds/web.go, Plan): the resolver that finds the allowed host alone, the
    // dead proxy on the loopback port 9 and the bypass of the loopback and the allowed host on 443 alone.
    const pod = JSON.parse(await kubectl(REGION, ['-n', ns, 'get', 'pod', `access-${uid}`, '-o', 'json'])) as SessionPod
    expect((pod.spec?.volumes ?? []).map((v) => v.name).sort(), 'the volumes of the session pod').toEqual(['config', 'creds', 'rec', 'tmp'])
    const browser = (pod.spec?.containers ?? []).find((c) => c.name === 'browser')
    expect(browser?.volumeMounts, "the browser's mounts").toEqual([{ name: 'tmp', mountPath: '/tmp' }])
    expect(browser?.command, "the browser's command").toEqual(['/usr/bin/xinit'])
    const args = browser?.args ?? []
    // xinit starts the image's launcher (ACC-212), which writes the managed policy into /tmp and starts Chromium
    // with the rest of the list; a target without a sign-in has no -fill, so no protocol pipe is opened.
    expect(args, "the browser's arguments").toEqual([
      '/usr/local/bin/access-browser-launcher', '-socket=/tmp/fill/fill.sock',
      '-policy=/etc/access-browser/session.json', '-managed=/tmp/policies',
      '/usr/lib/chromium/chromium',
      '--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage', '--disable-quic', '--disable-background-networking',
      '--kiosk', '--no-first-run', '--no-default-browser-check',
      '--window-position=0,0', '--window-size=1280,800',
      '--user-data-dir=/tmp/browser', '--disk-cache-size=67108864',
      `--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE ${host}`,
      '--proxy-server=http://127.0.0.1:9', `--proxy-bypass-list=<-loopback>;${host}:443`,
      `https://${host}/`,
      '--', '/usr/bin/Xvnc', ':0', '-rfbport', '5900', '-localhost', '-SecurityTypes', 'None', '-nolisten', 'tcp',
      '-geometry', '1280x800', '-depth', '24',
    ])
    const switches = args.filter((a) => a.startsWith('--') && a !== '--').map((a) => a.split('=')[0])
    expect(switches.filter((s, i) => switches.indexOf(s) !== i), "the browser's switches named twice").toEqual([])
    const podIP = pod.status?.podIP ?? ''
    expect(podIP, 'the session pod address').not.toBe('')
    const fromPod = async (site: string) => (await kubectl(REGION, ['-n', ns, 'logs', site, '-c', 'site'])).split('\n')
      .filter((l) => l.includes('accepting connection from') && (l.includes(` ${podIP}:`) || l.includes(`[${podIP}]:`))).length
    await expect.poll(() => fromPod('acc-g11-site'),
      { message: "the site's log of a connection from the session pod: the browser opened the allowed host", timeout: 60_000 })
      .toBeGreaterThan(0)
    // A host that is not allowed fails to load. The browser's own switches, up to its page, without the kiosk,
    // the window and the profile, run headless in the browser container beside the kiosk; the shell prints a
    // mark after the browser ends, whatever its exit, so a probe that never ran cannot pass. First the allowed
    // host (the site logs a further connection), then the other site, which logs none: the namespace rule admits
    // it, so only the resolver and the proxy rules keep it closed.
    const chromium = args.indexOf('/usr/lib/chromium/chromium')
    const flags = args.slice(chromium + 1, args.indexOf(`https://${host}/`))
      .filter((a) => a !== '--kiosk' && !a.startsWith('--window-') && !a.startsWith('--user-data-dir='))
    const load = async (n: number, url: string) => kubectl(REGION, ['-n', ns, 'exec', `access-${uid}`, '-c', 'browser', '--',
      'sh', '-c', 'timeout 60 "$@"; echo acc-g11-probe-ended', 'sh', args[chromium] ?? '', ...flags, '--headless',
      `--user-data-dir=/tmp/acc-g11-probe-${n}`, '--dump-dom', url])
    const before = await fromPod('acc-g11-site')
    expect(await load(1, `https://${host}/`), 'the headless browser on the allowed host, run').toContain('acc-g11-probe-ended')
    await expect.poll(() => fromPod('acc-g11-site'),
      { message: "the allowed host by the browser's own switches: a further connection from the session pod", timeout: 60_000 })
      .toBeGreaterThan(before)
    expect(await load(2, `https://${other}/`), 'the headless browser on a host that is not allowed, run').toContain('acc-g11-probe-ended')
    expect(await fromPod('acc-g11-other'), "the other site's log: no connection from the session pod, the page did not load").toBe(0)

    await gate.locator('#end').click()
    await expect(gate.locator('#state')).toHaveText('ended: user', { timeout: 60_000 })
    await expect.poll(async () => (await read(REGION, 'accesssession', name, ns))?.status, { message: 'the session', timeout: 60_000 })
      .toMatchObject({ phase: 'Closed', endReason: 'user' })
    await expect.poll(async () => read(REGION, 'pod', `access-${uid}`, ns), { message: 'the session pod', timeout: 60_000 }).toBeNull()
    await kubectl(REGION, [FLUX, '-n', ns, 'delete', 'accesstarget', 'g11-web', '--wait=false'])
    await expect.poll(async () => read(REGION, 'accesstarget', 'g11-web', ns), { message: 'the deleted target', timeout: 120_000 }).toBeNull()
  } finally {
    await kubectl(REGION, ['delete', 'namespace', ns, '--wait=false', '--ignore-not-found'])
  }
})
