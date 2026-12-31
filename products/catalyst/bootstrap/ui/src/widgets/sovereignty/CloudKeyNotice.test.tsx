/**
 * The notice of the cloud key (ADR-0060): what the owner reads and can do for
 * each reason, in the shape GET /api/v1/sovereign/cloud-key answers.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { FakeEventSource } from '@/test/fakeEventSource'
import { resetLiveStreams } from '@/lib/liveStream'
import { NotificationBell, NotificationProvider } from '@/shared/ui/notifications'

vi.mock('@/shared/lib/detectMode', () => ({ DETECTED_MODE: { mode: 'sovereign', sovereignFQDN: 'sov.example.test' } }))
// One object, as the real router is: the notifier's effect depends on it.
const router = vi.hoisted(() => ({ navigate: vi.fn() }))
const { navigate } = router
vi.mock('@tanstack/react-router', () => ({
  useRouter: () => router,
  Link: ({ to, hash, children, ...rest }: { to: string; hash: string; children: ReactNode }) => (
    <a href={`${to}#${hash}`} {...rest}>{children}</a>
  ),
}))

import { CloudKeyNotice, CloudKeyNotifier, CloudKeyReminder } from './CloudKeyNotice'

const SECRET = 'not-a-real-secret-0001'
const fetchMock = vi.fn()
const answer = (status: number, body: unknown) => ({ ok: status < 300, status, json: async () => body })

/** The JSON of `cloudKey.notice` with what the API adds to it. */
const notice = (reason: string, more: Record<string, unknown> = {}) => ({
  reason,
  provider: 'aws',
  fields: ['access_key', 'secret_key'],
  keyIdEnd: 'WXYZ',
  since: '2026-12-28T08:00:00Z',
  checkedAt: '2026-12-28T09:00:00Z',
  detail: 'what the cloud said',
  takesKey: false,
  mayDeleteOldKey: false,
  accessKeysURL: 'https://cloud.example.test/keys',
  steps: [],
  ...more,
})
const viewOf = (more: Record<string, unknown> = {}) => ({ state: 'notice', shared: false, canMarkShared: [], ...more })
const REPLACED = { replacedAt: '2026-12-28T07:00:00Z' }

/** Answers GET with the view and every other call with `act`. */
function serve(view: unknown, act: { status: number; body: unknown } = { status: 200, body: {} }, viewStatus = 200) {
  fetchMock.mockImplementation(async (_url: string, init?: RequestInit) =>
    init?.method && init.method !== 'GET' ? answer(act.status, act.body) : answer(viewStatus, view),
  )
}
const acts = () => fetchMock.mock.calls.filter(([, init]) => init?.method && init.method !== 'GET') as [string, RequestInit][]
const draw = (node: ReactNode) =>
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <NotificationProvider>{node}</NotificationProvider>
    </QueryClientProvider>,
  )

