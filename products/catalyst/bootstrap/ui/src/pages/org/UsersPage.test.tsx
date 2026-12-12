/**
 * UsersPage.test.tsx — Organization-tier user CRUD page coverage (issue #802).
 *
 *   • Page heading + CTA render
 *   • Empty-state renders when no items
 *   • Populated table renders one row per user
 *   • The provisioning progress indicator renders the one Keycloak
 *     step's pending/done/failed badge per the response shape, and no
 *     gateway-key or key-Secret step
 */

import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import { UsersPage } from './UsersPage'
import type { OrgUser } from './org.api'

afterEach(() => cleanup())

function user(overrides: Partial<OrgUser> = {}): OrgUser {
  return {
    uuid: 'uuid-1',
    email: 'alice@acme.example',
    state: 'done',
    created_at: '2026-05-04T12:00:00Z',
    updated_at: '2026-05-04T12:00:00Z',
    steps: { kc: 'done' },
    ...overrides,
  }
}

describe('UsersPage', () => {
  it('renders heading + new-user CTA', () => {
    render(<UsersPage initialItems={[]} disableFetch />)
    expect(screen.getByText('Users')).toBeTruthy()
    expect(screen.getByTestId('org-users-new-cta')).toBeTruthy()
  })

  it('renders empty state when no users', () => {
    render(<UsersPage initialItems={[]} disableFetch />)
    expect(screen.getByTestId('org-users-empty')).toBeTruthy()
  })

  it('renders one row per user with all-done step indicators', () => {
    render(
      <UsersPage
        initialItems={[user(), user({ uuid: 'uuid-2', email: 'bob@acme.example' })]}
        disableFetch
      />,
    )
    expect(screen.getByTestId('org-users-row-uuid-1')).toBeTruthy()
    expect(screen.getByTestId('org-users-row-uuid-2')).toBeTruthy()
    // Each row carries exactly one step badge: Keycloak, done.
    expect(screen.getAllByTestId(/^org-step-keycloak-done$/).length).toBe(2)
    expect(screen.queryAllByTestId(/^org-step-/).length).toBe(2)
  })

  it('renders pending/done/failed badges from response shape', () => {
    const pending: OrgUser = user({
      uuid: 'pending',
      state: 'pending',
      last_error: 'kc_create:transient:HTTP 502',
      steps: { kc: 'pending' },
    })
    const done: OrgUser = user({ uuid: 'done', email: 'bob@acme.example' })
    const failed: OrgUser = user({
      uuid: 'failed',
      email: 'carol@acme.example',
      state: 'failed',
      last_error: 'kc_create:terminal:keycloak client not wired',
      steps: { kc: 'failed' },
    })
    render(<UsersPage initialItems={[pending, done, failed]} disableFetch />)
    const badge = (uuid: string) =>
      screen.getByTestId(`org-users-row-${uuid}`).querySelectorAll('[data-testid^="org-step-"]')
    expect(Array.from(badge('pending'), (b) => b.getAttribute('data-testid'))).toEqual(['org-step-keycloak-pending'])
    expect(Array.from(badge('done'), (b) => b.getAttribute('data-testid'))).toEqual(['org-step-keycloak-done'])
    expect(Array.from(badge('failed'), (b) => b.getAttribute('data-testid'))).toEqual(['org-step-keycloak-failed'])
    expect(screen.queryAllByTestId(/^org-step-/).length).toBe(3)
  })
})
