// A refusal the API wrote for the person who ordered reaches the page as its
// sentence alone, at each door that compares an order with the plan.
import { describe, it, expect, vi, beforeEach } from 'vitest'

const authedFetch = vi.fn()
vi.mock('@/shared/lib/authedFetch', () => ({ authedFetch: (...a: unknown[]) => authedFetch(...a) }))

import { installApplication, previewApplication, updateApplication } from './catalog.api'

const SAYS = 'The plan has 50Gi of storage and 12Gi are free; this order needs 40Gi.'

const DOORS: [string, () => Promise<unknown>][] = [
  ['install', () => installApplication('s1', {} as Parameters<typeof installApplication>[1])],
  ['preview', () => previewApplication('s1', {} as Parameters<typeof previewApplication>[1])],
  ['update', () => updateApplication('s1', 'site', {} as Parameters<typeof updateApplication>[2])],
]

function answers(status: number, error: string) {
  authedFetch.mockResolvedValueOnce({ ok: false, status, text: async () => JSON.stringify({ error, detail: SAYS }) })
}

describe.each(DOORS)('a refusal at %s', (_name, call) => {
  beforeEach(() => authedFetch.mockReset())

  it.each([
    [400, 'invalid-parameters'],
    [400, 'plan-storage-exceeded'],
    [503, 'plan-storage-unknown'],
  ])('%i %s shows the sentence alone', async (status, error) => {
    answers(status, error)
    await expect(call()).rejects.toThrow(new Error(SAYS))
  })

  it('any other refusal keeps its status and answer', async () => {
    answers(500, 'install-failed')
    await expect(call()).rejects.toThrow(/HTTP 500 .*install-failed/)
  })
})
