// CTL-628 (ADR-0060): the notice of the cloud key, walked as the owner of the Sovereign. The Sovereign of
// the gate has one state of its key at a time and its key must not change under the other checks, so the
// answers of /api/v1/sovereign/cloud-key are given here, in the shape of the API; everything around them
// (the console, its sign-in, its routes) is the candidate's own. Nothing of these tests reaches the store.
import type { Page, Route } from '@playwright/test'
import { test, expect, consoleURL } from '../fixtures.ts'

const SECRET = 'not-a-real-secret-0001'

/** The JSON of cloudKey.notice with what the API adds to it. */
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
  canConfirmUnused: false,
  keepOldKey: false,
  earlierKey: false,
  accessKeysURL: 'https://cloud.example.test/keys',
  steps: [],
  ...more,
})
const view = (more: Record<string, unknown> = {}) => ({ state: 'notice', shared: false, canMarkShared: [], ...more })

interface Sent {
  call: string
  body: unknown
}
type Answer = { status: number; body: unknown }

/** Answers GET with now.view and each act with now.acts, and keeps what the page sent. */
async function serve(page: Page, first: unknown): Promise<{ view: unknown; acts: Record<string, Answer>; sent: Sent[] }> {
  const now = { view: first, acts: {} as Record<string, Answer>, sent: [] as Sent[] }
  await page.route(/\/api\/v1\/sovereign\/cloud-key(\/[a-z]+)?$/, async (route: Route) => {
    const req = route.request()
    if (req.method() === 'GET') return route.fulfill({ status: 200, json: now.view })
    const call = `${req.method()} ${new URL(req.url()).pathname.replace(/^.*\/cloud-key/, '')}`.trim()
    now.sent.push({ call, body: req.postData() ? req.postDataJSON() : null })
    const a = now.acts[call] ?? { status: 500, body: { error: 'not-expected' } }
    return route.fulfill({ status: a.status, json: a.body })
  })
  return now
}

async function openSettings(page: Page) {
  await page.goto(consoleURL('/settings#cloud-credentials'))
  const box = page.locator('#cloud-credentials')
  await expect(box.getByTestId('cloud-key'), 'the cloud key under Settings').toBeAttached({ timeout: 90_000 })
  return box
}

test('CTL-628 The owner follows the notice, stores a new cloud key and the console says what happens with it', async ({ page }) => {
  const now = await serve(page, view({ notice: notice('no-api', { takesKey: true }) }))
  const box = await openSettings(page)
  const asked = box.getByTestId('cloud-key-notice')
  await expect(asked).toContainText('Nothing waits for this')
  await expect(asked.getByTestId('cloud-key-link')).toHaveAttribute('href', 'https://cloud.example.test/keys')
  await expect(asked.getByTestId('cloud-key-steps').locator('li')).toHaveCount(3)

  await asked.getByLabel('Access key ID').fill('fake-id')
  await asked.getByLabel('Secret access key').fill(SECRET)
  await asked.getByTestId('own-cloud-key-submit').click()
  await expect(asked.getByTestId('shared-key-question'), 'no answer is assumed').toContainText('Choose one of the three answers')
  expect(now.sent, 'nothing is sent without an answer').toEqual([])

  now.acts['PUT'] = { status: 200, body: { result: 'stored' } }
  await asked.getByTestId('shared-key-no').check()
  await asked.getByTestId('own-cloud-key-submit').click()
  await expect(asked.getByTestId('own-cloud-key-stored')).toContainText('The Sovereign moves to it now')
  expect(now.sent).toEqual([{ call: 'PUT', body: { credentials: { access_key: 'fake-id', secret_key: SECRET }, cloudCredentialShared: false } }])
  await expect(asked.getByLabel('Secret access key')).toHaveValue('')
  expect(await page.content(), 'the key stays nowhere in the page').not.toContain(SECRET)

  now.acts['PUT'] = { status: 200, body: { result: 'stored', staysShared: true } }
  await asked.getByLabel('Access key ID').fill('fake-id')
  await asked.getByLabel('Secret access key').fill(SECRET)
  await asked.getByTestId('shared-key-no').check()
  await asked.getByTestId('own-cloud-key-submit').click()
  await expect(asked.getByTestId('own-cloud-key-stored'), 'a key once named as shared stays so').toContainText('so it stays protected')

  now.acts['PUT'] = { status: 422, body: { error: 'is-replaced-key' } }
  await asked.getByLabel('Access key ID').fill('fake-id')
  await asked.getByLabel('Secret access key').fill(SECRET)
  await asked.getByTestId('shared-key-unknown').check()
  await asked.getByTestId('own-cloud-key-submit').click()
  await expect(asked.getByTestId('own-cloud-key-error')).toContainText('a replaced key does not come back')
})

