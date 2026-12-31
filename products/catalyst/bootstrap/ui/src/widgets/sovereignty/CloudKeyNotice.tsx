/**
 * CloudKeyNotice — what the owner is asked to do about the Sovereign's cloud
 * key when the Sovereign cannot replace it by itself (ADR-0060). It holds
 * nothing up: the Sovereign works on, and the notice stays until it is settled
 * or is put aside for seven days.
 *
 *   • CloudKeyNotice   — all of it: Settings > Cloud credentials
 *   • CloudKeyReminder — one sentence and the way there: the cutover card
 *   • CloudKeyNotifier — the same, in the notification list
 */

import { useEffect, useState } from 'react'
import { Link, useRouter } from '@tanstack/react-router'
import { Button } from '@/shared/ui/button'
import { useOptionalNotifications } from '@/shared/ui/notifications'
import { OwnCloudKeyForm } from './OwnCloudKeyForm'
import {
  PUT_ASIDE_DAYS,
  confirmUnused,
  markShared,
  noticeKey,
  putAside,
  requestCheck,
  takeBack,
  useAsideUntil,
  useCloudKey,
  type ActResult,
  type CloudKeyNoticeData,
  type CloudKeyView,
} from './cloudKey'

const SETTINGS = { to: '/settings', hash: 'cloud-credentials' } as const

const day = (at: number) => new Date(at).toLocaleDateString(undefined, { dateStyle: 'long' })

function timeOf(iso: string): string {
  const t = Date.parse(iso)
  return Number.isNaN(t) ? iso : new Date(t).toLocaleString(undefined, { hour12: false })
}

const ending = (n: CloudKeyNoticeData) => (n.keyIdEnd ? ` whose ID ends in ${n.keyIdEnd}` : '')

interface Words {
  title: string
  /** What is asked and why, in one sentence or two. */
  ask: string
  /** The cutover does wait for this one; every other notice holds nothing up. */
  holds?: boolean
  /** What the notice holds up, where that is not nothing. */
  effect?: string
}

/** One text per reason. A reason of a later release gets the last one, with its detail. */
function wordsOf(view: CloudKeyView, n: CloudKeyNoticeData): Words {
  const cloud = n.provider || 'your cloud'
  const newKey = `Create a new access key at ${cloud} and enter it here.`
  if (n.earlierKey) {
    return {
      title: 'An earlier cloud key was left as it is',
      ask: `${cloud} may still accept the earlier key${ending(n)}. The Sovereign can no longer check whether something else uses it, so it does not end it and asks nothing of you.`,
    }
  }
  switch (n.reason) {
    case 'shared-key':
      return view.replacedAt || !view.shared
        ? { title: 'A cloud key was left as it is', ask: `The key${ending(n)} may be used by something else, so the Sovereign did not end it and nobody needs to. This Sovereign works with another key.` }
        : { title: 'Give this Sovereign a cloud key of its own', ask: `The key this Sovereign works with may be used by something else, so the Sovereign does not replace it by itself. ${newKey}` }
    case 'pivot-failed':
      return {
        title: 'The cutover stopped at the cloud key',
        ask: `If ${cloud} no longer accepts the key this Sovereign works with, create a new access key there and enter it here.`,
        holds: true,
        effect: 'The cutover then goes on with the new key.',
      }
    case 'no-api':
      return { title: 'Give this Sovereign a new cloud key', ask: `${cloud} offers no way to create a key from here, so the Sovereign cannot replace its first key by itself. ${newKey}` }
    case 'unsuitable-identity':
      return { title: 'Give this Sovereign a new cloud key', ask: `The first key belongs to an identity at ${cloud} for which the Sovereign must not create keys. ${newKey}` }
    case 'right-missing':
      return { title: 'Give this Sovereign a new cloud key', ask: `The first key has no right to create keys at ${cloud}. ${newKey} Or give its identity that right and check again.` }
    case 'limit-reached':
      return { title: 'Make room for a new cloud key', ask: `${cloud} allows no further key for this identity. Remove a key there that nothing uses and check again, or create a key for another identity and enter it here.` }
    case 'unconfirmed-key':
      return { title: 'Remove an unused cloud key', ask: `The Sovereign created a key at ${cloud} but did not receive its secret part, so that key${ending(n)} is used by nothing. Remove that one key there and check again, or create a new key and enter it here.` }
    case 'new-key-refused':
      return { title: 'The new cloud key is refused', ask: `${cloud} or the Sovereign did not accept the new key, so it is not used. ${newKey}` }
    case 'no-key-accepted':
      return {
        title: 'No cloud key works any more',
        ask: `${cloud} accepts neither the key this Sovereign works with nor the new one. ${newKey}`,
        effect: `Until then nothing on this Sovereign that needs ${cloud} works.`,
      }
    case 'reader-held':
      return { title: 'The new cloud key is not in use everywhere yet', ask: 'A part of the platform still holds the old key. Both keys must stay as they are. The Sovereign tries again by itself; where a node holds the key, this ends at the next restart of that node.' }
    case 'still-used':
      return { title: 'The old cloud key is still used', ask: `Something still calls ${cloud} with the old key${ending(n)}. Find out what uses it before the key ends; until then the Sovereign leaves it alone.` }
    case 'use-unreadable':
      return { title: 'Does anything else use the old cloud key?', ask: `This Sovereign runs on its new key. It could not prove that the old key${ending(n)} is unused, because ${cloud} does not tell when it was last used. If nothing else uses it, say so here and the Sovereign ends it by itself.` }
    case 'cloud-not-measured':
      return { title: 'The old cloud key stays valid for now', ask: `This Sovereign runs on its new key. It does not end the old key${ending(n)} yet, because no measurement of this cloud shows how ${cloud} behaves when a key is ended. It ends the key only by such a measurement, and there may never be one that allows it. Nothing is asked of you.` }
    case 'end-refused':
      return { title: 'The old cloud key could not be ended', ask: `This Sovereign runs on its new key, but ${cloud} did not let it end the old one.` }
    case 'first-key-still-valid':
      return { title: 'The old cloud key still works', ask: `This Sovereign runs on its new key, but ${cloud} still accepts the old one.` }
    default:
      return { title: 'The cloud key needs your attention', ask: `The Sovereign could not finish the replacement of its key at ${cloud}.` }
  }
}