beforeEach(() => {
  localStorage.clear()
  navigate.mockReset()
  fetchMock.mockReset()
  vi.stubGlobal('fetch', fetchMock)
})
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('each reason', () => {
  const ASKS = { takesKey: true }
  const ENDS = { mayDeleteOldKey: true }
  const ENDED_FOR_ME = { canConfirmUnused: true }
  it.each([
    ['shared-key', { shared: true }, ASKS, /may be used by something else/, 'form'],
    ['no-api', {}, ASKS, /offers no way to create a key/, 'form'],
    ['unsuitable-identity', {}, ASKS, /must not create keys/, 'form'],
    ['right-missing', {}, ASKS, /no right to create keys/, 'form'],
    ['limit-reached', {}, ASKS, /allows no further key/, 'form'],
    ['unconfirmed-key', {}, ASKS, /ends in WXYZ/, 'form'],
    ['new-key-refused', {}, ASKS, /did not accept the new key/, 'form'],
    ['reader-held', {}, {}, /next restart of that node/, ''],
    ['still-used', REPLACED, {}, /Something still calls aws/, ''],
    ['use-unreadable', REPLACED, ENDED_FOR_ME, /could not prove that the old key whose ID ends in WXYZ is unused/, 'confirm'],
    ['cloud-not-measured', REPLACED, {}, /does not end the old key whose ID ends in WXYZ yet.*Nothing is asked of you/, ''],
    ['end-refused', REPLACED, ENDS, /did not let it end the old one/, 'delete'],
    ['first-key-still-valid', REPLACED, ENDS, /still accepts the old one/, 'delete'],
    ['a-later-reason', {}, {}, /could not finish the replacement/, ''],
  ])('%s says what is asked and holds nothing up', async (reason, view, does, words, act) => {
    serve(viewOf({ ...view, notice: notice(reason, does) }))
    draw(<CloudKeyNotice />)
    const box = await screen.findByTestId('cloud-key-notice')
    expect(box.dataset.reason).toBe(reason)
    expect(box.textContent).toMatch(words)
    expect(box.textContent).toMatch(/Nothing waits for this/)
    expect(screen.getByTestId('cloud-key-detail').textContent).toBe('what the cloud said')
    expect(screen.queryByTestId('own-cloud-key-form') !== null).toBe(act === 'form')
    expect(screen.queryByTestId('cloud-key-delete-old') !== null).toBe(act === 'delete')
    expect(screen.queryByTestId('cloud-key-confirm-unused') !== null).toBe(act === 'confirm')
    expect(screen.queryByTestId('cloud-key-steps') !== null).toBe(act === 'form' || act === 'delete')
    if (act === 'confirm') expect(screen.queryByTestId('cloud-key-link'), 'nobody is sent to the cloud').toBeNull()
    expect(screen.getByTestId('cloud-key-check')).toBeTruthy()
  })

  it('promises no end of a key for which there is no measurement', async () => {
    serve(viewOf({ ...REPLACED, notice: notice('cloud-not-measured') }))
    draw(<><CloudKeyNotice /><CloudKeyReminder /></>)
    for (const id of ['cloud-key-notice', 'cloud-key-reminder']) {
      const said = (await screen.findByTestId(id)).textContent
      expect(said).toMatch(/only by such a measurement, and there may never be one/)
      expect(said).not.toMatch(/upgrade|release|will end|then ends|by itself/i)
    }
  })

  it('tells of a cutover that stopped and does not say that nothing waits', async () => {
    serve(viewOf({ state: '', shared: true, notice: notice('pivot-failed', ASKS) }))
    draw(<CloudKeyNotice />)
    const box = await screen.findByTestId('cloud-key-notice')
    expect(box.textContent).toMatch(/cutover then goes on/)
    expect(box.textContent).not.toMatch(/Nothing waits/)
    expect(screen.queryByTestId('cloud-key-check')).toBeNull()
  })

  it.each(['use-unreadable', 'end-refused', 'first-key-still-valid'])('%s offers no end of an old key that something else uses', async (reason) => {
    serve(viewOf({ ...REPLACED, notice: notice(reason, { keepOldKey: true }) }))
    draw(<CloudKeyNotice />)
    expect((await screen.findByTestId('cloud-key-keep-old')).textContent).toMatch(/Do not delete it/)
    for (const id of ['cloud-key-delete-old', 'cloud-key-confirm-unused', 'cloud-key-steps', 'cloud-key-link']) {
      expect(screen.queryByTestId(id), id).toBeNull()
    }
  })

  it.each(['use-unreadable', 'end-refused', 'first-key-still-valid'])('%s about an earlier key offers nothing and tells the two keys apart', async (reason) => {
    serve(viewOf({ ...REPLACED, state: 'replacing', canMarkShared: ['old'], notice: notice(reason, { earlierKey: true, keyIdEnd: 'ED01' }) }))
    draw(<CloudKeyNotice />)
    const box = await screen.findByTestId('cloud-key-notice')
    expect(box.textContent).toMatch(/An earlier cloud key was left as it is.*earlier key whose ID ends in ED01.*asks nothing of you/)
    expect(box.textContent).not.toMatch(/old key/)
    expect(screen.getByTestId('cloud-key-mark-old').textContent).toBe('Something else uses the key that is being replaced now: do not end it')
    for (const id of ['cloud-key-delete-old', 'cloud-key-confirm-unused', 'cloud-key-steps', 'cloud-key-link']) {
      expect(screen.queryByTestId(id), id).toBeNull()
    }
  })

  it('says that a key beside the one in use was left, and asks for nothing', async () => {
    serve(viewOf({ shared: false, notice: notice('shared-key') }))
    draw(<CloudKeyNotice />)
    const box = await screen.findByTestId('cloud-key-notice')
    expect(box.textContent).toMatch(/The key whose ID ends in WXYZ may be used by something else.*nobody needs to/)
    expect(screen.queryByTestId('own-cloud-key-form')).toBeNull()
  })

  it('does not say that nothing waits when no key works', async () => {
    serve(viewOf({ state: 'replacing', notice: notice('no-key-accepted', ASKS) }))
    draw(<CloudKeyNotice />)
    const box = await screen.findByTestId('cloud-key-notice')
    expect(box.textContent).toMatch(/nothing on this Sovereign that needs aws works/)
    expect(box.textContent).not.toMatch(/Nothing waits/)
    expect(screen.getByTestId('cloud-key-status').textContent).not.toMatch(/Nothing is asked of you/)
    expect(screen.getByTestId('own-cloud-key-form')).toBeTruthy()
  })

  it('never offers to delete a shared key', async () => {
    serve(viewOf({ ...REPLACED, shared: true, notice: notice('shared-key') }))
    draw(<CloudKeyNotice />)
    expect((await screen.findByTestId('cloud-key-keep-old')).textContent).toMatch(/Do not delete it/)
    expect(screen.queryByTestId('cloud-key-delete-old')).toBeNull()
  })

  it.each([
    ['https://cloud.example.test/keys', undefined, 'https://cloud.example.test/keys'],
    ['https://cloud.example.test/keys', 'https://sso.example.test/', 'https://sso.example.test/'],
    ['http://cloud.example.test/keys', undefined, null],
    ['javascript:alert(1)', undefined, null],
  ])('links %s only over https', async (accessKeysURL, signInURL, href) => {
    serve(viewOf({ notice: notice('no-api', { ...ASKS, accessKeysURL, signInURL }) }))
    draw(<CloudKeyNotice />)
    await screen.findByTestId('cloud-key-notice')
    expect(screen.queryByTestId('cloud-key-link')?.getAttribute('href') ?? null).toBe(href)
  })
})

