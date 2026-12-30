/**
 * The sign-in page as a visitor meets it, on a desk screen and on a phone.
 * No backend: the one request of the page is answered here, and every other
 * host is cut off and must not have been asked.
 */
import { expect, test, type Page } from '@playwright/test'

const ISSUE = '**/api/v1/auth/pin/issue'
const FROM_APPLICATION = 'After you sign in, you continue to the application you opened.'

async function openSignIn(page: Page, query = ''): Promise<string[]> {
  const outside: string[] = []
  const own = new URL(process.env.PLAYWRIGHT_HOST ?? 'http://localhost:5173').host
  await page.route(
    (url) => /^https?:$/.test(url.protocol) && url.host !== own,
    (route) => {
      outside.push(route.request().url())
      return route.abort()
    },
  )
  await page.goto(`login${query}`)
  await expect(page.getByTestId('login-email')).toBeVisible()
  return outside
}

async function askForCode(page: Page) {
  await page.getByTestId('login-email').fill('person@example.test')
  await page.getByTestId('login-submit').click()
}

for (const width of [1280, 390]) {
  test.describe(`sign-in page at ${width} px`, () => {
    test.use({ viewport: { width, height: 844 } })

    test('names the console, fits, and asks no outside host', async ({ page }) => {
      const outside = await openSignIn(page)
      await expect(page).toHaveTitle('Catalyst console')
      await expect(
        page.getByRole('heading', { name: 'Sign in to the Catalyst console' }),
      ).toBeVisible()
      await expect(page.getByText('OpenOva Sovereign').filter({ visible: true })).toHaveCount(1)
      await expect(page.getByTestId('login-from-application')).toHaveCount(0)

      await expect(page.getByTestId('login-submit')).toBeDisabled()
      await expect(page.getByText('Type your email address to turn on the button.')).toBeVisible()

      const size = await page
        .getByTestId('login-email')
        .evaluate((field) => parseFloat(getComputedStyle(field).fontSize))
      expect(size).toBeGreaterThanOrEqual(16)
      const overflow = await page.evaluate(
        () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
      )
      expect(overflow).toBe(0)

      await page.waitForLoadState('networkidle')
      expect(outside).toEqual([])
    })

    test('says that an application sent the visitor and shows nothing of the link', async ({
      page,
    }) => {
      const next = '/oidc/auth?client_id=call-this-number&state=made-up-state'
      await openSignIn(page, `?next=${encodeURIComponent(next)}`)
      await expect(page.getByTestId('login-from-application')).toHaveText(FROM_APPLICATION)
      const text = await page.locator('body').innerText()
      expect(text).not.toMatch(/call-this-number|made-up-state|oidc/)
    })

    test('names the application by the name the server knows', async ({ page }) => {
      await page.route('**/api/v1/auth/application?*', (route) =>
        route.fulfill({ json: { name: 'Agenity' } }),
      )
      await openSignIn(page, `?next=${encodeURIComponent('/oidc/auth?state=made-up-state')}`)
      await expect(page.getByTestId('login-from-application')).toHaveText(
        'After you sign in, you continue to Agenity.',
      )
    })

    test('leads back to the page of the application, also by keyboard', async ({ page }) => {
      await page.route('**/api/v1/auth/application?*', (route) =>
        route.fulfill({ json: { name: 'Agenity', address: 'https://app.example.test/' } }),
      )
      const next = `/oidc/auth?state=made-up-state&redirect_uri=${encodeURIComponent('https://foreign.example.test/')}`
      const outside = await openSignIn(page, `?next=${encodeURIComponent(next)}`)
      const back = page.getByRole('link', { name: 'Back to Agenity (app.example.test)', exact: true })
      await expect(back).toBeVisible()
      await expect(page.getByRole('link')).toHaveCount(1)
      expect((await back.boundingBox())!.height).toBeGreaterThanOrEqual(24)
      expect(outside).toEqual([])

      await page.route('https://app.example.test/', (route) =>
        route.fulfill({ contentType: 'text/html', body: '<h1>The application</h1>' }),
      )
      // The button is off without an address, so the link is the next stop.
      await page.getByTestId('login-email').focus()
      await page.keyboard.press('Tab')
      await expect(back).toBeFocused()
      expect(await back.evaluate((link) => getComputedStyle(link).outlineStyle)).not.toBe('none')
      await page.keyboard.press('Enter')
      await expect(page.getByRole('heading', { name: 'The application' })).toBeVisible()
      expect(page.url()).toBe('https://app.example.test/')
    })

    test('shows the whole host of the way back, also a long one', async ({ page }) => {
      // No hyphen: a browser breaks a line at a hyphen by itself.
      const host = `${'a'.repeat(60)}.${'b'.repeat(60)}.example.test`
      await page.route('**/api/v1/auth/application?*', (route) =>
        route.fulfill({ json: { name: 'Agenity', address: `https://${host}/` } }),
      )
      await openSignIn(page, `?next=${encodeURIComponent('/oidc/auth?state=made-up-state')}`)
      const back = page.getByRole('link', { name: host })
      await expect(back).toBeVisible()
      // The box of the link never grows past the form, so its text is measured.
      expect(await back.evaluate((link) => link.scrollWidth - link.clientWidth)).toBeLessThanOrEqual(0)
      const overflow = await page.evaluate(
        () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
      )
      expect(overflow).toBe(0)
    })

    test('has no way back without a registered address', async ({ page }) => {
      await page.route('**/api/v1/auth/application?*', (route) =>
        route.fulfill({ json: { name: 'Agenity', address: '' } }),
      )
      const next = `/oidc/auth?state=made-up-state&redirect_uri=${encodeURIComponent('https://foreign.example.test/')}`
      await openSignIn(page, `?next=${encodeURIComponent(next)}`)
      await expect(page.getByTestId('login-from-application')).toContainText('Agenity')
      await expect(page.getByRole('link')).toHaveCount(0)
    })

    test('says that the code is on its way, and then that its mail failed', async ({ page }) => {
      await openSignIn(page)
      let failed = false
      await page.route(ISSUE, (route) =>
        route.fulfill({ json: { ok: true, requestId: 'req-1', sent: false } }),
      )
      await page.route(`${ISSUE}/req-1`, (route) => route.fulfill({ json: { failed } }))
      await askForCode(page)
      await expect(page.getByTestId('verify-mail-state')).toHaveText(
        'Your 6-digit code is still on its way to',
      )
      failed = true
      await expect(page.getByRole('heading', { name: 'Your code was not sent' })).toBeVisible({
        timeout: 10_000,
      })
      await page.getByTestId('verify-new-code').click()
      await expect(page.getByTestId('login-email')).toBeVisible()
    })

    test('tells a failed connection and a server fault in its own words', async ({ page }) => {
      await openSignIn(page)
      await page.route(ISSUE, (route) => route.abort('connectionrefused'))
      await askForCode(page)
      await expect(page.getByRole('alert')).toHaveText(
        'We could not reach the sign-in service. Check your connection and try again.',
      )

      await page.unroute(ISSUE)
      await page.route(ISSUE, (route) =>
        route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({ error: 'pin-generation-failed', detail: 'server words' }),
        }),
      )
      await page.getByTestId('login-submit').click()
      await expect(page.getByRole('alert')).toHaveText(
        'Sign-in is not working right now. Try again in a few minutes. If it goes on, tell your administrator.',
      )
    })
  })
}
