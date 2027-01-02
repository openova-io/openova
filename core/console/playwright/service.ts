// The tenant service that core/services/tenant/team_page_test.go starts, for the
// specs that open a page against it: every call under /organizations goes there.

import { createHmac } from 'node:crypto'
import type { Page } from '@playwright/test'

export const SERVICE = process.env.TEAM_PAGE_SERVICE ?? ''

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

/** The page of a browser in which person is signed in; the other services answer nothing. */
export async function signIn(page: Page, person: string) {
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
}