describe('no notice', () => {
  it.each([401, 403, 404])('shows nothing on HTTP %i', async (status) => {
    serve({ error: 'x' }, undefined, status)
    const { container } = draw(<><CloudKeyNotice /><CloudKeyReminder /></>)
    await waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(screen.queryByTestId('cloud-key-notice')).toBeNull()
    expect(container.textContent).toBe('')
  })

  it('says that the key is settled', async () => {
    serve(viewOf({ state: 'settled' }))
    draw(<CloudKeyNotice />)
    expect(await screen.findByText(/a cloud key of its own/)).toBeTruthy()
    expect(screen.queryByTestId('cloud-key-notice')).toBeNull()
  })

  it('says that the state cannot be read', async () => {
    serve({ error: 'status-unavailable' }, undefined, 503)
    draw(<CloudKeyNotice />)
    expect(await screen.findByText(/cannot be read now/)).toBeTruthy()
  })
})

describe('the acts', () => {
  async function form(act: { status: number; body: unknown }) {
    serve(viewOf({ notice: notice('no-api', { takesKey: true }) }), act)
    draw(<CloudKeyNotice />)
    fireEvent.change(await screen.findByLabelText('Access key ID'), { target: { value: 'fake-id' } })
    fireEvent.change(screen.getByLabelText('Secret access key'), { target: { value: SECRET } })
  }
  const store = () => fireEvent.click(screen.getByTestId('own-cloud-key-submit'))

  it('stores nothing until the question is answered', async () => {
    await form({ status: 200, body: { result: 'stored' } })
    for (const a of ['yes', 'no', 'unknown']) expect((screen.getByTestId(`shared-key-${a}`) as HTMLInputElement).checked).toBe(false)
    store()
    expect(acts()).toEqual([])
    expect(screen.getByTestId('shared-key-question').textContent).toMatch(/Choose one of the three/)
    expect(document.activeElement).toBe(screen.getByTestId('shared-key-yes'))
  })

  it.each([
    ['yes', { cloudCredentialShared: true }],
    ['no', { cloudCredentialShared: false }],
    ['unknown', {}],
  ])('sends the answer "%s" with the key', async (choice, sent) => {
    await form({ status: 200, body: { result: 'stored' } })
    fireEvent.click(screen.getByTestId(`shared-key-${choice}`))
    store()
    await waitFor(() => expect(screen.getByTestId('own-cloud-key-stored').textContent).toMatch(/moves to it now[^.]*\.$/))
    const [url, init] = acts()[0]!
    expect(url).toMatch(/\/v1\/sovereign\/cloud-key$/)
    expect(JSON.parse(init.body as string)).toEqual({ credentials: { access_key: 'fake-id', secret_key: SECRET }, ...sent })
    expect((screen.getByTestId(`shared-key-${choice}`) as HTMLInputElement).checked).toBe(false)
    expect(document.body.innerHTML).not.toContain(SECRET)
  })

  it('says that a key once named as shared stays protected', async () => {
    await form({ status: 200, body: { result: 'stored', staysShared: true } })
    fireEvent.click(screen.getByTestId('shared-key-no'))
    store()
    await waitFor(() => expect(screen.getByTestId('own-cloud-key-stored').textContent).toMatch(/moves to it now.*stays protected/))
  })

  it.each([
    ['is-current-key', /works with now/],
    ['is-old-key', /being replaced/],
    ['is-replaced-key', /replaced already/],
  ])('says why the key is refused: %s', async (error, words) => {
    await form({ status: 422, body: { error } })
    fireEvent.click(screen.getByTestId('shared-key-no'))
    store()
    expect((await screen.findByTestId('own-cloud-key-error')).textContent).toMatch(words)
  })

  it.each([
    [202, { result: 'started' }, 'cloud-key-checked', /checks now/],
    [202, { result: 'running' }, 'cloud-key-checked', /running already/],
    [429, { error: 'too-many-tries' }, 'cloud-key-checked-error', /Too many tries/],
  ])('"Check now" (HTTP %i, %o)', async (status, body, where, words) => {
    serve(viewOf({ notice: notice('still-used') }), { status, body })
    draw(<CloudKeyNotice />)
    fireEvent.click(await screen.findByTestId('cloud-key-check'))
    await waitFor(() => expect(screen.getByTestId(where).textContent).toMatch(words))
    expect(acts()[0]![0]).toMatch(/\/cloud-key\/check$/)
  })

  it.each([
    [200, { result: 'marked' }, 'cloud-key-unused', /deletes it after at least seven days/],
    [200, { result: 'marked-not-started' }, 'cloud-key-unused', /at its next pass/],
    [409, { error: 'is-shared-key' }, 'cloud-key-unused-error', /used by something else/],
    [409, { error: 'not-the-old-key' }, 'cloud-key-unused-error', /another one by now/],
  ])('ends the old key for the owner in one click (HTTP %i, %o)', async (status, body, where, words) => {
    serve(viewOf({ ...REPLACED, notice: notice('use-unreadable', { canConfirmUnused: true, fingerprint: 'f0f0' }) }), { status, body })
    draw(<CloudKeyNotice />)
    fireEvent.click(await screen.findByTestId('cloud-key-confirm-unused'))
    await waitFor(() => expect(screen.getByTestId(where).textContent).toMatch(words))
    expect(acts()[0]![0]).toMatch(/\/cloud-key\/unused$/)
    expect(JSON.parse(acts()[0]![1].body as string)).toEqual({ key: 'old', fingerprint: 'f0f0' })
  })

  it('marks the key in use as shared only after a second click', async () => {
    serve(viewOf({ state: 'settled', canMarkShared: ['current'] }), { status: 200, body: { result: 'marked' } })
    draw(<CloudKeyNotice />)
    fireEvent.click(await screen.findByTestId('cloud-key-mark-current'))
    expect(acts()).toEqual([])
    fireEvent.click(screen.getByTestId('cloud-key-mark-confirm'))
    await waitFor(() => expect(screen.getByTestId('cloud-key-marked').textContent).toMatch(/does not end it/))
    expect(acts()[0]![0]).toMatch(/\/cloud-key\/shared$/)
    expect(JSON.parse(acts()[0]![1].body as string)).toEqual({ key: 'current' })
  })
})