/** The numbered steps: those of the pack for a new key, else the ones every cloud has. */
function stepsOf(n: CloudKeyNoticeData): readonly string[] {
  if (n.mayDeleteOldKey) {
    return [
      `Open the access key page of ${n.provider}.`,
      `Find the key${ending(n)}. Delete that key only.`,
      'Come back and press “Check now”.',
    ]
  }
  if (!n.takesKey) return []
  if (n.steps.length > 0) return n.steps
  return [
    `Open the access key page of ${n.provider} and sign in as the identity this Sovereign is to work with.`,
    'Create one new access key and keep the page open: most clouds show the secret part only once.',
    'Enter the key below.',
  ]
}

const BOX = 'rounded-md border border-[var(--color-accent)] bg-[var(--color-bg)] p-4 text-sm text-[var(--color-text)]'
const LINK = 'font-medium text-[var(--color-text-strong)] underline underline-offset-2 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--color-text-strong)]'

/** One sentence on where the key stands; it stays beside a notice. */
function StateText({ view }: { view: CloudKeyView }) {
  const off = Date.parse(view.firstKeyDisabledAt)
  switch (view.state) {
    case 'replacing':
      return <p>The Sovereign is moving to a new cloud key.{view.notice ? '' : ' Nothing is asked of you.'}</p>
    case 'disabled':
      return (
        <p data-testid="cloud-key-disabled">
          {Number.isNaN(off)
            ? 'This Sovereign runs on its new cloud key. The old key is switched off. The Sovereign deletes it after at least seven days without trouble.'
            : `This Sovereign runs on its new cloud key. The old key was switched off on ${day(off)}. The Sovereign deletes it on ${day(off + 7 * 86_400_000)} at the earliest.`}
        </p>
      )
    case 'settled':
      return <p>This Sovereign works with a cloud key of its own.</p>
    default:
      return null
  }
}

