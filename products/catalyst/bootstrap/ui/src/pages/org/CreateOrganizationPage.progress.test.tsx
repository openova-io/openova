/**
 * After "Create organization" the page follows the new Organization: the form
 * is gone (no second Create of the same name), the progress has the focus and
 * shows the state the API reports until the Organization is ready.
 */
import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'

import type { OrgProvisionRecord, SovereignParentDomain } from './org.api'

const stream = vi.hoisted(() => ({
  current: { snapshot: new Map(), status: 'open', revision: 0 } as {
    snapshot: Map<string, unknown>
    status: string
    revision: number
  },
}))

vi.mock('./org.api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('./org.api')>()),
  createOrganization: vi.fn(),
  listOrganizationRecords: vi.fn(),
}))
vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({
  useResolvedDeploymentId: () => ({ deploymentId: 'dep-1', isLoading: false }),
}))
vi.mock('@/widgets/architecture-graph/useK8sCacheStream', () => ({
  useK8sCacheStream: () => stream.current,
}))
vi.mock('@tanstack/react-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@tanstack/react-router')>()),
  Link: ({
    to,
    params,
    children,
    ...rest
  }: {
    to: string
    params?: Record<string, string>
    children: ReactNode
  }) => (
    <a href={to.replace('$org', params?.org ?? '')} {...rest}>
      {children}
    </a>
  ),
}))

import { createOrganization, listOrganizationRecords } from './org.api'
import { CreateOrganizationPage } from './CreateOrganizationPage'

const POOL: SovereignParentDomain[] = [
  { name: 'sov.example', role: 'org-pool', flipStatus: 'ready' },
]

function record(over: Partial<OrgProvisionRecord>): OrgProvisionRecord {
  return {
    org_tenant_id: 'org-1',
    state: 'pending',
    subdomain: 'acme',
    domain_mode: 'free-subdomain',
    parent_domain: 'sov.example',
    admin_email: 'owner@acme.example',
    otech_fqdn: 'sov.example',
    tenant_namespace: 'acme',
    console_host: 'console.acme.sov.example',
    steps: { vcluster: 'pending', bp_charts: 'pending', dns: 'pending' },
    ...over,
  } as OrgProvisionRecord
}

/** One event of the Organization on the resource stream. */
function organizationEvent(resourceVersion: string, phase: string) {
  stream.current = {
    snapshot: new Map([
      [
        'organization:acme@region-a',
        { metadata: { name: 'acme', resourceVersion }, status: { vcluster: { phase } } },
      ],
    ]),
    status: 'open',
    revision: stream.current.revision + 1,
  }
}

const page = () => <CreateOrganizationPage initialParentDomains={POOL} disableFetch />

async function createAcme() {
  const view = render(page())
  fireEvent.change(screen.getByTestId('org-create-subdomain'), { target: { value: 'acme' } })
  fireEvent.change(screen.getByTestId('org-create-email'), {
    target: { value: 'owner@acme.example' },
  })
  fireEvent.submit(screen.getByTestId('org-create-form'))
  await screen.findByTestId('org-create-result')
  return view
}

beforeEach(() => {
  stream.current = { snapshot: new Map(), status: 'open', revision: 0 }
  vi.mocked(createOrganization).mockReset().mockResolvedValue(record({}))
  vi.mocked(listOrganizationRecords).mockReset().mockResolvedValue([record({})])
})
afterEach(cleanup)

describe('CreateOrganizationPage after a successful create', () => {
  it('leaves no second Create and gives the progress the focus', async () => {
    await createAcme()
    expect(screen.queryByTestId('org-create-submit')).toBeNull()
    expect(screen.queryByTestId('org-create-form')).toBeNull()
    // The page moves the focus in an effect, which can run after the paint that
    // findByTestId saw.
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByTestId('org-create-result')),
    )
    expect(createOrganization).toHaveBeenCalledTimes(1)
    expect(
      screen.getByTestId('org-create-result-title').closest('[aria-live="polite"]'),
    ).not.toBeNull()
    expect(screen.queryByTestId('org-create-result-open')).toBeNull()
  })

  it('shows the state the API reports after each event, until ready', async () => {
    const view = await createAcme()
    expect(screen.getByTestId('org-create-step-dns-pending')).toBeTruthy()

    vi.mocked(listOrganizationRecords).mockResolvedValue([
      record({ steps: { vcluster: 'pending', bp_charts: 'done', dns: 'done' } as never }),
    ])
    organizationEvent('2', 'Provisioning')
    view.rerender(page())
    await screen.findByTestId('org-create-step-dns-done')
    expect(screen.getByTestId('org-create-result').dataset.state).toBe('provisioning')

    vi.mocked(listOrganizationRecords).mockResolvedValue([
      record({
        state: 'done',
        steps: { vcluster: 'done', bp_charts: 'done', dns: 'done' } as never,
      }),
    ])
    organizationEvent('3', 'Provisioning')
    view.rerender(page())
    const open = await screen.findByTestId('org-create-result-open')
    expect(open.getAttribute('href')).toBe('/organizations/acme')
    expect(screen.getByTestId('org-create-result-title').textContent).toBe('acme is ready')
  })

  it('is ready when the Organization itself says so and the record lags', async () => {
    const view = await createAcme()
    organizationEvent('4', 'Ready')
    view.rerender(page())
    await screen.findByTestId('org-create-result-open')
  })

  it('names a failed Organization and keeps the last state when a read fails', async () => {
    const view = await createAcme()
    vi.mocked(listOrganizationRecords).mockRejectedValue(new Error('HTTP 503'))
    organizationEvent('5', 'Failed')
    view.rerender(page())
    await waitFor(() =>
      expect(screen.getByTestId('org-create-result').dataset.state).toBe('failed'),
    )
    expect(screen.getByTestId('org-create-step-dns-pending')).toBeTruthy()
    expect(screen.queryByTestId('org-create-result-open')).toBeNull()
  })
})