describe('while a replacement runs', () => {
  const OFF = '2026-12-20T12:00:00Z'
  const date = (iso: string) => new Date(iso).toLocaleDateString(undefined, { dateStyle: 'long' })

  it('shows since when the old key is off, when it ends and the way back', async () => {
    serve(viewOf({ state: 'disabled', ...REPLACED, firstKeyDisabledAt: OFF, canMarkShared: ['old'] }), { status: 200, body: { result: 'marked' } })
    draw(<CloudKeyNotice />)
    const said = (await screen.findByTestId('cloud-key-disabled')).textContent
    expect(said).toContain(date(OFF))
    expect(said).toContain(date('2026-12-27T12:00:00Z'))
    fireEvent.click(screen.getByText(/switch it on again/))
    await waitFor(() => expect(screen.getByTestId('cloud-key-marked').textContent).toMatch(/switches it on again/))
    expect(JSON.parse(acts()[0]![1].body as string)).toEqual({ key: 'old' })
  })

  it('says that an entered key waits, and until when', async () => {
    const waiting = { since: '2026-12-21T12:00:00Z', until: '2026-12-27T12:00:00Z' }
    serve(viewOf({ state: 'disabled', firstKeyDisabledAt: OFF, waiting, enter: { provider: 'aws', fields: ['access_key'] } }))
    draw(<CloudKeyNotice />)
    const said = (await screen.findByTestId('cloud-key-waiting')).textContent
    expect(said).toMatch(/is stored\. It waits until the old key is deleted/)
    expect(said).toContain(date(waiting.until))
    expect(screen.getByTestId('cloud-key-enter').querySelector('form')).toBeTruthy()
  })

  it('says that an entered key is taken next while the old key is still on', async () => {
    serve(viewOf({ state: 'replacing', waiting: { since: OFF } }))
    draw(<CloudKeyNotice />)
    expect((await screen.findByTestId('cloud-key-waiting')).textContent).toMatch(/next pass/)
  })
})

