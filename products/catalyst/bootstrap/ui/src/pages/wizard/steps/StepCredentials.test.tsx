/**
 * StepCredentials.test.tsx — vitest coverage for the credentials step.
 *
 *   • The credential inputs (CLD-122): one per credential field of the
 *     cloud profile, validated through POST /api/v1/credentials/validate;
 *     none for a profile whose source is operator.
 *
 *   • No SSH key (SOV-436): the step asks for none and calls no key
 *     generator. catalyst-api plants a key on the nodes whose private half
 *     no one holds, so the credentials alone gate Continue.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, fireEvent, cleanup, waitFor } from '@testing-library/react'
import { StepCredentials } from './StepCredentials'
import { useWizardStore } from '@/entities/deployment/store'
import { useWizardNav } from '@/shared/lib/wizardNav'
import { INITIAL_WIZARD_STATE } from '@/entities/deployment/model'
import { ENTRY, profileOf, answering, cloudRoutes, type Routes } from '@/test/fixtures/providers-routes.fixture'

// The sign-in itself has its own tests; here it succeeds on a click.
vi.mock('@/widgets/auth/PinSignInModal', () => ({
  PinSignInModal: ({ onAuthenticated }: { onAuthenticated: (email: string) => void }) => (
    <button type="button" onClick={() => onAuthenticated('owner@example.com')}>the code is right</button>
  ),
}))

beforeEach(() => {
  useWizardStore.setState({
    ...INITIAL_WIZARD_STATE,
    sovereignDomainMode: 'pool',
    sovereignPoolDomain: 'omani-works',
    sovereignSubdomain: 'omantel',
  })
  useWizardNav.setState({ nav: {} })
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

/* ── The credential fields of the cloud profile (CLD-122) ────────────── */

