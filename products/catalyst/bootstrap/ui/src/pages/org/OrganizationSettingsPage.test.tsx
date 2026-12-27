/**
 * OrganizationSettingsPage.test.tsx (ACC-623): an owner reads and changes the
 * settings of the own Organization, everyone else reads them, and a refusal
 * or a change that is not applied yet is said in a sentence.
 */
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { OrganizationSettingsPage } from './OrganizationSettingsPage'

const ACME = {
  slug: 'acme',
  displayName: 'Acme',
  defaultEnvironmentType: 'prod',
  address: 'acme.example.com',
  tier: 'small',
  role: 'owner',
  canEdit: true,
}

interface Answer {
  status: number
  body: unknown
}

function renderWith(read: Answer, write: Answer = { status: 500, body: {} }) {
  const calls: { method: string; url: string; body: unknown }[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
      const method = init?.method ?? 'GET'
      calls.push({ method, url: String(url), body: init?.body ? JSON.parse(String(init.body)) : null })
      const a = method === 'PUT' ? write : read
      return new Response(JSON.stringify(a.body), { status: a.status, headers: { 'Content-Type': 'application/json' } })
    }),
  )
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <OrganizationSettingsPage />
    </QueryClientProvider>,
  )
  return () => calls.filter((c) => c.method === 'PUT')
}

const nameField = async () => (await screen.findByTestId('org-settings-display-name')) as HTMLInputElement
const saveButton = () => screen.getByTestId('org-settings-save') as HTMLButtonElement

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('OrganizationSettingsPage', () => {
  it('sends an owner\'s change alone and shows the settings the API answers', async () => {
    const writes = renderWith({ status: 200, body: ACME }, { status: 200, body: { ...ACME, displayName: 'Acme Books' } })
    const name = await nameField()
    expect(name.value).toBe('Acme')
    expect(screen.getByTestId('org-settings-address').textContent).toBe('acme.example.com')
    expect(saveButton().disabled).toBe(true)

    fireEvent.change(name, { target: { value: ' Acme Books ' } })
    fireEvent.click(saveButton())

    expect(await screen.findByTestId('org-settings-saved')).toBeTruthy()
    expect(writes()).toHaveLength(1)
    expect(writes()[0].url).toContain('/v1/org/settings')
    expect(writes()[0].body).toEqual({ displayName: 'Acme Books' })
    expect((await nameField()).value).toBe('Acme Books')
  })

  it('says that a recorded change is not in effect yet, and takes no second one', async () => {
    renderWith({ status: 200, body: ACME }, { status: 202, body: { changeId: 'c1' } })
    await nameField()
    fireEvent.change(screen.getByTestId('org-settings-environment-type'), { target: { value: 'dev' } })
    fireEvent.click(saveButton())
    expect(await screen.findByTestId('org-settings-applying')).toBeTruthy()
    expect(saveButton().disabled).toBe(true)
  })

  it('says why a change is refused and keeps what was typed', async () => {
    renderWith({ status: 200, body: ACME }, { status: 403, body: { error: 'org-owner-required', detail: 'Only an owner changes this.' } })
    fireEvent.change(await nameField(), { target: { value: 'Other' } })
    fireEvent.click(saveButton())
    expect((await screen.findByTestId('org-settings-save-error')).textContent).toContain('Only an owner changes this.')
    expect((await nameField()).value).toBe('Other')
  })

  it('offers no form to a person who is not an owner', async () => {
    renderWith({ status: 200, body: { ...ACME, role: 'viewer', canEdit: false } })
    expect(await screen.findByTestId('org-settings-read-only')).toBeTruthy()
    expect(screen.getByTestId('org-settings-environment-type-value').textContent).toBe('Production')
    expect(screen.queryByTestId('org-settings-save')).toBeNull()
  })

  it('says that the settings could not be read', async () => {
    renderWith({ status: 404, body: { error: 'org-not-found', detail: 'The Organization has no record.' } })
    await waitFor(() => expect(screen.getByTestId('org-settings-error').textContent).toContain('The Organization has no record.'))
  })
})
