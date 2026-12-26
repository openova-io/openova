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
 */

import { test, expect, type Locator } from '@playwright/test'

interface Painted {
  /** Alpha of the background, 0 to 1. */
  alpha: number
  /** WCAG 2.2 contrast ratio of the text against the background. */
  contrast: number
}

/**
 * The computed colours, resolved to sRGB bytes by a canvas, so that the test
 * does not depend on the notation (rgb, oklch, color-mix) the browser reports.
 */
async function painted(button: Locator): Promise<Painted> {
  return button.evaluate((el) => {
    const canvas = document.createElement('canvas')
    canvas.width = canvas.height = 1
    const ctx = canvas.getContext('2d', { willReadFrequently: true })!
    const bytes = (color: string) => {
      ctx.clearRect(0, 0, 1, 1)
      ctx.fillStyle = color
      ctx.fillRect(0, 0, 1, 1)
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
    const [high, low] = [luminance(bytes(style.color)), luminance(fill)].sort((a, b) => b - a)
    return { alpha: fill[3] / 255, contrast: (high + 0.05) / (low + 0.05) }
  })
}

async function expectReadableFill(button: Locator, state: string) {
  const { alpha, contrast } = await painted(button)
  expect(alpha, `${state}: the button has a fill`).toBe(1)
  expect(contrast, `${state}: text against the fill`).toBeGreaterThanOrEqual(4.5)
}

for (const theme of ['dark', 'light'] as const) {
  test(`the primary button is filled and readable in the ${theme} theme`, async ({ page }) => {
    await page.addInitScript((t) => localStorage.setItem('oo-theme', t), theme)
    await page.goto('/login')
    // The colour change is animated; read the end colours, not a step between.
    await page.addStyleTag({ content: '* { transition: none !important }' })

    await page.getByTestId('login-email').fill('person@example.com')
    const button = page.getByTestId('login-submit')
    await expect(button).toBeEnabled()
    await expect(page.locator('html')).toHaveAttribute('data-theme', theme)

    await expectReadableFill(button, 'at rest')
    const rest = await button.evaluate((el) => getComputedStyle(el).backgroundColor)

    await button.hover()
    await expectReadableFill(button, 'under the pointer')
    expect(
      await button.evaluate((el) => getComputedStyle(el).backgroundColor),
      'the pointer changes the fill',
    ).not.toBe(rest)

    await page.mouse.down()
    await expectReadableFill(button, 'pressed')
    // Leave the button before the release, so that no code is asked for.
    await page.mouse.move(0, 0)
    await page.mouse.up()
  })
}
