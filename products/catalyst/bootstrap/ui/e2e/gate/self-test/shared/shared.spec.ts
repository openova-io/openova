// The self-test folder of several checks (FND-658): SELF-G08 and SELF-G09 run, SELF-G10 is not built. Each test runs
// once and counts for the checks its title begins with; the failing one is SELF-G09's alone.
import { test, expect } from '../../fixtures.ts'

test.beforeEach(() => { console.log(`shared test started: ${test.info().title}`) })

test('SELF-G08 a test of one check', async ({ page }) => {
  await page.goto('/')
  await expect(page.locator('#session')).toHaveText('session-of-run')
})

test('SELF-G09 a failing test of the check beside it', () => {
  expect('failing', 'the self-test fails here on purpose').toBe('passing')
})

test.describe('SELF-G08 SELF-G09 a block of two checks', () => {
  test('S9 counts for both', () => {})
})

test('S10 a test that names no check counts for every check of the folder', () => {})

test('SELF-G10 a test of a check that is not built does not run', () => {
  throw new Error('the test of a check the run leaves out ran')
})