describe('the credential inputs of the cloud profile', () => {
  /** pack-a at site-1 chosen: the credentials alone gate Continue. */
  function chooseCloud(routes: Routes) {
    useWizardStore.setState({ provider: ENTRY.provider, installation: ENTRY.installation })
    const fetchMock = vi.fn(answering(routes))
    vi.stubGlobal('fetch', fetchMock)
    return fetchMock
  }
  const nextDisabled = () => useWizardNav.getState().nav.nextDisabled

  it('renders one input per credential field of the profile, a secret one masked', async () => {
    chooseCloud(cloudRoutes())
    render(<StepCredentials />)
    expect((await screen.findByTestId('credential-api_token')).getAttribute('type')).toBe('password')
    expect(screen.getByTestId('credential-project').getAttribute('type')).toBe('text')
    expect(screen.getByText('API token')).toBeTruthy()
    expect(nextDisabled()).toBe(true)
  })

  it('validates the credential map with the provider and installation, and then allows Continue', async () => {
    const fetchMock = chooseCloud({ ...cloudRoutes(), 'POST /v1/credentials/validate': { status: 200, body: { valid: true } } })
    render(<StepCredentials />)
    fireEvent.change(await screen.findByTestId('credential-api_token'), { target: { value: '  tok-123  ' } })
    fireEvent.click(screen.getByTestId('credentials-validate'))
    await waitFor(() => expect(useWizardStore.getState().credentialValidated).toBe(true))
    const post = fetchMock.mock.calls.find(([, init]) => init?.method === 'POST')
    expect(JSON.parse(post?.[1]?.body as string)).toEqual({
      provider: 'pack-a', installation: 'site-1', credentials: { api_token: 'tok-123' },
    })
    // Nothing is assumed about the key: without an answer there is no Continue.
    for (const a of ['yes', 'no', 'unknown']) expect((screen.getByTestId(`shared-key-${a}`) as HTMLInputElement).checked).toBe(false)
    expect(nextDisabled()).toBe(true)
    fireEvent.click(screen.getByTestId('shared-key-unknown'))
    await waitFor(() => expect(nextDisabled()).toBe(false))
    // A changed value is another key: validated and answered for again.
    fireEvent.change(screen.getByTestId('credential-project'), { target: { value: 'p-1' } })
    expect(useWizardStore.getState().credentialValidated).toBe(false)
    expect(useWizardStore.getState().credentialShared).toBeNull()
    await waitFor(() => expect(nextDisabled()).toBe(true))
  })

  it('asks for no SSH key and calls no key generator: the validated credentials alone allow Continue', async () => {
    const fetchMock = chooseCloud({ ...cloudRoutes(), 'POST /v1/credentials/validate': { status: 200, body: { valid: true } } })
    render(<StepCredentials />)
    fireEvent.change(await screen.findByTestId('credential-api_token'), { target: { value: 'tok-123' } })
    fireEvent.click(screen.getByTestId('credentials-validate'))
    await waitFor(() => expect(useWizardStore.getState().credentialValidated).toBe(true))
    fireEvent.click(screen.getByTestId('shared-key-no'))
    await waitFor(() => expect(nextDisabled()).toBe(false))
    expect(screen.queryByText(/SSH/), 'no SSH key section').toBeNull()
    expect(fetchMock.mock.calls.map(([url]) => String(url)).filter((u) => /sshkey/.test(u))).toEqual([])
    expect('sshPublicKey' in useWizardStore.getState(), 'the wizard keeps no SSH key').toBe(false)
  })

  it('a refusal that names a field shows it and keeps Continue disabled', async () => {
    chooseCloud({
      ...cloudRoutes(),
      'POST /v1/credentials/validate': { status: 400, body: { valid: false, field: 'api_token', message: 'API token does not match the pattern' } },
    })
    render(<StepCredentials />)
    fireEvent.change(await screen.findByTestId('credential-api_token'), { target: { value: 'short' } })
    fireEvent.click(screen.getByTestId('credentials-validate'))
    expect((await screen.findByRole('alert')).textContent).toContain('api_token: API token does not match the pattern')
    expect(useWizardStore.getState().credentialValidated).toBe(false)
    expect(nextDisabled()).toBe(true)
  })

  it('without a session it offers the sign-in, and validates again after it', async () => {
    const routes: Routes = { ...cloudRoutes(), 'POST /v1/credentials/validate': { status: 401, body: { error: 'unauthenticated' } } }
    chooseCloud(routes)
    render(<StepCredentials />)
    fireEvent.change(await screen.findByTestId('credential-api_token'), { target: { value: 'tok-123' } })
    fireEvent.click(screen.getByTestId('credentials-validate'))
    expect((await screen.findByRole('alert')).textContent).toContain('Sign in to validate')
    expect(nextDisabled()).toBe(true)
    routes['POST /v1/credentials/validate'] = { status: 200, body: { valid: true } }
    fireEvent.click(screen.getByTestId('credentials-sign-in'))
    fireEvent.click(await screen.findByText('the code is right'))
    await waitFor(() => expect(useWizardStore.getState().credentialValidated).toBe(true))
    expect(screen.queryByText('the code is right')).toBeNull()
  })

  it('a server that does not answer reads as the one sentence of the API, once', async () => {
    const message = 'the server does not answer: check that it is switched on'
    chooseCloud({ ...cloudRoutes(), 'POST /v1/credentials/validate': { status: 503, body: { valid: false, message } } })
    render(<StepCredentials />)
    fireEvent.change(await screen.findByTestId('credential-api_token'), { target: { value: 'tok-123' } })
    fireEvent.click(screen.getByTestId('credentials-validate'))
    const text = (await screen.findByRole('alert')).textContent ?? ''
    expect(text.split(message)).toHaveLength(2)
    expect(text).not.toContain('transient')
    expect(nextDisabled()).toBe(true)
  })

  it('a role that may not try reads so, and can sign in as another person', async () => {
    const routes: Routes = {
      ...cloudRoutes(),
      'POST /v1/credentials/validate': { status: 403, body: { error: 'read-only-session', detail: 'a viewer may read' } },
    }
    chooseCloud(routes)
    render(<StepCredentials />)
    fireEvent.change(await screen.findByTestId('credential-api_token'), { target: { value: 'tok-123' } })
    fireEvent.click(screen.getByTestId('credentials-validate'))
    const text = (await screen.findByRole('alert')).textContent
    expect(text).toContain('Your role may not try this server')
    expect(text).toContain('a viewer may read')
    expect(nextDisabled()).toBe(true)
    routes['POST /v1/credentials/validate'] = { status: 200, body: { valid: true } }
    fireEvent.click(screen.getByTestId('credentials-sign-in'))
    fireEvent.click(await screen.findByText('the code is right'))
    await waitFor(() => expect(useWizardStore.getState().credentialValidated).toBe(true))
  })

  it('a profile that takes the operator credentials asks for none', async () => {
    chooseCloud(cloudRoutes([ENTRY], profileOf({ credentials: { source: 'operator', fields: [{ key: 'socket', label: 'Socket', secret: false, required: false }] } })))
    render(<StepCredentials />)
    await screen.findByTestId('credentials-operator')
    expect(screen.queryByTestId('credential-socket')).toBeNull()
    expect(screen.queryByTestId('shared-key-question')).toBeNull()
    await waitFor(() => expect(nextDisabled()).toBe(false))
  })

  it('a profile that takes either allows Continue with nothing typed, and asks for validation once a value is typed', async () => {
    chooseCloud(cloudRoutes([ENTRY], profileOf({ credentials: { source: 'either', fields: profileOf().credentials.fields } })))
    render(<StepCredentials />)
    expect((await screen.findByTestId('credentials-section')).textContent).toContain("leave every field empty to provision with the operator's credentials")
    await waitFor(() => expect(nextDisabled()).toBe(false))
    expect(screen.queryByTestId('shared-key-question')).toBeNull()
    fireEvent.change(screen.getByTestId('credential-api_token'), { target: { value: 'tok-123' } })
    expect(screen.getByTestId('shared-key-question')).toBeTruthy()
    await waitFor(() => expect(nextDisabled()).toBe(true))
  })
})
