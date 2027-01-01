/**
 * AuditPage.test.tsx — vitest coverage for the U8 audit-trail row
 * renderer + ActionPill color mapping.
 */

import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

afterEach(() => cleanup())

import { ActionPill, AuditPage, AuditRow } from './AuditPage'
import { RBAC_AUDIT_TYPES, type AuditEvent, type AuditListResponse } from './rbac.api'
import { FakeEventSource } from '@/test/fakeEventSource'

vi.mock('@/pages/sovereign/PortalShell', () => ({
  PortalShell: ({ children }: { children: React.ReactNode }) => <div data-testid="shell">{children}</div>,
}))

vi.mock('@/shared/lib/useResolvedDeploymentId', () => ({
  useResolvedDeploymentId: () => ({ deploymentId: '' }),
}))

const ev = (over: Partial<AuditEvent>): AuditEvent => ({
  auditType: 'rbac-grant-created',
  ts: '2026-05-09T00:00:00Z',
  ...over,
})

function withQuery(ui: React.ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return <QueryClientProvider client={qc}>{ui}</QueryClientProvider>
}

describe('AuditPage', () => {
  it('renders empty-state when no events', () => {
    const audit: AuditListResponse = { items: [], total: 0 }
    render(withQuery(<AuditPage initialDeploymentId="dep-1" initialAudit={audit} disableStream />))
    expect(screen.getByTestId('audit-empty')).toBeTruthy()
  })

  it('renders one row per event', () => {
    const audit: AuditListResponse = {
      items: [
        ev({ ts: '2026-05-09T01:00:00Z', actor: 'alice@acme.io', userAccessRef: 'r1' }),
        ev({
          ts: '2026-05-09T00:00:00Z',
          auditType: 'rbac-tier-changed',
          actor: 'bob@acme.io',
          previousTier: 'viewer',
          tier: 'admin',
          userAccessRef: 'r2',
        }),
      ],
      total: 2,
    }
    render(withQuery(<AuditPage initialDeploymentId="dep-1" initialAudit={audit} disableStream />))
    expect(screen.getByTestId('audit-row-0')).toBeTruthy()
    expect(screen.getByTestId('audit-row-1')).toBeTruthy()
  })
})

describe('AuditPage live tail', () => {
  let undo: () => void
  beforeEach(() => {
    undo = FakeEventSource.install()
  })
  afterEach(() => {
    cleanup()
    undo()
  })

  const open = (items: AuditEvent[] = []) => {
    render(withQuery(<AuditPage initialDeploymentId="dep-1" initialAudit={{ items, total: items.length }} />))
    return FakeEventSource.live()[0]
  }
  const rows = () => screen.queryAllByTestId(/^audit-row-\d+$/).map((r) => r.textContent ?? '')

  it.each(RBAC_AUDIT_TYPES)('shows a new %s event without a reload', (auditType) => {
    const es = open()
    expect(screen.getByTestId('audit-empty')).toBeTruthy()
    act(() => es.emit(auditType, ev({ auditType, actor: 'alice@acme.io', userAccessRef: 'r1' })))
    expect(rows()).toHaveLength(1)
    expect(rows()[0]).toContain('alice@acme.io')
  })

  it('puts the new event on top and shows a replayed one once', () => {
    const listed = ev({ ts: '2026-05-09T01:00:00Z', actor: 'bob@acme.io', userAccessRef: 'r1' })
    const es = open([listed])
    act(() => es.emit('rbac-grant-created', listed))
    act(() => es.emit('rbac-grant-deleted', ev({ auditType: 'rbac-grant-deleted', ts: '2026-05-09T02:00:00Z', actor: 'alice@acme.io', userAccessRef: 'r1' })))
    expect(rows()).toHaveLength(2)
    expect(rows()[0]).toContain('alice@acme.io')
    expect(rows()[1]).toContain('bob@acme.io')
  })

  it('keeps a streamed event outside the actor and time filters out of the list', () => {
    const es = open()
    const now = new Date().toISOString()
    act(() => {
      es.emit('rbac-grant-created', ev({ ts: now, actor: 'Alice@acme.io', userAccessRef: 'new' }))
      es.emit('rbac-grant-created', ev({ actor: 'alice@acme.io', userAccessRef: 'old' }))
      es.emit('rbac-grant-created', ev({ ts: now, actor: 'bob@acme.io', userAccessRef: 'other' }))
    })
    expect(rows()).toHaveLength(3)
    fireEvent.change(screen.getByTestId('audit-actor'), { target: { value: 'alice' } })
    expect(rows()).toHaveLength(2)
    fireEvent.change(screen.getByTestId('audit-range'), { target: { value: '1' } })
    expect(rows()).toHaveLength(1)
    expect(rows()[0]).toContain('Alice@acme.io')
  })
})