describe('what makes the console read the state again', () => {
  let undo: () => void
  beforeEach(() => {
    undo = FakeEventSource.install()
  })
  afterEach(() => {
    cleanup()
    resetLiveStreams()
    undo()
  })
  const reads = () => fetchMock.mock.calls.filter(([url]) => String(url).endsWith('/v1/sovereign/cloud-key')).length
  /** Serves the view of the moment, the id of this Sovereign and a session of the Sovereign. */
  const follow = (current: () => unknown) =>
    fetchMock.mockImplementation(async (url: string) => {
      if (url.endsWith('/v1/sovereign/self')) return answer(200, { deploymentId: 'dep-1', sovereignFQDN: 'sov.example.test' })
      if (url.endsWith('/v1/whoami')) return answer(200, {})
      return answer(200, current())
    })

  it('is the status of the cutover and a run of the replacement, and no other object', async () => {
    let view = viewOf({ notice: notice('no-api') })
    follow(() => view)
    draw(<><CloudKeyNotice /><CloudKeyReminder /></>)
    await screen.findByTestId('cloud-key-reminder')
    await waitFor(() => expect(FakeEventSource.live()).toHaveLength(1))
    const es = FakeEventSource.live()[0]!
    expect(decodeURIComponent(es.url)).toContain('/sovereigns/dep-1/k8s/stream?kinds=configmap,job')
    act(() => es.open())
    const say = (kind: string, name: string, namespace = 'catalyst') =>
      act(() => es.emit('message', { cluster: 'dep-1', kind, type: 'MODIFIED', object: { metadata: { name, namespace } }, at: 'now' }))
    const settle = () => act(() => new Promise<void>((done) => setTimeout(done, 400)))
    const before = reads()

    say('configmap', 'another')
    say('configmap', 'self-sovereign-cutover-status', 'elsewhere')
    say('job', 'credential-rotation-1')
    await settle()
    expect(reads()).toBe(before)

    say('configmap', 'self-sovereign-cutover-status')
    await settle()
    expect(reads()).toBe(before + 1)

    view = viewOf({ state: 'settled' })
    say('job', 'cloud-key-replacement-manual-1767081600')
    await waitFor(() => expect(screen.queryByTestId('cloud-key-reminder')).toBeNull())
    expect(reads()).toBe(before + 2)
  })

  it('is nothing while nothing is open: no stream stands', async () => {
    follow(() => viewOf({ state: 'settled' }))
    draw(<CloudKeyNotice />)
    await waitFor(() => expect(reads()).toBe(1))
    await act(() => new Promise<void>((done) => setTimeout(done, 100)))
    expect(FakeEventSource.instances).toHaveLength(0)
  })
})

