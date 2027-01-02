// Who only reads an Organization is offered no button that installs, upgrades
// or removes an application, against the real tenant service, which says the
// role (ACC-671); and an owner gives a member the Environments in which he
// changes them. team.spec.ts says how to start the service, and is skipped
// without it, as this one.

import { test, expect, type Page } from '@playwright/test'

import { SERVICE, signIn } from './service'

const wordpress = { id: 'wp', slug: 'wordpress', name: 'WordPress', kind: 'business', dependencies: [] }
const nextcloud = { id: 'nc', slug: 'nextcloud', name: 'Nextcloud', kind: 'business', dependencies: [] }

/** Opens path as person. The Organization is the service's own, with WordPress installed in it. */
async function open(page: Page, person: string, path: string) {
  await signIn(page, person)
  await page.route('**/nova/api/catalog/apps', (route) => route.fulfill({ json: [wordpress, nextcloud] }))
  await page.route('**/nova/api/organizations', async (route) => {
    const response = await route.fetch({ url: `${SERVICE}/organizations` })
    const organizations = (await response.json()) as object[]
    await route.fulfill({ response, json: organizations.map((o) => ({ ...o, apps: ['wp'] })) })
  })
  await page.goto(path)
}

const buttons = (page: Page) => page.getByRole('button', { name: /^(\+ )?(install|upgrade|remove|add to organization)\b/i })

test.skip(!SERVICE, 'TEAM_PAGE_SERVICE is not set: the tenant service is not started')

for (const [person, changes] of [['viewer', false], ['member', false], ['admin', true]] as const) {
  test(`${person}: ${changes ? 'the buttons are there' : 'no button installs, upgrades or removes'}`, async ({ page }) => {
    await open(page, person, '/nova/app?slug=wordpress')
    await expect(page.getByRole('heading', { name: 'WordPress' }).first()).toBeVisible()
    await expect(page.getByText(/Installing into Acme/)).toBeVisible()
    await expect(buttons(page)).toHaveCount(changes ? 1 : 0)

    await page.goto('/nova/app?slug=nextcloud')
    await expect(page.getByText(/Installing into Acme/)).toBeVisible()
    await expect(buttons(page)).toHaveCount(changes ? 1 : 0)

    await page.goto('/nova/apps')
    await page.getByRole('button', { name: /Catalog/ }).click()
    await expect(page.getByText('Nextcloud').first()).toBeVisible()
    await expect(page.getByText('WordPress').first()).toBeVisible()
    if (changes) await expect(buttons(page).first()).toBeAttached()
    else await expect(buttons(page)).toHaveCount(0)
  })
}

test('the owner names the Environments of a member, and takes one away', async ({ page }) => {
  await signIn(page, 'owner')
  await page.goto('/nova/team')
  const members = page.getByTestId('members')
  await expect(members.getByText('Reads only.')).toBeVisible()
  await page.getByRole('button', { name: 'Environments of member@one.example' }).click()
  await members.getByLabel('dev').check()
  await members.getByLabel('prod').check()
  await members.getByRole('button', { name: 'Save' }).click()
  await expect(members.getByText('Installs, upgrades and removes applications in dev, prod. Reads everywhere else.')).toBeVisible()

  await page.reload()
  await page.getByRole('button', { name: 'Environments of member@one.example' }).click()
  await members.getByLabel('dev').uncheck()
  await members.getByRole('button', { name: 'Save' }).click()
  await page.reload()
  await expect(members.getByText('Installs, upgrades and removes applications in prod. Reads everywhere else.')).toBeVisible()
})
