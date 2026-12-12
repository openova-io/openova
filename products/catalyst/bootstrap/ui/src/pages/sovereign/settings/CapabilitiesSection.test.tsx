/**
 * CapabilitiesSection.test.tsx — SVC-300: Settings → Capabilities, driven by interaction against a mocked
 * catalogue API: loading, a failed read (reason + retry, never the empty text), an empty read, setting a
 * choice and clicking Save (the PUT body, applied and committed), a refused save, and the client check.
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { render, screen, cleanup, fireEvent, waitFor } from '@testing-library/react'
import type { CapabilityItem, CatalogPolicy } from '@/lib/catalog.api'

const { getCatalogPolicy, listCapabilities, putCatalogPolicy } = vi.hoisted(() => ({
  getCatalogPolicy: vi.fn(),
  listCapabilities: vi.fn(),
  putCatalogPolicy: vi.fn(),
}))

vi.mock('@/lib/catalog.api', () => ({ getCatalogPolicy, listCapabilities, putCatalogPolicy }))

import { CapabilitiesSection } from './CapabilitiesSection'
import { choiceProblem } from './catalogChoice'

function objectStorage(): CapabilityItem {
  return {
    name: 'object-storage',
    title: 'Object storage',
    contract: 'v1',
    default: 'bp-object-bucket',
    organizationChoice: 'allowed',
    implementations: [
      { blueprint: 'bp-object-bucket', title: 'SeaweedFS bucket', implementation: 'in-cluster', lifecycle: 'stable', offered: true, available: true, unavailableReason: '' },
      { blueprint: 'bp-object-bucket-managed', title: 'Cloud bucket', implementation: 'cloud-native', lifecycle: 'experimental', offered: true, available: true, unavailableReason: '' },
    ],
  }
}

const emptyPolicy: CatalogPolicy = { capabilities: [] }

beforeEach(() => {
  getCatalogPolicy.mockReset()
  listCapabilities.mockReset()
  putCatalogPolicy.mockReset()
})
afterEach(() => cleanup())

describe('CapabilitiesSection', () => {
  it('shows the loading state until both reads answer', async () => {
    let resolve: (p: CatalogPolicy) => void = () => {}
    getCatalogPolicy.mockReturnValue(new Promise<CatalogPolicy>((r) => (resolve = r)))
    listCapabilities.mockResolvedValue([objectStorage()])
    render(<CapabilitiesSection />)
    expect(screen.getByTestId('settings-capabilities-loading')).toBeTruthy()
    expect(screen.queryByTestId('settings-capabilities-empty')).toBeNull()
    resolve(emptyPolicy)
    await screen.findByTestId('settings-capabilities-section')
  })

  it('a failed read shows its reason and a retry, never the empty text; retry reads again', async () => {
    getCatalogPolicy.mockRejectedValueOnce(new Error('catalogue choices: the Sovereign informer has not synced (HTTP 503)'))
    listCapabilities.mockResolvedValue([])
    render(<CapabilitiesSection />)
    const reason = await screen.findByTestId('settings-capabilities-failed-reason')
    expect(reason.textContent).toContain('has not synced (HTTP 503)')
    expect(screen.queryByTestId('settings-capabilities-empty')).toBeNull()
    expect(screen.queryByTestId('settings-capabilities-save')).toBeNull()

    getCatalogPolicy.mockResolvedValueOnce(emptyPolicy)
    fireEvent.click(screen.getByTestId('settings-capabilities-retry'))
    await screen.findByTestId('settings-capabilities-empty')
    expect(getCatalogPolicy).toHaveBeenCalledTimes(2)
  })

  it('a failed capability list is a failure too, not an empty catalogue', async () => {
    getCatalogPolicy.mockResolvedValue(emptyPolicy)
    listCapabilities.mockRejectedValue(new Error('capabilities: HTTP 500'))
    render(<CapabilitiesSection />)
    await screen.findByTestId('settings-capabilities-failed')
    expect(screen.queryByTestId('settings-capabilities-empty')).toBeNull()
  })

  it('an empty read says so', async () => {
    getCatalogPolicy.mockResolvedValue(emptyPolicy)
    listCapabilities.mockResolvedValue([])
    render(<CapabilitiesSection />)
    const empty = await screen.findByTestId('settings-capabilities-empty')
    expect(empty.textContent).toContain('declares no capability')
  })

  it('sets a choice, clicks Save, sends the whole set and shows applied', async () => {
    getCatalogPolicy.mockResolvedValue(emptyPolicy)
    listCapabilities.mockResolvedValue([objectStorage()])
    putCatalogPolicy.mockResolvedValue({ applied: true })
    render(<CapabilitiesSection />)
    await screen.findByTestId('settings-capabilities-section')
    const save = screen.getByTestId('settings-capabilities-save') as HTMLButtonElement
    expect(save.disabled).toBe(true)
    expect(screen.getByText('No choice set: every installed implementation is offered.')).toBeTruthy()

    fireEvent.click(screen.getByTestId('settings-capability-object-storage-set'))
    fireEvent.click(screen.getByTestId('settings-capability-object-storage-offer-bp-object-bucket'))
    fireEvent.change(screen.getByTestId('settings-capability-object-storage-default'), { target: { value: 'bp-object-bucket-managed' } })
    fireEvent.change(screen.getByTestId('settings-capability-object-storage-choice'), { target: { value: 'fixed' } })
    expect(save.disabled).toBe(false)
    fireEvent.click(save)

    await screen.findByTestId('settings-capabilities-status-applied')
    expect(putCatalogPolicy).toHaveBeenCalledWith({
      capabilities: [{ name: 'object-storage', offered: ['bp-object-bucket-managed'], default: 'bp-object-bucket-managed', organizationChoice: 'fixed' }],
    })
    expect(save.disabled).toBe(true)
  })

  it('a 202 shows committed, not applied', async () => {
    getCatalogPolicy.mockResolvedValue({ capabilities: [{ name: 'object-storage', offered: ['bp-object-bucket'], default: 'bp-object-bucket', organizationChoice: 'allowed' }] })
    listCapabilities.mockResolvedValue([objectStorage()])
    putCatalogPolicy.mockResolvedValue({ applied: false })
    render(<CapabilitiesSection />)
    await screen.findByTestId('settings-capabilities-section')
    expect((screen.getByTestId('settings-capability-object-storage-set') as HTMLInputElement).checked).toBe(true)
    fireEvent.click(screen.getByTestId('settings-capability-object-storage-set'))
    fireEvent.click(screen.getByTestId('settings-capabilities-save'))
    await screen.findByTestId('settings-capabilities-status-committed')
    expect(putCatalogPolicy).toHaveBeenCalledWith({ capabilities: [] })
    expect(screen.queryByTestId('settings-capabilities-status-applied')).toBeNull()
  })

  it('a refused save shows the reason and keeps the edit', async () => {
    getCatalogPolicy.mockResolvedValue(emptyPolicy)
    listCapabilities.mockResolvedValue([objectStorage()])
    putCatalogPolicy.mockRejectedValue(new Error('save: the Sovereign object changed meanwhile (HTTP 409)'))
    render(<CapabilitiesSection />)
    await screen.findByTestId('settings-capabilities-section')
    fireEvent.click(screen.getByTestId('settings-capability-object-storage-set'))
    fireEvent.click(screen.getByTestId('settings-capabilities-save'))
    const err = await screen.findByTestId('settings-capabilities-status-error')
    expect(err.textContent).toContain('HTTP 409')
    await waitFor(() => expect((screen.getByTestId('settings-capabilities-save') as HTMLButtonElement).disabled).toBe(false))
    expect((screen.getByTestId('settings-capability-object-storage-set') as HTMLInputElement).checked).toBe(true)
  })

  it('refuses to save a choice that offers nothing', async () => {
    getCatalogPolicy.mockResolvedValue(emptyPolicy)
    listCapabilities.mockResolvedValue([objectStorage()])
    render(<CapabilitiesSection />)
    await screen.findByTestId('settings-capabilities-section')
    fireEvent.click(screen.getByTestId('settings-capability-object-storage-set'))
    fireEvent.click(screen.getByTestId('settings-capability-object-storage-offer-bp-object-bucket'))
    fireEvent.click(screen.getByTestId('settings-capability-object-storage-offer-bp-object-bucket-managed'))
    expect(screen.getByTestId('settings-capability-object-storage-problem').textContent).toContain('at least one')
    expect((screen.getByTestId('settings-capabilities-save') as HTMLButtonElement).disabled).toBe(true)
  })

  it('choiceProblem mirrors the server rule that the default is offered', () => {
    expect(choiceProblem({ name: 'x', offered: ['bp-a'], default: 'bp-b', organizationChoice: 'allowed' })).toContain('default')
    expect(choiceProblem({ name: 'x', offered: ['bp-a'], default: 'bp-a', organizationChoice: 'fixed' })).toBe('')
  })
})
