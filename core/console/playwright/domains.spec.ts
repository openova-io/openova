// The Domains page of the Organization console shows the Organization's
// domains, says when there are none, and says when they could not be read.
//
// The stub answers like the real services: the domain service serves the list
// at /domain/domains/{organization id} only (core/services/domain/handlers/
// routes.go), so a page that asks any other path gets its 404.

import { test, expect, type Page } from '@playwright/test'

const ORG = {
  id: 'org-1',
  name: 'Example Org',
  slug: 'example-org',
  plan_id: 'm',
  apps: [],
  status: 'active',
  created_at: '2026-01-01T00:00:00Z',
}

const TWO_DOMAINS = [
  { id: 'd-2', tenant_id: ORG.id, type: 'byod', domain: 'www.example.com', tld: '', subdomain: '', dns_status: 'pending' },
  { id: 'd-1', tenant_id: ORG.id, type: 'subdomain', domain: 'shop.example.org', tld: 'example.org', subdomain: 'shop', dns_status: 'verified' },
]

type Answer = { status: number; body: unknown }

// Opens the page as a signed-in member of ORG. Returns the paths the page
// asked of the domain service.
async function openDomains(page: Page, list: Answer): Promise<string[]> {
  const asked: string[] = []
  await page.addInitScript(() => localStorage.setItem('org-token', 'test-session'))
  await page.route('**/nova/api/**', async (route) => {
    const url = new URL(route.request().url())
    const path = url.pathname.replace('/nova/api', '')
    let answer: Answer = { status: 404, body: { error: 'not found' } }
    if (path === '/auth/me') {
      answer = { status: 200, body: { user: { id: 'u-1', email: 'user@example.com', name: 'User' } } }
    } else if (path === '/organizations') {
      answer = { status: 200, body: [ORG] }
    } else if (path.startsWith('/domain/')) {
      asked.push(path + url.search)
      if (path === `/domain/domains/${ORG.id}`) answer = list
    }
    await route.fulfill({
      status: answer.status,
      contentType: 'application/json',
      body: JSON.stringify(answer.body),
    })
  })
  await page.goto('/nova/domains')
  await expect(page.getByText('Default subdomain')).toBeVisible()
  return asked
}

const rows = (page: Page) => page.getByTestId('domain-row')
const empty = (page: Page) => page.getByTestId('domains-empty')
const failed = (page: Page) => page.getByTestId('domains-error')

test('two domains: both are listed with their kind and DNS status', async ({ page }) => {
  const asked = await openDomains(page, { status: 200, body: TWO_DOMAINS })

  await expect(page.getByText('www.example.com')).toBeVisible()
  await expect(rows(page)).toHaveCount(2)
  await expect(rows(page).nth(0)).toContainText('Custom domain')
  await expect(rows(page).nth(0)).toContainText('pending')
  await expect(rows(page).nth(1)).toContainText('shop.example.org')
  await expect(rows(page).nth(1)).toContainText('Subdomain')
  await expect(rows(page).nth(1)).toContainText('verified')
  await expect(empty(page)).toHaveCount(0)
  await expect(failed(page)).toHaveCount(0)
  // One Organization, one read: the page does not ask again by itself.
  expect(asked).toEqual([`/domain/domains/${ORG.id}`])
})

test('no domain: the page says that the list is empty', async ({ page }) => {
  await openDomains(page, { status: 200, body: [] })

  await expect(empty(page)).toBeVisible()
  await expect(rows(page)).toHaveCount(0)
  await expect(failed(page)).toHaveCount(0)
})

test('failing service: the page says that the list could not be read', async ({ page }) => {
  await openDomains(page, { status: 500, body: { error: 'failed to list domains' } })

  await expect(failed(page)).toBeVisible()
  await expect(rows(page)).toHaveCount(0)
  // A failure is never shown as "no domains".
  await expect(empty(page)).toHaveCount(0)
})
