/**
 * SettingsTab.test.tsx — unit tests for EPIC-2 slice O (#1097)
 * SettingsTab. Uses initialApp + disableNetwork seams to bypass
 * fetches.
 */
import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

import { SettingsTab } from './SettingsTab'

function withProviders(node: React.ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return <QueryClientProvider client={qc}>{node}</QueryClientProvider>
}

const sampleApp = {
  name: 'wp-prod',
  namespace: 'acme',
  phase: 'Ready',
  spec: {
    blueprintRef: { name: 'bp-wordpress', version: '1.2.3' },
    parameters: { domain: 'shop.acme.com' },
    placement: 'single-region',
    regions: ['hz-fsn-rtz-prod'],
    environmentRef: 'acme-prod',
  },
}

const boundParameters = {
  bindings: {
    db: { capability: 'postgres', implementation: 'bp-postgres-managed' },
    audit: { capability: 'postgres', implementation: 'bp-postgres-managed' },
    cache: { capability: 'postgres', implementation: 'bp-postgres' },
    files: { capability: 'object-storage', implementation: 'bp-object-bucket-managed' },
  },
}

afterEach(() => cleanup())

describe('SettingsTab', () => {
  it('renders all 3 sub-sections (parameters / upgrade / danger)', () => {
    render(
      withProviders(
        <SettingsTab
          sovereignId="dep-1"
          applicationName="wp-prod"
          namespace="acme"
          initialApp={sampleApp}
          disableNetwork
        />,
      ),
    )
    expect(screen.getByTestId('app-tab-settings-panel-content')).toBeTruthy()
    expect(screen.getByTestId('settings-tab-upgrade-btn')).toBeTruthy()
    expect(screen.getByTestId('settings-tab-uninstall-btn')).toBeTruthy()
  })

  it('offers a reader nothing that changes the Application', () => {
    render(
      withProviders(
        <SettingsTab
          sovereignId="dep-1"
          applicationName="wp-prod"
          namespace="acme"
          initialApp={sampleApp}
          mayChange={false}
          disableNetwork
        />,
      ),
    )
    expect(screen.getByTestId('settings-tab-intro').textContent).toContain('Your role may read this Application')
    expect(screen.queryAllByRole('button')).toEqual([])
  })

  it('opens uninstall dialog on click', () => {
    render(
      withProviders(
        <SettingsTab
          sovereignId="dep-1"
          applicationName="wp-prod"
          namespace="acme"
          initialApp={sampleApp}
          disableNetwork
        />,
      ),
    )
    fireEvent.click(screen.getByTestId('settings-tab-uninstall-btn'))
    expect(screen.getByTestId('uninstall-dialog')).toBeTruthy()
  })

  it('opens upgrade dialog on click', () => {
    render(
      withProviders(
        <SettingsTab
          sovereignId="dep-1"
          applicationName="wp-prod"
          namespace="acme"
          initialApp={sampleApp}
          disableNetwork
        />,
      ),
    )
    fireEvent.click(screen.getByTestId('settings-tab-upgrade-btn'))
    expect(screen.getByTestId('upgrade-dialog')).toBeTruthy()
  })

  it('with bound managed databases: names each one that goes, and no other binding', () => {
    render(
      withProviders(
        <SettingsTab
          sovereignId="dep-1"
          applicationName="wp-prod"
          parameters={boundParameters}
          namespace="acme"
          initialApp={sampleApp}
          disableNetwork
        />,
      ),
    )
    const warning = screen.getByTestId('settings-tab-uninstall-managed-databases').textContent
    expect(warning).toBe(
      'Warning: uninstalling deletes these managed databases at once, with all data: audit, db.',
    )
    const text = screen.getByTestId('settings-tab-uninstall-data').textContent
    expect(text).toContain('A managed database bound to the Application is deleted at once with its data')
    expect(text).toContain('The key of a managed bucket ends with the Application; the bucket and what it holds stay until it is emptied.')
    expect(text).toContain('A database or bucket bound from the in-cluster service is kept.')
    expect(document.body.textContent).not.toMatch(/survives/)
  })

  it('without a bound managed database: the general sentence alone', () => {
    render(
      withProviders(
        <SettingsTab
          sovereignId="dep-1"
          applicationName="wp-prod"
          parameters={{ domain: 'shop.acme.com' }}
          namespace="acme"
          initialApp={sampleApp}
          disableNetwork
        />,
      ),
    )
    expect(screen.queryByTestId('settings-tab-uninstall-managed-databases')).toBeNull()
    const text = screen.getByTestId('settings-tab-uninstall-data').textContent
    expect(text).toContain('A managed database bound to the Application is deleted at once with its data')
    expect(text).toContain('The key of a managed bucket ends with the Application; the bucket and what it holds stay until it is emptied.')
    expect(text).toContain('A database or bucket bound from the in-cluster service is kept.')
    expect(document.body.textContent).not.toMatch(/survives/)
  })

  it('hands the bound managed databases to the uninstall dialog', () => {
    render(
      withProviders(
        <SettingsTab
          sovereignId="dep-1"
          applicationName="wp-prod"
          parameters={boundParameters}
          initialApp={sampleApp}
          disableNetwork
        />,
      ),
    )
    fireEvent.click(screen.getByTestId('settings-tab-uninstall-btn'))
    expect(screen.getByTestId('uninstall-dialog-managed-databases').textContent).toContain('audit, db')
  })
})
