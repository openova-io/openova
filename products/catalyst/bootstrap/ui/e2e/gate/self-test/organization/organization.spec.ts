// The self-test folder of the tests with an Organization of their own (FND-658). The late tests stand first here and
// must run last; SELF-G17 hits its time limit, SELF-G18 passes but its Organization never goes.
import { expect, consoleURL } from '../../fixtures.ts'
import { askOrganization, test } from '../../access/helpers.ts'
import { LATE } from '../../checks.ts'
import { ownSlug } from '../../own-organization.ts'

test.beforeEach(() => { console.log(`test started: ${test.info().title}`) })

test('SELF-G17 a test that hits its time limit', { tag: LATE }, async ({ page, removeAtEnd }) => {
  test.setTimeout(3_000)
  const slug = ownSlug('g08')
  removeAtEnd(slug)
  await askOrganization(page, slug)
  await new Promise(() => {})
})

test('SELF-G18 a test that passes and leaves its Organization', { tag: LATE }, async ({ page, removeAtEnd }) => {
  const slug = ownSlug('g09-b')
  removeAtEnd(slug)
  await askOrganization(page, slug)
})

test('SELF-G19 a short test of the same folder', async ({ page }) => {
  expect((await page.request.get(consoleURL('/'))).status()).toBe(200)
})
