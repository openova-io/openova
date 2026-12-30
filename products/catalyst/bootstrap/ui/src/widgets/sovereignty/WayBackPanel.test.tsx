/** The owner's way back: offered until the release, confirmed once, and every refusal is said. */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { parseCutoverStatus, parseCutoverStatusConfigMap } from '@/shared/types/cutover'
import { CutoverProgressCard } from './CutoverProgressCard'

const fetchMock = vi.fn()
const answer = (status: number, body: unknown) => ({ ok: status < 300, status, json: async () => body })

const flipped = (more: Record<string, unknown> = {}, last = 'upstream-flip', result = 'success') =>
  parseCutoverStatus({ steps: [{ name: 'harbor-prewarm', result: 'success' }, { name: last, result }], ...more })

const ask = () => {
  fireEvent.click(screen.getByTestId('cutover-way-back-button'))
  fireEvent.click(screen.getByTestId('cutover-way-back-confirm'))
}

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('the way back of a cutover', () => {
  it('asks the API once, and only after the confirmation', async () => {
    fetchMock.mockResolvedValue(answer(202, { result: 'requested' }))
    render(<CutoverProgressCard status={flipped()} />)
    fireEvent.click(screen.getByTestId('cutover-way-back-button'))
    expect(fetchMock).not.toHaveBeenCalled()
    expect(screen.getByTestId('cutover-way-back').textContent).toContain('that step is not undone')
    fireEvent.click(screen.getByTestId('cutover-way-back-confirm'))
    await waitFor(() => expect(screen.queryByTestId('cutover-way-back-confirm')).toBeNull())
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock.mock.calls[0]![0]).toMatch(/\/v1\/sovereign\/cutover\/way-back$/)
    expect(fetchMock.mock.calls[0]![1]).toMatchObject({ method: 'POST' })
  })

  it('says the reason of a refusal', async () => {
    fetchMock.mockResolvedValue(answer(409, { error: 'no-way-back', detail: 'The release has started.' }))
    render(<CutoverProgressCard status={flipped()} />)
    ask()
    expect((await screen.findByTestId('cutover-way-back-error')).textContent).toBe('The release has started.')
  })

  it('says that the platform did not answer', async () => {
    fetchMock.mockRejectedValue(new Error('offline'))
    render(<CutoverProgressCard status={flipped()} />)
    ask()
    expect((await screen.findByTestId('cutover-way-back-error')).textContent).toMatch(/did not answer/)
  })

  it.each([
    ['the status response', flipped({ raw: { wayBack: 'requested' } })],
    ['the event stream', parseCutoverStatusConfigMap({ 'step.upstream-flip.result': 'success', wayBack: 'requested' })!],
  ])('shows a request that is under way, read from %s', (_name, status) => {
    render(<CutoverProgressCard status={status} />)
    expect(screen.getByTestId('cutover-way-back-requested')).toBeTruthy()
    expect(screen.queryByTestId('cutover-way-back-button')).toBeNull()
  })

  it.each([
    ['the status response', flipped({ raw: { wayBack: 'requested' }, failedStep: 'way-back', lastError: 'no record.' })],
    ['the event stream', parseCutoverStatusConfigMap({ wayBack: 'requested', failedStep: 'way-back', lastError: 'no record.' })!],
  ])('says why it did not succeed and offers both directions, read from %s', async (_name, status) => {
    fetchMock.mockResolvedValue(answer(202, { result: 'requested' }))
    const forward = vi.fn()
    render(<CutoverProgressCard status={status} onResume={forward} />)
    expect(screen.queryByTestId('cutover-way-back-requested')).toBeNull()
    expect(screen.getByTestId('cutover-way-back-failed').textContent).toContain('not taken back: no record.')
    fireEvent.click(screen.getByTestId('cutover-way-back-forward'))
    expect(forward).toHaveBeenCalledTimes(1)
    ask()
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
  })

  it.each([
    ['the release has begun', flipped({}, 'parent-release', 'running')],
    ['the cutover is complete', flipped({ cutoverComplete: true })],
    ['nothing has begun', parseCutoverStatus({ steps: [] })],
  ])('is not offered when %s', (_name, status) => {
    render(<CutoverProgressCard status={status} />)
    expect(screen.queryByTestId('cutover-way-back')).toBeNull()
  })
})
