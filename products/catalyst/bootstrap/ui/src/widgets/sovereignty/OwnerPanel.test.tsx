/**
 * The owner's two acts in the cutover: the wait is shown as a wait, the own
 * key goes to the API once and stays nowhere, and every refusal is said.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { parseCutoverStatus } from '@/shared/types/cutover'
import { CutoverProgressCard } from './CutoverProgressCard'

const SECRET = 'not-a-real-secret-0001'
const fetchMock = vi.fn()

const answer = (status: number, body: unknown) => ({ ok: status < 300, status, json: async () => body })

const waitStatus = (reason: string, step: string, more: Record<string, unknown> = {}) =>
  parseCutoverStatus({
    failedStep: step,
    steps: [{ name: step, result: 'failed', message: 'exit code 1' }],
    ownerWait: { reason, step, provider: 'cloud-a', detail: 'the detail', checkedAt: '2026-01-02T03:04:05Z' },
    ownerKeyRequest: { provider: 'cloud-a', fields: ['access_key', 'secret_key'] },
    ...more,
  })

const fill = () => {
  fireEvent.change(screen.getByLabelText('Access key ID'), { target: { value: 'fake-id' } })
  fireEvent.change(screen.getByLabelText('Secret access key'), { target: { value: SECRET } })
  fireEvent.click(screen.getByTestId('shared-key-no'))
}
const send = () => fireEvent.click(screen.getByTestId('own-cloud-key-submit'))

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('a wait for the owner is not a failure', () => {
  it('shows the wait and neither the failure box nor an alert', () => {
    render(<CutoverProgressCard status={waitStatus('own-key-required', 'ownership-pivot')} onResume={() => undefined} />)
    expect(screen.getByTestId('cutover-owner-wait').textContent).toMatch(/Your cloud key/)
    expect(screen.getByTestId('cutover-owner-status').getAttribute('role')).toBe('status')
    expect(screen.queryByTestId('cutover-stopped')).toBeNull()
    expect(screen.queryByTestId('cutover-auto-retry')).toBeNull()
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.getByTestId('cutover-step-ownership-pivot').textContent).toMatch(/paused/)
  })

  it('names the cloud of the bootstrap key, spares the others and offers a check now', () => {
    const onResume = vi.fn()
    render(<CutoverProgressCard status={waitStatus('bootstrap-key-still-valid', 'parent-release')} onResume={onResume} />)
    const text = screen.getByTestId('cutover-owner-wait').textContent
    expect(text).toMatch(/at cloud-a/)
    expect(text).toMatch(/keys of your other clouds/)
    expect(screen.queryByTestId('own-cloud-key-form')).toBeNull()
    fireEvent.click(screen.getByTestId('cutover-owner-check'))
    expect(onResume).toHaveBeenCalledTimes(1)
  })

  it('tells the owner not to delete a key that is in use', () => {
    render(<CutoverProgressCard status={waitStatus('bootstrap-key-in-use', 'parent-release')} />)
    expect(screen.getByTestId('cutover-owner-wait').textContent).toMatch(/Do not delete this key/)
  })

  it('shows when the bootstrap key was seen dead', () => {
    const status = parseCutoverStatus({ steps: [], bootstrapKeyDeadAt: '2026-01-02T05:00:00Z' })
    render(<CutoverProgressCard status={status} />)
    expect(screen.getByTestId('cutover-bootstrap-key-dead').textContent).toMatch(/no longer works/)
  })

  it('offers to replace the key when the step failed for another reason', () => {
    render(<CutoverProgressCard status={waitStatus('', 'ownership-pivot')} />)
    expect(screen.queryByTestId('cutover-owner-wait')).toBeNull()
    expect(screen.getByTestId('own-cloud-key-form').textContent).toMatch(/Replace the own key/)
  })
})

describe('the form of the own key', () => {
  const status = waitStatus('own-key-required', 'ownership-pivot')

  it('masks the secret and keeps it out of autofill', () => {
    render(<CutoverProgressCard status={status} />)
    const secret = screen.getByLabelText('Secret access key')
    expect(secret.getAttribute('type')).toBe('password')
    expect(secret.getAttribute('autocomplete')).toBe('off')
  })

  it('masks a field it does not know', () => {
    const s = waitStatus('own-key-required', 'ownership-pivot', { ownerKeyRequest: { provider: 'cloud-a', fields: ['other'] } })
    render(<CutoverProgressCard status={s} />)
    expect(screen.getByLabelText('other').getAttribute('type')).toBe('password')
  })

  it('names an empty field, moves the focus to it and sends nothing', () => {
    render(<CutoverProgressCard status={status} />)
    fireEvent.change(screen.getByLabelText('Access key ID'), { target: { value: 'fake-id' } })
    send()
    const secret = screen.getByLabelText('Secret access key')
    expect(secret.getAttribute('aria-invalid')).toBe('true')
    expect(document.getElementById(secret.getAttribute('aria-describedby')!)!.textContent).toMatch(/Enter the Secret access key/)
    expect(document.activeElement).toBe(secret)
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('sends the key once, empties the form and lets the chain go on', async () => {
    const log = [vi.spyOn(console, 'log'), vi.spyOn(console, 'error'), vi.spyOn(console, 'warn')]
    fetchMock.mockResolvedValue(answer(200, { result: 'stored' }))
    const onKeyStored = vi.fn()
    const { container } = render(<CutoverProgressCard status={status} onKeyStored={onKeyStored} />)
    fill()
    send()
    await waitFor(() => expect(onKeyStored).toHaveBeenCalledTimes(1))
    const [url, init] = fetchMock.mock.calls[0]!
    expect(url).toMatch(/\/v1\/sovereign\/cloud-key$/)
    expect(url).not.toContain(SECRET)
    expect(init.method).toBe('PUT')
    expect(JSON.parse(init.body)).toEqual({ credentials: { access_key: 'fake-id', secret_key: SECRET }, cloudCredentialShared: false })
    expect((screen.getByLabelText('Secret access key') as HTMLInputElement).value).toBe('')
    expect(screen.getByTestId('own-cloud-key-stored').textContent).toMatch(/is stored/)
    expect(container.innerHTML).not.toContain(SECRET)
    for (const spy of log) {
      expect(JSON.stringify(spy.mock.calls)).not.toContain(SECRET)
      spy.mockRestore()
    }
  })

  it.each([
    [422, 'bootstrap-key', /a key the Sovereign has already/],
    [403, 'owner-only', /Only the owner/],
    [429, 'too-many-tries', /Too many tries/],
    [500, 'something-new', /HTTP 500/],
  ])('says why the API refused (%i %s) and empties the secret', async (code, error, text) => {
    fetchMock.mockResolvedValue(answer(code, { error, detail: 'x' }))
    const onKeyStored = vi.fn()
    render(<CutoverProgressCard status={status} onKeyStored={onKeyStored} />)
    fill()
    send()
    const alert = await screen.findByTestId('own-cloud-key-error')
    expect(alert.textContent).toMatch(text)
    expect(document.activeElement).toBe(alert)
    expect((screen.getByLabelText('Secret access key') as HTMLInputElement).value).toBe('')
    expect(onKeyStored).not.toHaveBeenCalled()
  })

  it('moves the focus to the refusal also when the page is drawn late', async () => {
    // A busy machine: the answer arrives, then other work holds the thread, so
    // every timer that is due runs before React draws the refusal.
    const body = new Promise((resolve) => {
      setImmediate(() => resolve({ error: 'owner-only' }))
      setImmediate(() => {
        const end = performance.now() + 20
        while (performance.now() < end);
      })
    })
    fetchMock.mockResolvedValue({ ok: false, status: 403, json: () => body })
    render(<CutoverProgressCard status={status} />)
    fill()
    send()
    const alert = await screen.findByTestId('own-cloud-key-error')
    expect(document.activeElement).toBe(alert)
  })

  it('moves the focus again when the same refusal comes twice', async () => {
    fetchMock.mockResolvedValue(answer(403, { error: 'owner-only' }))
    render(<CutoverProgressCard status={status} />)
    for (const tries of [1, 2]) {
      fill()
      screen.getByLabelText('Secret access key').focus()
      send()
      const alert = await screen.findByTestId('own-cloud-key-error')
      expect(document.activeElement).toBe(alert)
      expect(fetchMock).toHaveBeenCalledTimes(tries)
    }
  })

  it('says when the platform did not answer', async () => {
    fetchMock.mockRejectedValue(new Error('network'))
    render(<CutoverProgressCard status={status} />)
    fill()
    send()
    expect((await screen.findByTestId('own-cloud-key-error')).textContent).toMatch(/did not answer/)
  })
})
