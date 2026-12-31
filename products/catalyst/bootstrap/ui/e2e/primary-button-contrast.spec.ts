/**
 * primary-button-contrast.spec.ts: the contract of the design tokens against
 * the stylesheet the browser really gets.
 *
 * What a user saw before this test existed: "Send code" on the sign-in page
 * was plain text without a fill. The button's class wrote the token as a bare
 * custom property in square brackets, the Tailwind 3 shorthand. Tailwind 4
 * copies such a value into the rule as it stands, without var() around it, so
 * the browser drops the declaration. No unit test can see that: jsdom loads no
 * stylesheet. This one asks the browser for the computed colours.
 *
 * For each theme, at rest, under the pointer and pressed:
 *   - the primary button's background is not transparent;
 *   - its text has at least 4.5:1 against it (WCAG 2.2 AA, 1.4.3).
 *
 * The filled buttons of the resource list and of the apply page do not use the
 * shared button component, so they are held to the same contract here. So are
 * the text of the converging pill in the header of every console page and the
 * hint texts of the sign-in dialog.
 */

import { test, expect, type Locator, type Page } from '@playwright/test'

interface Painted {
  /** Alpha of the element's own background, 0 to 1. */
  alpha: number
  /** WCAG 2.2 contrast ratio of the text against the ground the user sees. */
  contrast: number
}

/**
 * The computed colours, resolved to sRGB bytes by a canvas, so that the test
 * does not depend on the notation (rgb, oklch, color-mix) the browser reports.
 * A translucent background is laid over those of the elements around it, and a
 * translucent text over that ground. `pseudo` reads the text of a pseudo
 * element, such as a field's placeholder.
 */
async function painted(element: Locator, pseudo?: string): Promise<Painted> {
  return element.evaluate((el, pseudoElement) => {
    const canvas = document.createElement('canvas')
    canvas.width = canvas.height = 1
    const ctx = canvas.getContext('2d', { willReadFrequently: true })!
    const bytes = (...layers: string[]) => {
      ctx.clearRect(0, 0, 1, 1)
      for (const color of layers) {
        ctx.fillStyle = color
        ctx.fillRect(0, 0, 1, 1)
      }
      return Array.from(ctx.getImageData(0, 0, 1, 1).data)
    }
    const luminance = (rgb: number[]) => {
      const [r, g, b] = rgb.slice(0, 3).map((byte) => {
        const c = byte / 255
        return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4
      })
      return 0.2126 * r + 0.7152 * g + 0.0722 * b
    }
    const style = getComputedStyle(el)
    const fill = bytes(style.backgroundColor)
    const layers: string[] = []
    for (let node: Element | null = el; node; node = node.parentElement) {
      layers.unshift(getComputedStyle(node).backgroundColor)
    }
    const ground = bytes(...layers)
    const text = bytes(...layers, getComputedStyle(el, pseudoElement).color)
    const [high, low] = [luminance(text), luminance(ground)].sort((a, b) => b - a)
    return { alpha: fill[3] / 255, contrast: (high + 0.05) / (low + 0.05) }
  }, pseudo)
}

async function expectReadableFill(button: Locator, state: string) {
  const { alpha, contrast } = await painted(button)
  expect(alpha, `${state}: the button has a fill`).toBe(1)
  expect(contrast, `${state}: text against the fill`).toBeGreaterThanOrEqual(4.5)
}

/** Rest, pointer and press of one button that changes its fill for each. */
async function expectReadableInEveryState(page: Page, button: Locator) {
  await expectReadableFill(button, 'at rest')
  const rest = await button.evaluate((el) => getComputedStyle(el).backgroundColor)

  await button.hover()
  await expectReadableFill(button, 'under the pointer')
  expect(
    await button.evaluate((el) => getComputedStyle(el).backgroundColor),
    'the pointer changes the fill',
  ).not.toBe(rest)
  // An opacity would blend text and fill with the ground behind the button.
  await expect(button).toHaveCSS('opacity', '1')

  await page.mouse.down()
  await expectReadableFill(button, 'pressed')
  // Leave the button before the release, so that it is not clicked.
  await page.mouse.move(0, 0)
  await page.mouse.up()
}

/**
 * Opens a page in one theme, with an empty answer for every call; `statuses`
 * gives the calls whose path ends so another status than 200. The router
 * mounts these pages in the catalyst-zero mode only, and the check starts the
 * dev server in the sovereign mode, so the mode is replaced in the one module
 * that reads it.
 */