/** A key that was entered and is not taken yet: it is not lost. */
function WaitingText({ waiting }: { waiting: NonNullable<CloudKeyView['waiting']> }) {
  const until = Date.parse(waiting.until)
  return (
    <p data-testid="cloud-key-waiting" className="mt-1">
      The key you entered{waiting.since ? ` on ${timeOf(waiting.since)}` : ''} is stored.{' '}
      {Number.isNaN(until)
        ? 'The Sovereign turns to it at its next pass, within a few minutes.'
        : `It waits until the old key is deleted, on ${day(until)} at the earliest. The Sovereign then moves to it by itself.`}
    </p>
  )
}

/** What came of an act: a status, or an alert when it was refused. */
function ActText({ result, testId }: { result: ActResult | null; testId: string }) {
  return (
    <>
      <p role="status" data-testid={testId} className="mt-2 text-sm text-[var(--color-text)] empty:hidden">
        {result?.ok ? result.text : ''}
      </p>
      {result && !result.ok ? (
        <p role="alert" data-testid={`${testId}-error`} className="mt-2 text-sm text-[var(--color-danger)]">
          {result.text}
        </p>
      ) : null}
    </>
  )
}

/** The owner says that something else uses a key. It cannot be taken back, so for the key in use the page asks once more. */
function MarkShared({ view, onDone }: { view: CloudKeyView; onDone: () => void }) {
  const [asking, setAsking] = useState(false)
  const [sending, setSending] = useState(false)
  const [result, setResult] = useState<ActResult | null>(null)
  const old = view.canMarkShared.includes('old') && view.state !== 'first'
  const current = view.canMarkShared.includes('current')
  // Beside a notice of an earlier key, "the old key" would say the wrong one.
  const oldName = view.notice?.earlierKey ? 'the key that is being replaced now' : 'the old key'

  async function mark(key: 'current' | 'old') {
    setSending(true)
    setResult(null)
    const got = await markShared(key)
    setSending(false)
    if (got.ok) setAsking(false)
    setResult(got)
    onDone()
  }

  return (
    <div>
      {(old || current) && !asking ? (
        <div className="mt-2 flex flex-wrap gap-2">
          {old ? (
            <Button size="sm" variant="secondary" onClick={() => void mark('old')} loading={sending} data-testid="cloud-key-mark-old">
              {view.state === 'disabled' ? `Something still uses ${oldName}: switch it on again` : `Something else uses ${oldName}: do not end it`}
            </Button>
          ) : null}
          {current ? (
            <Button size="sm" variant="ghost" onClick={() => setAsking(true)} data-testid="cloud-key-mark-current">
              Something else uses this Sovereign’s key too
            </Button>
          ) : null}
        </div>
      ) : null}
      {asking ? (
        <div role="group" aria-labelledby="cloud-key-mark-text" className={`mt-2 ${BOX}`}>
          <p id="cloud-key-mark-text">
            The Sovereign then never replaces the key it works with now by itself and never ends it. This cannot be taken back for this key;
            only a new key gets a new answer.
          </p>
          <div className="mt-2 flex flex-wrap gap-2">
            <Button size="sm" autoFocus onClick={() => void mark('current')} loading={sending} data-testid="cloud-key-mark-confirm">
              Mark the key as used by something else
            </Button>
            <Button size="sm" variant="ghost" onClick={() => setAsking(false)} data-testid="cloud-key-mark-cancel">
              Cancel
            </Button>
          </div>
        </div>
      ) : null}
      <ActText result={result} testId="cloud-key-marked" />
    </div>
  )
}

/** The one act that ends an old key whose last use the cloud does not tell: nobody goes to the cloud for it. */
function ConfirmUnused({ fingerprint, onDone }: { fingerprint: string; onDone: () => void }) {
  const [sending, setSending] = useState(false)
  const [result, setResult] = useState<ActResult | null>(null)

  async function confirm() {
    setSending(true)
    setResult(null)
    setResult(await confirmUnused(fingerprint))
    setSending(false)
    onDone()
  }

  return (
    <div className="mt-3">
      <p id="cloud-key-unused-text">
        The Sovereign then switches the old key off and deletes it after at least seven days. Until it is deleted you can bring it back here.
      </p>
      <Button size="sm" className="mt-2" aria-describedby="cloud-key-unused-text" onClick={() => void confirm()} loading={sending} data-testid="cloud-key-confirm-unused">
        Nothing else uses the old key: end it for me
      </Button>
      <ActText result={result} testId="cloud-key-unused" />
    </div>
  )
}

