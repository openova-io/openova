/**
 * DeleteDeploymentModal.test.tsx — after the removal of a record alone the
 * dialog says what the server read back: the machines nobody destroyed, and
 * each file that stays with its reason.
 */
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen } from '@testing-library/react'
import { DeleteDeploymentModal } from './DeleteDeploymentModal'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
})

async function deleteRecord(answer: object): Promise<string> {
  vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(JSON.stringify(answer), { status: 200 }))
  render(
    <DeleteDeploymentModal open deploymentId="dep-a" sovereignFQDN="sov.example" onClose={() => {}} onDeleted={() => {}} />,
  )
  fireEvent.change(screen.getByTestId('delete-deployment-confirm-text'), { target: { value: 'sov.example' } })
  fireEvent.click(screen.getByRole('button', { name: 'Delete record only' }))
  return (await screen.findByTestId('delete-deployment-files')).textContent ?? ''
}

const done = { deploymentId: 'dep-a', mode: 'record-only', storeDeleted: true }

describe('DeleteDeploymentModal, record only', () => {
  it('names the machines that were not destroyed', async () => {
    const files = await deleteRecord({
      ...done,
      localCleaned: true,
      machines: [{ name: 'node-a', id: 'i-1', type: 'aws_instance' }, { name: 'node-b', type: 'hcloud_server' }],
      note: 'None of them was destroyed.',
    })
    expect(files).toContain('access files and work folders are gone')
    expect(screen.queryByTestId('delete-deployment-remains')).toBeNull()
    const machines = screen.getByTestId('delete-deployment-machines').textContent
    expect(machines).toContain('node-a (aws_instance, i-1)')
    expect(machines).toContain('node-b (hcloud_server)')
    expect(screen.getByTestId('delete-deployment-note').textContent).toBe('None of them was destroyed.')
  })

  it('names what stays and why, and does not say that all is gone', async () => {
    const files = await deleteRecord({
      ...done,
      localCleaned: false,
      remains: [{ what: 'dep-a-rb.yaml', why: 'permission denied' }],
    })
    expect(files).not.toContain('are gone')
    expect(screen.getByTestId('delete-deployment-remains').textContent).toBe('dep-a-rb.yaml: permission denied')
    expect(screen.queryByTestId('delete-deployment-machines')).toBeNull()
  })

  it('says when the record file itself could not be removed', async () => {
    const files = await deleteRecord({ ...done, storeDeleted: false, localCleaned: true, note: 'store delete: busy' })
    expect(files).toContain('could not be removed')
    expect(files).not.toContain('record was removed')
  })
})
