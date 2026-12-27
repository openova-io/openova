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

import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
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
    render(<UsersPage initialItems={[]} initialCanManage disableFetch />)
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

describe('UsersPage — the people of the Organization', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('lists the owners of the record with their role, and nobody twice', () => {
    render(
      <UsersPage
        initialOwners={[
          { email: 'owner@acme.example', role: 'owner' },
          { email: 'Alice@acme.example', role: 'admin' },
        ]}
        initialItems={[user(), user({ uuid: 'uuid-2', email: 'bob@acme.example' })]}
        disableFetch
      />,
    )
    const owner = screen.getByTestId('org-users-owner-owner@acme.example')
    expect(owner.textContent).toContain('owner')
    expect(owner.querySelector('button')).toBeNull()
    expect(screen.queryByTestId('org-users-owner-Alice@acme.example')).toBeNull()
    expect(screen.getByTestId('org-users-row-uuid-1').textContent).toContain('admin')
    expect(screen.getByTestId('org-users-row-uuid-2').textContent).toContain('member')
  })

  const answer = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })

  it('a member who is no administrator sees their own entry and no action', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => answer({ owners: [], items: [user()], canManage: false })))
    render(<UsersPage />)
    expect((await screen.findByTestId('org-users-row-uuid-1')).querySelector('button')).toBeNull()
    expect(screen.queryByTestId('org-users-new-cta')).toBeNull()
    expect(screen.getByText(/Only its administrators see and change/)).toBeTruthy()
  })

  it('an API that names no right gives none', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => answer({ owners: [], items: [user()] })))
    render(<UsersPage />)
    await screen.findByTestId('org-users-row-uuid-1')
    expect(screen.queryAllByRole('button')).toEqual([])
  })

  it('an administrator adds and deletes, and reads the sentence of a refusal', async () => {
    const detail = 'only an administrator of this Organization may add or remove its users'
    vi.stubGlobal('confirm', () => true)
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_url: string, init?: RequestInit) =>
        init?.method === 'GET'
          ? answer({ owners: [], items: [user()], canManage: true })
          : answer({ error: 'org-admin-required', detail }, 403),
      ),
    )
    render(<UsersPage />)
    fireEvent.click(await screen.findByText('Delete'))
    expect((await screen.findByTestId('org-users-error')).textContent).toBe(detail)

    fireEvent.click(screen.getByTestId('org-users-new-cta'))
    fireEvent.change(screen.getByPlaceholderText('alice@example.com'), { target: { value: 'new@acme.example' } })
    fireEvent.submit(screen.getByTestId('org-users-create-form'))
    // The form clears the first refusal before it asks.
    expect(screen.queryByTestId('org-users-error')).toBeNull()
    expect((await screen.findByTestId('org-users-error')).textContent).toBe(detail)
  })

  it('a refused list is one sentence, not an error and an empty state', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{}', { status: 403 })))
    render(<UsersPage />)
    expect(await screen.findByText(/list org users: HTTP 403/)).toBeTruthy()
    expect(screen.queryByTestId('org-users-empty')).toBeNull()
  })
})
