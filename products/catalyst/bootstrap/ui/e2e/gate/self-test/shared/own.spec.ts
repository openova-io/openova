// The self-test project SELF-G08: its folder is named by further checks, and it runs this file alone.
import { test, expect } from '../../fixtures.ts'

test('SELF-G08 a check runs its own specification of a shared folder', async ({ page }) => {
  await page.goto('/')
  await expect(page.locator('#host')).toHaveText('console.self-test.invalid')
})
