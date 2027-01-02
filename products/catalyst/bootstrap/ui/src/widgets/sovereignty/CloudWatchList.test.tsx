/**
 * What the owner reads of each cloud, in the shape
 * GET /api/v1/sovereign/cloud-watch answers.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

vi.mock('@/shared/lib/detectMode', () => ({ DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'sov.example.test' } }))

import { CloudWatchList } from './CloudWatchList'

const fetchMock = vi.fn()
const AT = '2027-01-02T09:17:00Z'
const calm = { cloud: 'first', provider: 'huawei', result: 'no-change', checkedAt: AT, watchedSince: '2027-01-01T09:17:00Z' }
const tag = { address: 'module.region.aws_vpc.this', action: 'changed in place' }
const differs = { cloud: 'r2', provider: 'aws', result: 'difference', checkedAt: AT, watchedSince: '2027-01-01T09:17:00Z', changes: [tag], more: 3 }

function draw(body: unknown, status = 200) {
  fetchMock.mockImplementation(async () => ({ ok: status < 300, status, json: async () => body }))
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <CloudWatchList />
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('CloudWatchList', () => {
  it('names the cloud and the resource that differs', async () => {
    draw({ watches: true, clouds: [calm, differs] })
    const second = within(await screen.findByTestId('cloud-watch-r2'))
    expect(second.getByText('Further cloud r2 (aws)')).toBeTruthy()
    expect(second.getByText(tag.address)).toBeTruthy()
    expect(second.getByText(/and 3 more/)).toBeTruthy()
    expect(second.getByText(/The Sovereign changed nothing at the cloud/)).toBeTruthy()
    expect(second.queryByText(/has not begun/)).toBeNull()
    const first = within(screen.getByTestId('cloud-watch-first'))
    expect(first.getByText('First cloud (huawei)')).toBeTruthy()
    expect(first.getByText(/No difference from what the Sovereign declares/)).toBeTruthy()
  })

  it('says that no watch has begun when the first plan has a change', async () => {
    draw({ watches: true, clouds: [{ ...differs, watchedSince: undefined }] })
    expect((await screen.findByTestId('cloud-watch-r2')).textContent).toMatch(/has not begun/)
  })

  it('keeps a change that was taken back', async () => {
    draw({ watches: true, clouds: [{ ...calm, lastDifference: { at: AT, changes: [tag] } }] })
    expect((await screen.findByTestId('cloud-watch-first-last')).textContent).toContain(tag.address)
  })

  it('lists what stood at the cloud at the first look', async () => {
    const begins = [
      { state: 's', since: AT, stood: { 'aws_security_group.a': { tags: '01', ingress: '02' }, 'aws_route.gone': { '(gone)': '03' } } },
      { unit: 'edge', state: 's', since: AT, stood: { 'aws_route_table.b': { route: '04' } } },
      { unit: 'bare', state: 's', since: AT },
    ]
    draw({ watches: true, clouds: [calm, { ...differs, begins }] })
    const box = await screen.findByTestId('cloud-watch-r2-stood')
    expect(within(box).getAllByRole('listitem', { hidden: true }).map((li) => li.textContent)).toEqual([
      'aws_route.gone: gone at the cloud',
      'aws_security_group.a: ingress, tags',
      'edge: aws_route_table.b: route',
    ])
    expect(screen.queryByTestId('cloud-watch-first-stood')).toBeNull()
  })

  it('lists what an owner lets wait for an apply', async () => {
    const begins = [
      { state: 's', since: AT, waits: { 'aws_b.x': '02', 'aws_a.x': '01' } },
      { unit: 'edge', state: 's', since: AT, waits: { 'aws_c.x': '03' } },
    ]
    draw({ watches: true, clouds: [{ ...calm, begins }, differs] })
    const box = await screen.findByTestId('cloud-watch-first-waits')
    expect(within(box).getAllByRole('listitem', { hidden: true }).map((li) => li.textContent)).toEqual(['aws_a.x', 'aws_b.x', 'edge: aws_c.x'])
    expect(screen.queryByTestId('cloud-watch-r2-waits')).toBeNull()
  })

  it.each([
    ['a plan that failed', { ...differs, result: 'not-known', changes: undefined, reason: 'the key was refused' }, /not known.*the key was refused/],
    ['a result of a later release', { ...calm, cloud: 'r2', result: 'something' }, /not known/],
  ])('never calls %s without a change', async (_name, cloud, words) => {
    draw({ watches: true, clouds: [cloud] })
    const box = await screen.findByTestId('cloud-watch-r2')
    expect(box.textContent).toMatch(words)
    expect(box.textContent).not.toMatch(/No difference/)
  })

  it('says so when the record cannot be read', async () => {
    draw({ error: 'record-unavailable' }, 503)
    expect((await screen.findByTestId('cloud-watch')).textContent).toMatch(/cannot be read now/)
  })

  it.each([
    ['no owner', { error: 'owner-only' }, 403],
    ['a Sovereign before its cutover', { watches: false, clouds: [] }, 200],
  ])('shows nothing to %s', async (_name, body, status) => {
    draw(body, status)
    await waitFor(() => expect(fetchMock).toHaveBeenCalled())
    await new Promise((done) => setTimeout(done, 20))
    expect(screen.queryByTestId('cloud-watch')).toBeNull()
  })
})