describe('the reminder and the notification', () => {
  it('leads to the settings and can be put aside for seven days, everywhere at once', async () => {
    serve(viewOf({ notice: notice('no-api', { takesKey: true }) }))
    draw(<><CloudKeyReminder /><CloudKeyNotice /></>)
    expect((await screen.findByTestId('cloud-key-open')).getAttribute('href')).toBe('/settings#cloud-credentials')
    fireEvent.click(screen.getByTestId('cloud-key-reminder-aside'))
    expect(screen.queryByTestId('cloud-key-reminder')).toBeNull()
    expect(screen.getByTestId('cloud-key-aside-until').textContent).toMatch(/put aside until/)
    // The notice itself stays: the owner can still settle it.
    expect(screen.getByTestId('own-cloud-key-form')).toBeTruthy()

    vi.spyOn(Date, 'now').mockReturnValue(Date.now() + 8 * 86_400_000)
    cleanup()
    draw(<CloudKeyReminder />)
    expect(await screen.findByTestId('cloud-key-reminder')).toBeTruthy()
    vi.restoreAllMocks()
  })

  it('follows another tab that takes the reminder back', async () => {
    serve(viewOf({ notice: notice('no-api', { takesKey: true }) }))
    draw(<CloudKeyReminder />)
    fireEvent.click(await screen.findByTestId('cloud-key-reminder-aside'))
    expect(screen.queryByTestId('cloud-key-reminder')).toBeNull()
    localStorage.clear()
    fireEvent(window, new Event('storage'))
    expect(await screen.findByTestId('cloud-key-reminder')).toBeTruthy()
  })

  it('stands in the notification list and leads to the settings', async () => {
    serve(viewOf({ notice: notice('no-api', { takesKey: true }) }))
    draw(<><CloudKeyNotifier /><NotificationBell /></>)
    await waitFor(() => expect(screen.getByTestId('notification-bell').dataset.count).toBe('1'))
    fireEvent.click(screen.getByTestId('notification-bell'))
    fireEvent.click(await screen.findByTestId('cloud-key-notification-open'))
    expect(navigate).toHaveBeenCalledWith({ to: '/settings', hash: 'cloud-credentials' })
    fireEvent.click(screen.getByTestId('cloud-key-notification-aside'))
    await waitFor(() => expect(screen.queryByTestId('cloud-key-notification-open')).toBeNull())
  })
})
