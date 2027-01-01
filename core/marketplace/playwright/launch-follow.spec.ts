// launch-follow.spec.ts (ACC-642): the launch page keeps following a launch
// that takes longer than the sign-in lives (15 minutes), and two launch pages
// of one browser keep their one session over a renewal.
//
// The stand-in below keeps the server's two rules: an ended token is refused
// with 401 on every read, and a refresh token is accepted ONCE.

import { expect, test, type BrowserContext, type Page } from '@playwright/test'

const HOST = 'https://console.acme.example.com'
const LAUNCH = `/launching/?host=${encodeURIComponent(HOST)}&token=handed&tenant=t-1`

class Backend {
  stage = 'Provisioning vCluster'
  failed = false
  ready = false
  valid = new Set<string>(['handed'])
  refresh = 'r-1'
  renewals: number[] = []
  codes: string[] = []
  // Every renewal waits here, so that a second page can ask meanwhile.
  hold: Promise<void> = Promise.resolve()

  async serve(context: BrowserContext) {
    await context.route('**/api/**', async (route) => {
      const url = new URL(route.request().url())
      const json = (status: number, body: unknown) =>
        route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) })
      const bearer = (route.request().headers().authorization || '').replace('Bearer ', '')
      if (url.pathname.endsWith('/provisioning/console-ready')) return json(200, { ready: this.ready })
      if (url.pathname.includes('/provisioning/tenant/')) {
        if (!this.valid.has(bearer)) return json(401, { error: 'invalid token' })
        return json(200, {
          status: this.failed ? 'failed' : 'provisioning',
          steps: [
            { name: 'Creating Organization', status: 'completed' },
            { name: this.stage, status: this.failed ? 'failed' : 'running' },
          ],
        })
      }
      if (url.pathname.endsWith('/tenant/orgs/t-1')) {
        if (!this.valid.has(bearer)) return json(401, { error: 'invalid token' })
        return json(200, { id: 't-1', slug: 'acme', status: 'provisioning' })
      }
      if (url.pathname.endsWith('/auth/refresh')) {
        const sent = JSON.parse(route.request().postData() || '{}').refresh_token
        const accepted = sent === this.refresh
        const n = this.renewals.length + 1
        if (accepted) this.refresh = `r-${n + 1}`
        this.renewals.push(accepted ? 200 : 401)
        // A refusal needs no work and answers first.
        if (!accepted) return json(401, { error: 'invalid refresh token' })
        await this.hold
        this.valid.add(`renewed-${n}`)
        return json(200, { token: `renewed-${n}`, refresh_token: this.refresh })
      }
      if (url.pathname.endsWith('/auth/magic-link')) return json(200, { expires_in_sec: 600 })
      if (url.pathname.endsWith('/auth/verify')) {
        const code = JSON.parse(route.request().postData() || '{}').code
        this.codes.push(code)
        if (code !== '123456') return json(401, { error: 'invalid or expired code' })
        this.valid.add('signed-in')
        this.refresh = 'r-1'
        return json(200, {
          token: 'signed-in',
          refresh_token: this.refresh,
          user: { id: 'u-1', email: 'owner@example.com' },
        })
      }
      if (url.pathname.endsWith('/auth/me') && this.valid.has(bearer)) {
        return json(200, { user: { id: 'u-1', email: 'owner@example.com' } })
      }
      // The state stream among them: refused, so the page uses its fallback read.
      return json(401, {})
    })
  }
}

const stage = (page: Page, name: string) => page.getByTestId('provisioning-timeline').getByText(name, { exact: true })

// Lets the given minutes pass on the page, one after another.
async function minutes(page: Page, n: number) {
  for (let i = 0; i < n; i++) await page.clock.runFor(60_000)
}

async function signIn(page: Page, wrongCode = '') {
  const notice = page.getByTestId('launching-signed-out')
  await notice.getByLabel('Email address').fill('owner@example.com')
  await notice.getByRole('button', { name: 'Send sign-in code' }).click()
  await expect(notice.getByText('A 6-digit code was sent to')).toBeVisible()
  if (wrongCode) {
    await notice.getByTestId('launching-pin-input').fill(wrongCode)
    await expect(notice.getByRole('alert')).toHaveText('That code is wrong or has expired. Type it again or ask for a new one.')
  }
  await notice.getByTestId('launching-pin-input').fill('123456')
}

test('a launch longer than the sign-in: the page says it stopped following, the sign-in brings the last stage', async ({ page, context }) => {
  const backend = new Backend()
  await backend.serve(context)
  await page.clock.install()
  await page.goto(LAUNCH)
  await expect(stage(page, 'Provisioning vCluster')).toBeVisible()
  await minutes(page, 14)
  await expect(stage(page, 'Provisioning vCluster')).toBeVisible()
  await expect(page.getByTestId('launching-signed-out')).toHaveCount(0)

  // The fifteenth minute: the handed token ends, and the launch goes on.
  backend.valid.clear()
  backend.stage = 'Running health checks'
  await minutes(page, 4)
  await expect(page.getByTestId('launching-signed-out')).toContainText('no longer follows your launch')

  // A mistyped code is refused once and can be typed again.
  await signIn(page, '000000')
  await expect(stage(page, 'Running health checks')).toBeVisible()
  await expect(page.getByTestId('launching-signed-out')).toHaveCount(0)

  expect(backend.codes).toEqual(['000000', '123456'])

  // Followed to the end: a failure is shown by its stage.
  backend.failed = true
  await minutes(page, 2)
  await expect(page.getByRole('heading', { name: "Provisioning didn't finish" })).toBeVisible()
  await expect(page.getByText('Something went wrong at the Running health checks stage.', { exact: true })).toBeVisible()
})