test('CTL-628 The notice stands in the notifications and on the cutover card, and is put aside in one click', async ({ page }) => {
  await serve(page, view({ notice: notice('limit-reached', { takesKey: true }) }))
  await page.goto(consoleURL('/settings#sovereignty'))
  const reminder = page.getByTestId('settings-sovereignty').getByTestId('cloud-key-reminder')
  await expect(reminder).toBeVisible({ timeout: 90_000 })
  await reminder.getByTestId('cloud-key-open').click()
  await expect(page).toHaveURL(/\/settings#cloud-credentials$/)
  await page.getByTestId('notification-bell').click()
  await expect(page.getByTestId('cloud-key-notification-open')).toBeVisible()
  await page.getByTestId('cloud-key-notification-aside').click()
  await expect(page.getByTestId('cloud-key-notification-open')).toHaveCount(0)
  await expect(reminder).toHaveCount(0)
  await expect(page.getByTestId('cloud-key-aside-until')).toContainText('put aside until')
  await page.reload()
  await expect(page.getByTestId('cloud-key-notice'), 'the notice itself stays under Settings').toBeVisible({ timeout: 90_000 })
  await expect(reminder).toHaveCount(0)
})

test('CTL-628 Without a notice the owner is asked nothing', async ({ page }) => {
  await serve(page, view({ state: 'settled' }))
  const box = await openSettings(page)
  await expect(box.getByTestId('cloud-key-status')).toContainText('a cloud key of its own')
  await page.getByTestId('notification-bell').click()
  await expect(page.getByTestId('notification-bell-panel')).toBeVisible()
  for (const id of ['cloud-key-notice', 'cloud-key-reminder', 'cloud-key-notification-open', 'own-cloud-key-form']) {
    await expect(page.getByTestId(id), id).toHaveCount(0)
  }
})

const REPLACED = { replacedAt: '2026-12-28T07:00:00Z' }
const FORM = { takesKey: true }
const DELETE = { mayDeleteOldKey: true }
const CONFIRM = { canConfirmUnused: true, fingerprint: 'f0f0' }
const REASONS: [string, Record<string, unknown>, Record<string, unknown>, string][] = [
  ['shared-key', { shared: true }, FORM, 'may be used by something else'],
  ['no-api', {}, FORM, 'offers no way to create a key'],
  ['unsuitable-identity', {}, FORM, 'must not create keys'],
  ['right-missing', {}, FORM, 'no right to create keys'],
  ['limit-reached', {}, FORM, 'allows no further key'],
  ['unconfirmed-key', {}, FORM, 'did not receive its secret part'],
  ['new-key-refused', {}, FORM, 'did not accept the new key'],
  ['no-key-accepted', {}, FORM, 'accepts neither the key this Sovereign works with nor the new one'],
  ['reader-held', {}, {}, 'still holds the old key'],
  ['still-used', REPLACED, {}, 'with the old key whose ID ends in WXYZ'],
  ['use-unreadable', REPLACED, CONFIRM, 'could not prove that the old key whose ID ends in WXYZ is unused'],
  ['cloud-not-measured', REPLACED, {}, 'does not end the old key whose ID ends in WXYZ yet'],
  ['end-refused', REPLACED, DELETE, 'did not let it end the old one'],
  ['first-key-still-valid', REPLACED, DELETE, 'still accepts the old one'],
]
for (const [reason, state, does, words] of REASONS) {
  test(`CTL-628 The notice of the reason ${reason} says what to do, and "Check now" asks the Sovereign`, async ({ page }) => {
    const now = await serve(page, view({ ...state, notice: notice(reason, does) }))
    now.acts['POST /check'] = { status: 202, body: { result: 'started' } }
    const asked = (await openSettings(page)).getByTestId('cloud-key-notice')
    await expect(asked).toHaveAttribute('data-reason', reason)
    await expect(asked).toContainText(words)
    await expect(asked.getByTestId('own-cloud-key-form')).toHaveCount(does === FORM ? 1 : 0)
    await expect(asked.getByTestId('cloud-key-delete-old')).toHaveCount(does === DELETE ? 1 : 0)
    await expect(asked.getByTestId('cloud-key-confirm-unused')).toHaveCount(does === CONFIRM ? 1 : 0)
    now.view = view({ state: 'settled' })
    await asked.getByTestId('cloud-key-check').click()
    await expect(page.getByTestId('cloud-key-notice'), 'the settled notice leaves').toHaveCount(0)
    expect(now.sent).toEqual([{ call: 'POST /check', body: null }])
  })
}

test('CTL-628 The owner says that nothing else uses the old key, and the Sovereign ends it without him', async ({ page }) => {
  const now = await serve(page, view({ state: 'replacing', ...REPLACED, canMarkShared: ['old'], notice: notice('use-unreadable', CONFIRM) }))
  now.acts['POST /unused'] = { status: 200, body: { result: 'marked' } }
  const asked = (await openSettings(page)).getByTestId('cloud-key-notice')
  await expect(asked.getByTestId('cloud-key-link'), 'nobody is sent to the cloud').toHaveCount(0)
  await expect(asked.getByTestId('cloud-key-steps')).toHaveCount(0)
  await asked.getByRole('button', { name: 'Nothing else uses the old key' }).click()
  await expect(asked.getByTestId('cloud-key-unused')).toContainText('deletes it after at least seven days')
  expect(now.sent).toEqual([{ call: 'POST /unused', body: { key: 'old', fingerprint: 'f0f0' } }])
})

test('CTL-628 Nobody is told to delete an old key that something else uses', async ({ page }) => {
  const now = await serve(page, view({ ...REPLACED, notice: notice('first-key-still-valid', { keepOldKey: true }) }))
  const asked = (await openSettings(page)).getByTestId('cloud-key-notice')
  await expect(asked.getByTestId('cloud-key-keep-old')).toContainText('Do not delete it')
  for (const id of ['cloud-key-delete-old', 'cloud-key-confirm-unused', 'cloud-key-steps', 'cloud-key-link']) {
    await expect(asked.getByTestId(id), id).toHaveCount(0)
  }
  expect(now.sent).toEqual([])
})

test('CTL-628 A notice of an earlier key offers no end of any key', async ({ page }) => {
  const now = await serve(page, view({ ...REPLACED, state: 'replacing', canMarkShared: ['old'], notice: notice('first-key-still-valid', { earlierKey: true, keyIdEnd: 'ED01' }) }))
  const box = await openSettings(page)
  const asked = box.getByTestId('cloud-key-notice')
  await expect(asked).toContainText('the earlier key whose ID ends in ED01')
  await expect(box.getByTestId('cloud-key-mark-old')).toContainText('the key that is being replaced now')
  for (const id of ['cloud-key-delete-old', 'cloud-key-confirm-unused', 'cloud-key-steps', 'cloud-key-link']) {
    await expect(asked.getByTestId(id), id).toHaveCount(0)
  }
  expect(now.sent).toEqual([])
})

test('CTL-628 While the old key is switched off the console shows its dates, a waiting key and the way back', async ({ page }) => {
  const now = await serve(page, view({
    state: 'disabled', ...REPLACED, firstKeyDisabledAt: '2026-12-20T12:00:00Z', canMarkShared: ['old'],
    waiting: { since: '2026-12-21T12:00:00Z', until: '2026-12-27T12:00:00Z' },
    enter: { provider: 'aws', fields: ['access_key', 'secret_key'] },
  }))
  now.acts['POST /shared'] = { status: 200, body: { result: 'marked' } }
  now.acts['PUT'] = { status: 200, body: { result: 'waiting' } }
  const box = await openSettings(page)
  await expect(box.getByTestId('cloud-key-disabled')).toContainText('December 20, 2026')
  await expect(box.getByTestId('cloud-key-disabled')).toContainText('December 27, 2026')
  await expect(box.getByTestId('cloud-key-waiting')).toContainText('waits until the old key is deleted, on December 27, 2026')

  await box.getByText('Enter a new cloud key yourself').click()
  await box.getByLabel('Access key ID').fill('fake-id')
  await box.getByLabel('Secret access key').fill(SECRET)
  await box.getByTestId('shared-key-yes').check()
  await box.getByTestId('own-cloud-key-submit').click()
  await expect(box.getByTestId('own-cloud-key-stored')).toContainText('waits until the old key is deleted')

  await box.getByRole('button', { name: 'switch it on again' }).click()
  await expect(box.getByTestId('cloud-key-marked')).toContainText('switches it on again')
  expect(now.sent.map((s) => s.call)).toEqual(['PUT', 'POST /shared'])
  expect(now.sent[1].body).toEqual({ key: 'old' })
})