async function openPage(
  page: Page,
  theme: string,
  path: string,
  statuses: Record<string, number> = {},
) {
  await page.addInitScript((t) => localStorage.setItem('oo-theme', t), theme)
  await page.route(/\/src\/shared\/constants\/env\.ts/, async (route) => {
    const response = await route.fetch()
    const body = (await response.text()).replace(
      /("VITE_CATALYST_MODE":\s*)"sovereign"/,
      '$1"catalyst-zero"',
    )
    await route.fulfill({ response, body })
  })
  await page.route(/\/api\/v1\//, (route) => {
    const { pathname } = new URL(route.request().url())
    const call = Object.keys(statuses).find((end) => pathname.endsWith(end))
    return route.fulfill({ status: call ? statuses[call] : 200, json: { items: [] } })
  })
  await page.goto(path)
  await page.addStyleTag({ content: '* { transition: none !important }' })
  await expect(page.locator('html')).toHaveAttribute('data-theme', theme)
}

/**
 * Opens the sign-in dialog of the wizard in one theme. `issueStatus` is the
 * API's answer to "Send PIN": 200 leads to the code, 404 to a sign-in link.
 */
async function openSignInDialog(page: Page, theme: string, issueStatus: number) {
  await openPage(page, theme, '/wizard', { '/whoami': 401, '/auth/pin/issue': issueStatus })
  await page.getByTestId('profile-menu-signin').click()
  return page.getByRole('dialog')
}

async function expectReadableHint(hint: Locator, name: string, pseudo?: string) {
  await expect(hint).toBeVisible()
  const { contrast } = await painted(hint, pseudo)
  expect.soft(contrast, name).toBeGreaterThanOrEqual(4.5)
}

for (const theme of ['dark', 'light'] as const) {
  test(`the hints of the sign-in dialog are readable in the ${theme} theme`, async ({ page }) => {
    const dialog = await openSignInDialog(page, theme, 200)
    const email = page.getByTestId('pin-modal-email-input')
    await expect(email).toHaveAttribute('placeholder', /.+/)
    await expectReadableHint(email, 'the example address in the field', '::placeholder')

    await email.fill('person@example.com')
    await page.getByTestId('pin-modal-submit-email').click()
    await expectReadableHint(dialog.getByText('We sent a 6-digit code to'), 'where the code went')
    await expectReadableHint(dialog.getByText('check your spam folder'), 'how long the code lives')
  })

  test(`the hints about a sign-in link are readable in the ${theme} theme`, async ({ page }) => {
    const dialog = await openSignInDialog(page, theme, 404)
    await page.getByTestId('pin-modal-email-input').fill('person@example.com')
    await page.getByTestId('pin-modal-submit-email').click()
    await expectReadableHint(dialog.getByText('We sent a sign-in link to'), 'where the link went')
    await expectReadableHint(dialog.getByText('Click the link in your email'), 'what to do next')
  })

  test(`the primary button is filled and readable in the ${theme} theme`, async ({ page }) => {
    await page.addInitScript((t) => localStorage.setItem('oo-theme', t), theme)
    await page.goto('/login')
    // The colour change is animated; read the end colours, not a step between.
    await page.addStyleTag({ content: '* { transition: none !important }' })

    await page.getByTestId('login-email').fill('person@example.com')
    const button = page.getByTestId('login-submit')
    await expect(button).toBeEnabled()
    await expect(page.locator('html')).toHaveAttribute('data-theme', theme)

    await expectReadableInEveryState(page, button)
  })

  test(`the active kind of the resource list is readable in the ${theme} theme`, async ({ page }) => {
    await openPage(page, theme, '/app/example/resources')
    const tab = page.getByTestId('resources-kind-tab-pods')
    await expect(tab).toHaveAttribute('aria-selected', 'true')
    await expectReadableFill(tab, 'at rest')
    await tab.hover()
    await expectReadableFill(tab, 'under the pointer')
  })

  test(`"Apply YAML" of the resource list is readable in the ${theme} theme`, async ({ page }) => {
    await openPage(page, theme, '/app/example/resources')
    await expectReadableInEveryState(page, page.getByTestId('resources-apply-cta'))
  })

  test(`the converging pill is readable in the ${theme} theme`, async ({ page }) => {
    // An answer without a status reads as converging, never as ready.
    await openPage(page, theme, '/app/example/resources')
    const pill = page.getByTestId('readiness-chip')
    await expect(pill).toHaveAttribute('data-state', 'converging')
    const { alpha, contrast } = await painted(pill)
    expect(alpha, 'the pill has a tint').toBeGreaterThan(0)
    expect(contrast, 'text against the tint').toBeGreaterThanOrEqual(4.5)
  })

  test(`"Apply" of the apply page is readable in the ${theme} theme`, async ({ page }) => {
    await openPage(page, theme, '/app/example/resources/apply')
    await page.getByTestId('apply-yaml-editor').fill('kind: ConfigMap')
    const button = page.getByTestId('apply-submit')
    await expect(button).toBeEnabled()
    await expectReadableInEveryState(page, button)
  })
}