test('a sign-in in one tab brings the other launch page back too', async ({ page, context }) => {
  const backend = new Backend()
  await backend.serve(context)
  backend.valid.clear()
  await page.goto(LAUNCH)
  const second = await context.newPage()
  await second.goto(LAUNCH)
  await expect(page.getByTestId('launching-signed-out')).toBeVisible()
  await expect(second.getByTestId('launching-signed-out')).toBeVisible()
  await signIn(second)
  await expect(stage(second, 'Provisioning vCluster')).toBeVisible()
  await expect(stage(page, 'Provisioning vCluster')).toBeVisible()
  await expect(page.getByTestId('launching-signed-out')).toHaveCount(0)
})

test('two launch pages over one renewal: one page renews, both show the last stage', async ({ page, context }) => {
  const backend = new Backend()
  await backend.serve(context)
  backend.valid.add('stored')
  await context.addInitScript(() => {
    if (localStorage.getItem('seeded')) return
    localStorage.setItem('seeded', '1')
    localStorage.setItem('org-token', 'stored')
    localStorage.setItem('org-refresh-token', 'r-1')
  })
  await page.clock.install()
  await page.goto(LAUNCH)
  const second = await context.newPage()
  await second.clock.install()
  await second.goto(LAUNCH)
  await expect(stage(page, 'Provisioning vCluster')).toBeVisible()
  await expect(stage(second, 'Provisioning vCluster')).toBeVisible()

  // The session ends; both pages are refused while the renewal is on its way.
  backend.valid.clear()
  backend.stage = 'Running health checks'
  let release!: () => void
  backend.hold = new Promise((r) => { release = r })
  const refusedOn = (p: Page) =>
    p.waitForResponse((r) => r.url().includes('/provisioning/tenant/') && r.status() === 401)
  const both = Promise.all([refusedOn(page), refusedOn(second)])
  await page.clock.runFor(61_000)
  await second.clock.runFor(61_000)
  await both
  await page.waitForTimeout(500)
  release()

  await expect(stage(page, 'Running health checks')).toBeVisible()
  await expect(stage(second, 'Running health checks')).toBeVisible()
  expect(backend.renewals).toEqual([200])
  expect(await page.evaluate(() => localStorage.getItem('org-token'))).toBe('renewed-1')
  await expect(page.getByTestId('launching-signed-out')).toHaveCount(0)
  await expect(second.getByTestId('launching-signed-out')).toHaveCount(0)
})

// The console handover: once the token of the order has ended, the storefront's
// current session takes its place, but only for the console the server named for
// the active Organization. Any other address gets no token: its sign-in opens.
function jwt(name: string, exp: number): string {
  const part = (o: object) => Buffer.from(JSON.stringify(o)).toString('base64url')
  return `${part({ alg: 'HS256' })}.${part({ sub: 'u-1', exp })}.${name}`
}
const ENDED = jwt('handed', 1)
const VALID = jwt('handed', 4_000_000_000)
const SESSION = jwt('stored', 4_000_000_001)
const NAMED = 'console.acme.example.com'
const handovers: Array<{ name: string; host: string; named: string; handed: string; token: string | null }> = [
  { name: 'the token of the order while it is valid', host: HOST, named: NAMED, handed: VALID, token: VALID },
  { name: 'the session, for the console the server named', host: HOST, named: NAMED, handed: ENDED, token: SESSION },
  { name: 'no session for an unrelated host', host: 'https://console.other.example.net', named: NAMED, handed: ENDED, token: null },
  { name: 'no session for the named host on another port', host: `${HOST}:8443`, named: NAMED, handed: ENDED, token: null },
  { name: 'no session for a longer name that begins the same', host: `${HOST}.example.net`, named: NAMED, handed: ENDED, token: null },
  { name: 'no session while the server has named no host', host: HOST, named: '', handed: ENDED, token: null },
]
for (const h of handovers) {
  test(`the console handover: ${h.name}`, async ({ page, context }) => {
    const backend = new Backend()
    await backend.serve(context)
    backend.valid.add(SESSION)
    backend.ready = true
    await context.addInitScript(([session, named]) => {
      if (!location.pathname.startsWith('/launching')) return
      localStorage.setItem('org-token', session)
      localStorage.setItem('org-refresh-token', 'r-1')
      if (named) localStorage.setItem('org-active-console-host', named)
    }, [SESSION, h.named])
    const opened: string[] = []
    await context.route((url) => url.hostname.startsWith('console.'), (route) => {
      opened.push(route.request().url())
      return route.fulfill({ status: 200, contentType: 'text/html', body: '<h1>console</h1>' })
    })
    await page.goto(`/launching/?host=${encodeURIComponent(h.host)}&token=${encodeURIComponent(h.handed)}&tenant=t-1`)
    await expect(page.getByRole('heading', { name: 'console', exact: true })).toBeVisible()
    const first = new URL(opened[0])
    expect([first.origin, first.pathname]).toEqual([h.host, h.token ? '/auth/org-handover' : '/login'])
    expect(first.searchParams.get('token')).toBe(h.token)
    expect(opened.every((u) => !u.includes(SESSION) || h.token === SESSION)).toBe(true)
  })
}
