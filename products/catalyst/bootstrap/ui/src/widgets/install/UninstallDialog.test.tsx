/**
 * UninstallDialog.test.tsx — unit tests for EPIC-2 slice O (#1097)
 * uninstall confirmation dialog.
 */
import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, cleanup, fireEvent } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

import { UninstallDialog } from './UninstallDialog'

function withProviders(node: React.ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return <QueryClientProvider client={qc}>{node}</QueryClientProvider>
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

describe('UninstallDialog', () => {
  it('does not render when open=false', () => {
    render(
      withProviders(
        <UninstallDialog
          open={false}
          onClose={() => undefined}
          sovereignId="dep-1"
          applicationName="wp-prod"
          disableNetwork
        />,
      ),
    )
    expect(screen.queryByTestId('uninstall-dialog')).toBeNull()
  })

  it('says that this removal lasts and a delete by hand does not (CTL-621)', () => {
    render(
      withProviders(
        <UninstallDialog
          open
          onClose={() => undefined}
          sovereignId="dep-1"
          applicationName="wp-prod"
          disableNetwork
        />,
      ),
    )
    const text = screen.getByTestId('uninstall-dialog').textContent ?? ''
    expect(text).toContain('removes the Application for good: from Git')
    expect(text).toContain('Deleting it by hand in the cluster does not last')
  })

  it('blocks confirm until typed name matches', () => {
    render(
      withProviders(
        <UninstallDialog
          open
          onClose={() => undefined}
          sovereignId="dep-1"
          applicationName="wp-prod"
          disableNetwork
        />,
      ),
    )
    const btn = screen.getByTestId('uninstall-dialog-confirm') as HTMLButtonElement
    expect(btn.disabled).toBe(true)
    fireEvent.change(screen.getByTestId('uninstall-dialog-confirm-input'), {
      target: { value: 'wp-prod' },
    })
    expect((screen.getByTestId('uninstall-dialog-confirm') as HTMLButtonElement).disabled).toBe(false)
  })

  it('fires onUninstalled when confirmed (test seam)', () => {
    let called = false
    render(
      withProviders(
        <UninstallDialog
          open
          onClose={() => undefined}
          sovereignId="dep-1"
          applicationName="wp-prod"
          disableNetwork
          onUninstalled={() => {
            called = true
          }}
        />,
      ),
    )
    fireEvent.change(screen.getByTestId('uninstall-dialog-confirm-input'), {
      target: { value: 'wp-prod' },
    })
    fireEvent.click(screen.getByTestId('uninstall-dialog-confirm'))
    expect(called).toBe(true)
  })

  it('rejects mismatched name (case-sensitive)', () => {
    render(
      withProviders(
        <UninstallDialog
          open
          onClose={() => undefined}
          sovereignId="dep-1"
          applicationName="wp-prod"
          disableNetwork
        />,
      ),
    )
    fireEvent.change(screen.getByTestId('uninstall-dialog-confirm-input'), {
      target: { value: 'WP-PROD' },
    })
    expect((screen.getByTestId('uninstall-dialog-confirm') as HTMLButtonElement).disabled).toBe(true)
  })

  it('with bound managed databases: names each one that goes, and no other binding', () => {
    render(
      withProviders(
        <UninstallDialog
          open
          onClose={() => undefined}
          sovereignId="dep-1"
          applicationName="wp-prod"
          parameters={boundParameters}
          disableNetwork
        />,
      ),
    )
    const warning = screen.getByTestId('uninstall-dialog-managed-databases').textContent
    expect(warning).toBe(
      'Warning: uninstalling deletes these managed databases at once, with all data: audit, db.',
    )
    const text = screen.getByTestId('uninstall-dialog-data').textContent
    expect(text).toContain('A managed database bound to the Application is deleted at once with its data')
    expect(text).toContain('The key of a managed bucket ends with the Application; the bucket and what it holds stay until it is emptied.')
    expect(text).toContain('A database or bucket bound from the in-cluster service is kept.')
    expect(document.body.textContent).not.toMatch(/survives/)
  })

  it('without a bound managed database: the general sentence alone', () => {
    render(
      withProviders(
        <UninstallDialog
          open
          onClose={() => undefined}
          sovereignId="dep-1"
          applicationName="wp-prod"
          parameters={{ domain: 'shop.acme.com' }}
          disableNetwork
        />,
      ),
    )
    expect(screen.queryByTestId('uninstall-dialog-managed-databases')).toBeNull()
    const text = screen.getByTestId('uninstall-dialog-data').textContent
    expect(text).toContain('A managed database bound to the Application is deleted at once with its data')
    expect(text).toContain('The key of a managed bucket ends with the Application; the bucket and what it holds stay until it is emptied.')
    expect(text).toContain('A database or bucket bound from the in-cluster service is kept.')
    expect(document.body.textContent).not.toMatch(/survives/)
  })
})