// Wrap AuditRow in a <table> when rendering standalone — without
// the table parent React renders the <tr>'s children as direct
// document children in addition to the row, doubling test-id matches.
function renderAuditRow(ev: AuditEvent, index: number) {
  return render(
    <table>
      <tbody>
        <AuditRow ev={ev} index={index} />
      </tbody>
    </table>,
  )
}

describe('AuditRow', () => {
  it('renders the actor / target / tier / action columns', () => {
    const event = ev({
      auditType: 'rbac-grant-created',
      actor: 'alice@acme.io',
      targetUserEmail: 'bob@acme.io',
      targetApp: 'wordpress',
      tier: 'admin',
      userAccessRef: 'rbac-bob-wp',
    })
    renderAuditRow(event, 0)
    expect(screen.getByTestId('audit-row-0').textContent).toContain('alice@acme.io')
    expect(screen.getByTestId('audit-row-0').textContent).toContain('bob@acme.io')
    expect(screen.getByTestId('audit-row-0').textContent).toContain('wordpress')
    expect(screen.getByTestId('audit-tier-0').textContent).toContain('admin')
  })

  it('renders tier rotation arrow when previousTier differs', () => {
    const event = ev({
      auditType: 'rbac-tier-changed',
      previousTier: 'viewer',
      tier: 'admin',
    })
    renderAuditRow(event, 1)
    const tier = screen.getByTestId('audit-tier-1')
    expect(tier.textContent).toContain('viewer')
    expect(tier.textContent).toContain('→')
    expect(tier.textContent).toContain('admin')
  })

  it('falls back to "system" actor when none recorded', () => {
    const event = ev({ actor: undefined })
    renderAuditRow(event, 0)
    expect(screen.getByTestId('audit-row-0').textContent).toContain('system')
  })

  it('renders the global tag when no targetApp', () => {
    const event = ev({ targetApp: undefined })
    renderAuditRow(event, 0)
    expect(screen.getByTestId('audit-row-0').textContent).toContain('global')
  })
})

describe('ActionPill', () => {
  it('shows "Grant created" for rbac-grant-created', () => {
    render(<ActionPill auditType="rbac-grant-created" />)
    expect(screen.getByTestId('audit-action-pill-rbac-grant-created').textContent).toBe('Grant created')
  })
  it('shows "Tier rotated" for rbac-tier-changed', () => {
    render(<ActionPill auditType="rbac-tier-changed" />)
    expect(screen.getByTestId('audit-action-pill-rbac-tier-changed').textContent).toBe('Tier rotated')
  })
  it('falls back to the raw audit-type for unknown', () => {
    render(<ActionPill auditType="continuum-foo" />)
    expect(screen.getByTestId('audit-action-pill-continuum-foo').textContent).toBe('continuum-foo')
  })
})

describe('AuditPage without a list', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('says that the role may not see it, without an empty table beside it', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":"forbidden"}', { status: 403 })))
    const { container } = render(withQuery(<AuditPage initialDeploymentId="dep-1" disableStream />))
    expect((await screen.findByTestId('audit-err')).textContent).toBe('Your role may not see the RBAC audit trail.')
    expect(container.textContent).not.toMatch(/HTTP|403|forbidden/)
    expect(screen.queryByTestId('audit-empty')).toBeNull()
    expect(container.querySelector('table')).toBeNull()
  })
})
