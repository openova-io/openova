/**
 * ParentAccessPanel.test.tsx: the block "The parent's access" in each state,
 * from the answer of the API to the words on the page.
 */

import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { parseParentAccess } from '@/shared/types/parentAccess'
import { ParentAccessPanel } from './ParentAccessPanel'
import { SovereigntyCard } from './SovereigntyCard'

const T = '2030-01-01T10:00:00Z'
const out = { state: 'out', readAt: T }
const heard = { ...out, since: T, released: true, coveredFrom: T, coveredTo: '2030-01-01T11:00:00Z', count: 0, accepted: 0 }
// As the kit installs it, a further region runs no API of its own.
const noAPI = { state: 'no-api', readAt: T, why: 'this region runs no API of its own', since: T, released: true, count: 0, accepted: 0 }

function region(name: string, primary: boolean, over: object = {}) {
  return {
    region: name,
    primary,
    account: out,
    ...(primary ? { addresses: { ...out, units: { 'provisioner-access': 0 }, setAt: T } } : { handoverAccount: out }),
    pullSecrets: { ...out, secret: 'a-namespace/registry-pull', count: 0, names: [] },
    requests: primary ? heard : noAPI,
    rows: { state: 'current', readAt: T, newest: T },
    ...over,
  }
}

function report(over: object = {}) {
  return { state: 'out', readAt: T, ageSeconds: 20, egressHold: { seconds: 600, readAt: T }, regions: [region('first', true), region('second', false)], ...over }
}

function show(parentAccess: unknown, receivedAt = Date.now()) {
  const parsed = parseParentAccess({ parentAccess })
  render(<ParentAccessPanel access={parsed && { report: parsed, receivedAt }} onReadAgain={() => {}} />)
}

