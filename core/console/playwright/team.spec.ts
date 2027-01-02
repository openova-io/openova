// The Team page of the Organization console against the real tenant service:
// every call under /organizations goes to the service that
// core/services/tenant/team_page_test.go starts over its real store
// (TestServeTheTeamPage), never to a stand-in that answers whatever is asked.
//
// It needs Go and an empty PostgreSQL, and is skipped without the service:
//
//	cd core/services/tenant && ORGANIZATIONS_TEST_PG_URL=<database> \
//	  TEAM_PAGE_LISTEN=127.0.0.1:18656 go test -run TestServeTheTeamPage .
//	cd core/console && npm run build && \
//	  TEAM_PAGE_SERVICE=http://127.0.0.1:18656 npx playwright test team

import { createHmac } from 'node:crypto'
import { test, expect, type Page } from '@playwright/test'

const SERVICE = process.env.TEAM_PAGE_SERVICE ?? ''

/** A session of person, signed with the secret of the test's service. */
function session(person: string): string {
  const part = (value: unknown) => Buffer.from(JSON.stringify(value)).toString('base64url')
  const claims = {
    sub: `u-${person}`, email: `${person}@one.example`, role: 'member', typ: 'session', sid: `s-${person}`,
    exp: Math.floor(Date.now() / 1000) + 600,
  }
  const signed = `${part({ alg: 'HS256', typ: 'JWT' })}.${part(claims)}`
  return `${signed}.${createHmac('sha256', 'team-page-test-secret').update(signed).digest('base64url')}`
}

async function openTeam(page: Page, person: string) {
  await page.addInitScript((token) => localStorage.setItem('org-token', token), session(person))
  await page.route('**/nova/api/**', async (route) => {
    const url = new URL(route.request().url())
    const path = url.pathname.replace('/nova/api', '')
    if (path.startsWith('/organizations')) {
      await route.fulfill({ response: await route.fetch({ url: SERVICE + path + url.search }) })
      return
    }
    const me = { user: { id: `u-${person}`, email: `${person}@one.example`, name: person } }
    await route.fulfill({ status: path === '/auth/me' ? 200 : 404, json: path === '/auth/me' ? me : {} })
  })
  page.on('dialog', (dialog) => void dialog.accept())
  await page.goto('/nova/team')
}

test.skip(!SERVICE, 'TEAM_PAGE_SERVICE is not set: the tenant service is not started')

test('the owner sees the members, invites a person and removes the person', async ({ page }) => {
  const record = async () => (await (await page.request.get(`${SERVICE}/record`)).json()) as Record<string, string>
  await openTeam(page, 'owner')
  const members = page.getByTestId('members')
  for (const person of ['owner', 'admin', 'member', 'viewer']) {
    await expect(members.getByText(`${person}@one.example`)).toBeVisible()
  }

  await page.getByLabel('Mail address').fill('new@one.example')
  await page.getByLabel('Role').selectOption('viewer')
  await page.getByRole('button', { name: 'Invite' }).click()
  await expect(page.getByText(/new@one.example is invited as viewer. It can be accepted until \d+ \w+ \d{4}\./)).toBeVisible()
  expect((await record())['new@one.example']).toBe('viewer')

  await page.reload()
  await expect(members.getByText('new@one.example')).toBeVisible()
  await expect(members.getByText(/It can be accepted until/)).toBeVisible()
  await page.getByRole('button', { name: 'Invite new@one.example again' }).click()
  await expect(members.getByText('new@one.example')).toHaveCount(1)
  await page.getByRole('button', { name: 'Remove new@one.example' }).click()
  await expect(page.getByText('new@one.example is no longer in your team.')).toBeVisible()
  expect(await record()).not.toHaveProperty('new@one.example')

  await page.reload()
  await expect(members.getByText('owner@one.example')).toBeVisible()
  await expect(members.getByText('new@one.example')).toHaveCount(0)
})

test('a viewer sees the members and is told that only an owner or an admin invites', async ({ page }) => {
  await openTeam(page, 'viewer')
  await expect(page.getByTestId('members').getByText('owner@one.example')).toBeVisible()
  await page.getByLabel('Mail address').fill('other@one.example')
  await page.getByRole('button', { name: 'Invite' }).click()
  await expect(page.getByText('Only the owner or an admin of this Organization can invite people.')).toBeVisible()
  await expect(page.getByTestId('members').getByText('other@one.example')).toHaveCount(0)
})