function CloudLink({ n }: { n: CloudKeyNoticeData }) {
  const url = n.signInURL || n.accessKeysURL
  // Nothing is to be done at the cloud there.
  if (url === '' || n.keepOldKey || n.earlierKey || n.reason === 'use-unreadable' || n.reason === 'cloud-not-measured') return null
  return (
    <p className="mt-3">
      <a href={url} target="_blank" rel="noopener noreferrer" className={LINK} data-testid="cloud-key-link">
        Open the access key page of {n.provider} (opens in a new tab)
      </a>
    </p>
  )
}

/** What must happen to the old key, where the owner could take the wrong one or act too early. */
function OldKey({ view, n }: { view: CloudKeyView; n: CloudKeyNoticeData }) {
  if (n.mayDeleteOldKey) {
    return (
      <p data-testid="cloud-key-delete-old" className="mt-3 font-semibold text-[var(--color-text-strong)]">
        You can delete the old key now{n.keyIdEnd ? `: its ID ends in ${n.keyIdEnd}` : ''}.
      </p>
    )
  }
  if (n.earlierKey) {
    return (
      <p data-testid="cloud-key-keep-old" className="mt-3">
        Others may still use that key. Do not delete it unless you know that nothing does.
      </p>
    )
  }
  if (view.shared || n.keepOldKey) {
    return (
      <p data-testid="cloud-key-keep-old" className="mt-3">
        Others may still use the old key. Do not delete it.
      </p>
    )
  }
  if (!n.takesKey) return null
  return (
    <p data-testid="cloud-key-keep-old" className="mt-3">
      Keep the old key for now: the Sovereign works with it until this page says that you can delete it.
    </p>
  )
}

export function CloudKeyNotice() {
  const { view, unreadable, refresh } = useCloudKey()
  const n = view?.notice ?? null
  const until = useAsideUntil(n)
  const [checking, setChecking] = useState(false)
  const [checked, setChecked] = useState<ActResult | null>(null)

  async function check() {
    setChecking(true)
    setChecked(null)
    setChecked(await requestCheck())
    setChecking(false)
    refresh()
  }

  const words = view && n ? wordsOf(view, n) : null
  const steps = n ? stepsOf(n) : []

  return (
    <div data-testid="cloud-key" className={view?.state || n || unreadable ? 'mb-4' : undefined}>
      {/* The region stays in the page, so that a screen reader hears a change. */}
      <div role="status" data-testid="cloud-key-status" className="text-sm text-[var(--color-text)]">
        {words ? <span className="sr-only">{words.title}</span> : null}
        {view ? <StateText view={view} /> : null}
        {view?.waiting ? <WaitingText waiting={view.waiting} /> : null}
        {unreadable ? <p>The state of the cloud key cannot be read now. This page tries again when you come back to it.</p> : null}
      </div>
      {view ? <MarkShared view={view} onDone={refresh} /> : null}
      {view?.enter ? (
        <details className="mt-2 text-sm text-[var(--color-text)]" data-testid="cloud-key-enter">
          <summary className="cursor-pointer py-1 font-medium">Enter a new cloud key yourself</summary>
          <div className="mt-2">
            <OwnCloudKeyForm request={view.enter} next="The Sovereign moves to it now." onStored={refresh} />
          </div>
        </details>
      ) : null}
      {view && n && words ? (
        <section aria-labelledby="cloud-key-title" data-testid="cloud-key-notice" data-reason={n.reason} className={`mt-3 ${BOX}`}>
          <h3 id="cloud-key-title" className="text-base font-semibold text-[var(--color-text-strong)]">
            {words.title}
          </h3>
          <p className="mt-1">{words.ask} {words.effect ?? 'Nothing waits for this: the Sovereign works on.'}</p>
          {n.detail ? <p className="mt-2 text-[var(--color-text-dim)]" data-testid="cloud-key-detail">{n.detail}</p> : null}
          <OldKey view={view} n={n} />
          {n.canConfirmUnused ? <ConfirmUnused fingerprint={n.fingerprint} onDone={refresh} /> : null}
          <CloudLink n={n} />
          {steps.length > 0 ? (
            <ol className="mt-3 list-decimal space-y-1 pl-5" data-testid="cloud-key-steps">
              {steps.map((s) => (
                <li key={s}>{s}</li>
              ))}
            </ol>
          ) : null}
          {n.takesKey ? (
            <div className="mt-3">
              <OwnCloudKeyForm request={{ provider: n.provider, fields: n.fields }} next={words.holds ? 'The cutover goes on with it.' : 'The Sovereign moves to it now.'} onStored={refresh} />
            </div>
          ) : null}
          <div className="mt-3 flex flex-wrap items-center gap-2">
            {words.holds ? null : (
              <Button size="sm" variant={n.takesKey || n.canConfirmUnused ? 'secondary' : 'primary'} onClick={() => void check()} loading={checking} data-testid="cloud-key-check">
                Check now
              </Button>
            )}
            <Button size="sm" variant="ghost" onClick={() => (until === null ? putAside(n) : takeBack())} data-testid="cloud-key-aside">
              {until === null ? `Remind me in ${PUT_ASIDE_DAYS} days` : 'Show the reminder again'}
            </Button>
          </div>
          <p role="status" data-testid="cloud-key-aside-until" className="mt-2 text-[var(--color-text-dim)] empty:hidden">
            {until === null ? '' : `The reminder is put aside until ${day(until)}. You can still settle it here.`}
          </p>
          <ActText result={checked} testId="cloud-key-checked" />
          {n.checkedAt ? (
            <p className="mt-2 text-xs text-[var(--color-text-dim)]">Last checked at {timeOf(n.checkedAt)}.</p>
          ) : null}
        </section>
      ) : null}
    </div>
  )
}

