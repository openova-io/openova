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

async function deleteRecord(answer: object, status = 200, shown = 'delete-deployment-files'): Promise<string> {
  vi.spyOn(globalThis, 'fetch').mockResolvedValue(new Response(JSON.stringify(answer), { status }))
  render(
    <DeleteDeploymentModal open deploymentId="dep-a" sovereignFQDN="sov.example" onClose={() => {}} onDeleted={() => {}} />,
  )
  fireEvent.change(screen.getByTestId('delete-deployment-confirm-text'), { target: { value: 'sov.example' } })
  fireEvent.click(screen.getByRole('button', { name: 'Delete record only' }))
  return (await screen.findByTestId(shown)).textContent ?? ''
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
    const files = await deleteRecord({
      ...done,
      storeDeleted: false,
      localCleaned: false,
      remains: [{ what: 'dep-a', why: 'kept, because the record itself could not be removed' }],
    })
    expect(files).toContain('could not be removed')
    expect(files).not.toContain('record was removed')
    expect(files).not.toContain('are gone')
  })

  it('does not say that nothing was removed when the removal stopped halfway', async () => {
    const note = 'The record itself could not be removed'
    const error = await deleteRecord({ ...done, storeDeleted: false, localCleaned: false, note }, 500, 'delete-deployment-error')
    expect(error).toContain(`The removal is not complete (HTTP 500): ${note}`)
  })

  it('confirms with the typed domain and shows a long reason whole', async () => {
    const note = `nothing was deleted: ${'the reason goes on, '.repeat(60)}and this is its end`
    const error = await deleteRecord({ ...done, storeDeleted: false, localCleaned: false, note }, 422, 'delete-deployment-error')
    expect(error).toContain(note)
    const init = vi.mocked(globalThis.fetch).mock.calls.at(-1)?.[1]
    expect(new Headers(init?.headers).get('X-Confirm-Sovereign-FQDN')).toBe('sov.example')
  })

  it('shows the reason of a refusal as a sentence', async () => {
    const note = 'a wipe of this deployment is running and needs its files'
    const error = await deleteRecord({ ...done, storeDeleted: false, localCleaned: false, note }, 409, 'delete-deployment-error')
    expect(error).toContain(`Nothing was removed (HTTP 409): ${note}`)
    expect(error).not.toContain('{')
    expect(screen.queryByTestId('delete-deployment-files')).toBeNull()
  })
})