const stateWord = () => screen.getByTestId('parent-access-state').textContent

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('ParentAccessPanel', () => {
  it('says that the parent is out, with the age of the reading and every region', () => {
    show(report())
    expect(stateWord()).toBe('Out')
    expect(screen.getByRole('region', { name: "The parent's access" })).toBeTruthy()
    expect(screen.getByRole('status').textContent).toContain('The parent is out of every region')
    expect(screen.getByTestId('parent-access-age').textContent).toMatch(/^Read on .+ by this Sovereign itself\.$/)
    expect(screen.getByTestId('parent-access-region-first').textContent).toMatch(/Network settingsOut: as set on .+, no address of the parent is let in; the cloud's firewall itself is not measured here/)
    const second = screen.getByTestId('parent-access-region-second').textContent
    expect(second).toContain('Out: the account that the parent used is gone')
    expect(second).not.toContain('Network')
    expect(second).toContain('Hand-over accountOut: the first login that this region gave out is gone')
    expect(second).toContain("the pull Secret a-namespace/registry-pull keeps no login of the parent's registry; other Secrets are not looked at")
    expect(second).toContain('Calls of the parentNo API here: this region runs no API of its own')
    expect(second).not.toContain('no call was let in')
    expect(screen.getByTestId('parent-access-region-first').textContent).toMatch(/no call was let in since .+; the log read runs from/)
    expect(screen.getByTestId('parent-access-region-first').textContent).not.toContain('Hand-over account')
    expect(screen.queryByTestId('parent-access-rows-second')).toBeNull()
  })

  it('says that the parent is in, and by what', () => {
    show(report({
      state: 'in',
      regions: [region('first', true), region('second', false, { pullSecrets: { state: 'in', readAt: T, why: 'no removal is recorded on it', count: 1, names: ['registry-pull'] } })],
    }))
    expect(stateWord()).toBe('In')
    expect(screen.getByTestId('parent-access-region-second').textContent).toContain('In: no removal is recorded on it (registry-pull)')
  })

  it('says that the parent is in while the hand-over account of a further region has its first login', () => {
    show(report({ regions: [region('first', true), region('second', false, { handoverAccount: { state: 'in', readAt: T, why: 'the first login is still good' } })] }))
    expect(stateWord()).toBe('In')
    expect(screen.getByRole('status').textContent).not.toContain('out of every region')
    expect(screen.getByTestId('parent-access-region-second').textContent).toContain('Hand-over accountIn: the first login is still good')
  })

  it.each([
    ['the present log goes on from it', { state: 'out', readAt: T }, 'since then: none was let in'],
    ['the present log is newer', { state: 'not-read', readAt: T, why: 'the log that is there now begins later' }, 'since then: not known, the log that is there now begins later'],
    ['nothing is said of the time after it', undefined, 'since then: not known, the report does not say'],
  ])('says until when the silence is proven: %s', (_, sinceThen, words) => {
    const requests = { ...heard, proof: { since: T, until: '2030-01-01T10:12:00Z', count: 2 }, sinceThen }
    show(report({ regions: [region('first', true), region('second', false, { requests })] }))
    expect(stateWord()).toBe('Out')
    const said = screen.getByTestId('parent-access-region-second').textContent
    expect(said).toMatch(/no call was let in from .+, proven until .+ \(2 refused or not served\); since then: /)
    expect(said).toContain(words)
  })

  it('says that a call on record keeps the parent in, and tells of one that was not let in', () => {
    const called = (accepted: number) => ({ since: T, last: '2030-01-01T10:20:00Z', count: 1, accepted })
    const second = (requests: object) => report({ regions: [region('first', true), region('second', false, { requests: { ...heard, ...requests } })] })
    show(second({ state: 'in', why: 'the parent called and was let in 1 time(s)', called: called(1) }))
    expect(stateWord()).toBe('In')
    expect(screen.getByTestId('parent-access-region-second').textContent).toContain('In: the parent called and was let in 1 time(s)')
    cleanup()
    show(second({ called: called(0) }))
    expect(stateWord()).toBe('Out')
    expect(screen.getByTestId('parent-access-region-second').textContent).toMatch(/; the cutover's record keeps 1 call\(s\) of the parent that were refused or not served, the last on .+2030/)
    cleanup()
    show(second({ called: called(1) }))
    expect(stateWord()).toBe('In')
  })

  it('says not known, with the reason, when a region did not answer', () => {
    show(report({
      state: 'not-read',
      regions: [region('first', true), region('second', false, { account: { state: 'not-read', readAt: T, why: 'the region did not answer' } })],
      notRead: ['region third'],
    }))
    expect(stateWord()).toBe('Not known')
    expect(screen.getByRole('status').textContent).toContain('It is not known')
    expect(screen.getByTestId('parent-access-region-second').textContent).toContain('Not known: the region did not answer')
    expect(screen.getByTestId('parent-access-missing').textContent).toBe('Not read: region third.')
  })

  it('says that the first reading still runs', () => {
    show({ state: 'not-read', ageSeconds: 0, egressHold: { seconds: 0, readAt: '' }, regions: [], notRead: ['the first reading has not ended yet'] })
    expect(stateWord()).toBe('Not known')
    expect(screen.getByTestId('parent-access-age').textContent).toBe('The first reading has not ended yet.')
  })

  it('calls an old reading not known and shows its facts no more', () => {
    show(report({ ageSeconds: 200 }), Date.now() - 200_000)
    expect(stateWord()).toBe('Not known')
    expect(screen.getByTestId('parent-access-age').textContent).toContain('which is too old')
    expect(screen.queryByTestId('parent-access-region-first')).toBeNull()
  })

  it('says that the lists of a region may be old', () => {
    show(report({ regions: [region('first', true, { rows: { state: 'behind', readAt: T, why: 'they are 6h0m0s behind it' } })] }))
    expect(stateWord()).toBe('Out')
    expect(screen.getByTestId('parent-access-rows-first').textContent).toContain('old rows for this region: they are 6h0m0s behind it')
  })

  it('says not known, with a way to ask again, when no answer ever came', () => {
    const ask = vi.fn()
    render(<ParentAccessPanel access={{ receivedAt: Date.now(), failed: true }} onReadAgain={ask} />)
    expect(stateWord()).toBe('Not known')
    expect(screen.getByRole('status').textContent).toContain('There is no reading yet. The last try to read it got no answer.')
    fireEvent.click(screen.getByRole('button', { name: 'Read again' }))
    expect(ask).toHaveBeenCalledTimes(1)
  })

  it('shows nothing where the answer carries no report', () => {
    show(undefined)
    expect(screen.queryByTestId('parent-access')).toBeNull()
  })
})

describe('parseParentAccess never reads a gap as "out"', () => {
  it.each([
    ['no region', report({ regions: [] })],
    ['no region that runs an API', report({ regions: [region('first', true, { requests: noAPI }), region('second', false)] })],
    ['a further region whose API is down', report({ regions: [region('first', true), region('second', false, { requests: { state: 'not-read', readAt: T, why: 'it does not run' } })] })],
    ['the word "no-api" on another fact', report({ regions: [region('first', true), region('second', false, { account: { state: 'no-api', readAt: T } })] })],
    ['a region that was not read', report({ notRead: ['region third'] })],
    ['a fact that is missing', report({ regions: [region('first', true, { requests: undefined })] })],
    ['the first region without its addresses', report({ regions: [region('first', true, { addresses: undefined })] })],
    ['a further region without its hand-over account', report({ regions: [region('first', true), region('second', false, { handoverAccount: undefined })] })],
    ['a state it does not know', report({ regions: [region('first', true, { account: { state: 'fine', readAt: T } })] })],
    ['no time of the reading', report({ readAt: undefined })],
    ['no object', 'out'],
  ])('%s', (_, parentAccess) => {
    expect(parseParentAccess({ parentAccess })?.state).toBe('not-read')
  })

  it('a call on record is said in a region without an API too', () => {
    const requests = { ...noAPI, called: { since: T, last: T, count: 1, accepted: 1 } }
    expect(parseParentAccess({ parentAccess: report({ regions: [region('first', true), region('second', false, { requests })] }) })?.state).toBe('in')
  })

  it('a fact that is in wins over a report that says out', () => {
    expect(parseParentAccess({ parentAccess: report({ regions: [region('first', true, { account: { state: 'in', readAt: T } })] }) })?.state).toBe('in')
  })
})

describe('SovereigntyCard with the report', () => {
  beforeEach(() => vi.useFakeTimers())

  it('looks once more, and only once, when the answer is an old reading', async () => {
    const fetchMock = vi.fn(async () => ({
      ok: true,
      status: 200,
      json: async () => ({ state: 'sovereign', cutoverComplete: true, steps: [], parentAccess: report({ ageSeconds: 4_000 }) }),
    }))
    vi.stubGlobal('fetch', fetchMock)
    vi.stubGlobal('EventSource', class {
      addEventListener() {}
      removeEventListener() {}
      close() {}
    })
    render(<SovereigntyCard />)
    await act(() => vi.advanceTimersByTimeAsync(100))
    expect(stateWord()).toBe('Not known')
    const before = fetchMock.mock.calls.length
    await act(() => vi.advanceTimersByTimeAsync(10 * 60_000))
    expect(fetchMock.mock.calls.length).toBe(before + 1)
  })

  it('reads it again when asked or shown again, never by itself, and lets it grow old', async () => {
    let fails = false
    let state = 'in'
    const fetchMock = vi.fn(async () => {
      if (fails) throw new Error('no answer')
      return { ok: true, status: 200, json: async () => ({ state: 'sovereign', cutoverComplete: true, steps: [], parentAccess: report({ state, ageSeconds: 0 }) }) }
    })
    vi.stubGlobal('fetch', fetchMock)
    vi.stubGlobal('EventSource', class {
      addEventListener() {}
      removeEventListener() {}
      close() {}
    })
    const pass = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms))
    const press = async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Read again' }))
      await pass(10)
    }
    render(<SovereigntyCard />)
    await pass(100)
    expect(stateWord()).toBe('In')
    state = 'out'
    const before = fetchMock.mock.calls.length
    await pass(4 * 60_000)
    expect(fetchMock.mock.calls.length).toBe(before)
    expect(stateWord()).toBe('In')
    await pass(2 * 60_000)
    expect(fetchMock.mock.calls.length).toBe(before)
    expect(stateWord()).toBe('Not known')
    await press()
    expect(stateWord()).toBe('Out')

    fails = true
    await press()
    expect(stateWord()).toBe('Out')
    expect(screen.getByTestId('parent-access-age').textContent).toContain('got no answer')
    await pass(6 * 60_000)
    expect(stateWord()).toBe('Not known')

    fails = false
    document.dispatchEvent(new Event('visibilitychange'))
    await pass(10)
    expect(stateWord()).toBe('Out')
    expect(screen.getByTestId('parent-access-age').textContent).not.toContain('got no answer')
  })
})