/** The notice on the cutover card: what it is about, and the way to the form. */
export function CloudKeyReminder() {
  const { view } = useCloudKey()
  const n = view?.notice ?? null
  const until = useAsideUntil(n)
  if (!view || !n || until !== null) return null
  const words = wordsOf(view, n)
  return (
    <section aria-label="Cloud key" data-testid="cloud-key-reminder" data-reason={n.reason} className={`mt-4 ${BOX}`}>
      <h3 className="text-sm font-semibold text-[var(--color-text-strong)]">{words.title}</h3>
      <p className="mt-1">{words.ask}</p>
      <div className="mt-2 flex flex-wrap items-center gap-4">
        <Link {...SETTINGS} className={LINK} data-testid="cloud-key-open">
          Open Cloud credentials
        </Link>
        <Button size="sm" variant="ghost" onClick={() => putAside(n)} data-testid="cloud-key-reminder-aside">
          Remind me in {PUT_ASIDE_DAYS} days
        </Button>
      </div>
    </section>
  )
}

const NOTIFICATION = 'sovereign-cloud-key'

/** Keeps the notice in the notification list as long as it is open. Draws nothing. */
export function CloudKeyNotifier() {
  const { view } = useCloudKey()
  const router = useRouter()
  const notifications = useOptionalNotifications()
  const notify = notifications?.notify
  const dismiss = notifications?.dismiss
  const n = view?.notice ?? null
  const until = useAsideUntil(n)
  // The effect runs on a change of what is shown, not on every reading of it.
  const shown = view && n && until === null ? JSON.stringify([noticeKey(n), wordsOf(view, n)]) : ''

  useEffect(() => {
    if (!notify || !dismiss) return
    if (shown === '' || !n) {
      dismiss(NOTIFICATION)
      return
    }
    const words = (JSON.parse(shown) as [string, Words])[1]
    notify({
      id: NOTIFICATION,
      level: 'warn',
      title: words.title,
      body: words.ask,
      actions: [
        { label: 'Open Cloud credentials', variant: 'primary', testId: 'cloud-key-notification-open', dismissOnClick: false, onClick: () => void router.navigate(SETTINGS) },
        { label: `Remind me in ${PUT_ASIDE_DAYS} days`, variant: 'ghost', testId: 'cloud-key-notification-aside', onClick: () => putAside(n) },
      ],
    })
    // eslint-disable-next-line react-hooks/exhaustive-deps -- `n` is in `shown` as far as it is used here
  }, [shown, notify, dismiss, router])

  return null
}
