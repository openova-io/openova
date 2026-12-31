/**
 * OwnCloudKeyForm — the owner's own cloud key, once, from this form to the
 * API. The API writes it to the secret store and answers only "stored" or
 * the reason of a refusal; nothing on this page can read it back. The values
 * live in the form's inputs alone: no React state, no storage, no log.
 */

import { useId, useLayoutEffect, useRef, useState, type FormEvent } from 'react'
import { Button } from '@/shared/ui/button'
import { API_BASE } from '@/shared/config/urls'
import type { CutoverOwnerKeyRequest } from '@/shared/types/cutover'
import { sharedField, type SharedAnswer } from '@/shared/types/sharedAnswer'
import { SharedKeyQuestion } from './SharedKeyQuestion'

const FIELD_LABELS: Record<string, string> = {
  access_key: 'Access key ID',
  access_key_id: 'Access key ID',
  secret_key: 'Secret access key',
  secret_access_key: 'Secret access key',
  project_id: 'Project ID',
}

/** The fields that are no secret. Every other field is masked, also one this list does not know. */
const PLAIN_FIELDS: ReadonlySet<string> = new Set(['access_key', 'access_key_id', 'project_id'])

/** What the owner can do about each refusal of the route. */
const REFUSALS: Record<string, string> = {
  unauthenticated: 'Your session has ended. Sign in again.',
  'owner-only': 'Only the owner of this Sovereign can store its cloud key.',
  'too-many-tries': 'Too many tries. Wait a minute and try again.',
  'store-unavailable': 'The secret store does not answer. Nothing was stored. Try again in a few minutes.',
  'store-failed': 'The secret store did not take the key. Try again in a few minutes.',
  'status-unavailable': 'The state of the Sovereign cannot be read now. Nothing was stored. Try again in a few minutes.',
  'not-requested': 'The Sovereign does not take a key now. Nothing was stored.',
  'key-in-use': 'The cutover is working with a stored key right now. Nothing was stored. Try again when this step has ended.',
  'invalid-body': 'The key is not complete or holds a character that no key has. Check every field.',
  'bootstrap-key': 'This is, in whole or in part, a key the Sovereign has already. Create a new key at the cloud and enter every part of that one.',
  'cannot-compare': 'The key cannot be compared with the keys the Sovereign has. Nothing was stored. Try again in a few minutes.',
  'is-current-key': 'This is the key the Sovereign works with now. It was not stored again. Create a new key at the cloud and enter that one.',
  'is-old-key': 'This is the key that is being replaced. It was not stored again. Create a new key at the cloud and enter that one.',
  'is-replaced-key': 'This key was replaced already, and a replaced key does not come back. Nothing was stored. Create a new key at the cloud and enter that one.',
  'cloud-unavailable': 'The cloud of this Sovereign cannot be read now. Nothing was stored. Try again in a few minutes.',
  'replacement-not-installed': 'This Sovereign has no job that replaces the cloud key yet. Nothing was stored. Update the Sovereign, then try again.',
  'replacement-unavailable': 'The job that replaces the cloud key does not answer. Nothing was stored. Try again in a few minutes.',
}

/** What the page says after each result that is not simply "stored". */
const RESULTS: Record<string, string> = {
  waiting: 'The key is stored. It waits until the old key is deleted; the Sovereign then moves to it by itself.',
  'stored-not-started': 'The key is stored, but the work with it has not started. Press “Check now”.',
}

const STAYS_SHARED = 'This key was named before as one that something else uses, so it stays protected and the Sovereign never ends it.'

interface Outcome {
  stored: boolean
  /** Why nothing was stored, or what the API said of the stored key. */
  text: string
  /** The owner said "No", and the key was named as shared before. */
  staysShared?: boolean
}

async function putOwnCloudKey(credentials: Record<string, string>, shared: SharedAnswer): Promise<Outcome> {
  try {
    const resp = await fetch(`${API_BASE}/v1/sovereign/cloud-key`, {
      method: 'PUT',
      credentials: 'include',
      headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
      body: JSON.stringify({ credentials, cloudCredentialShared: sharedField(shared) }),
    })
    const body = (await resp.json().catch(() => null)) as { error?: unknown; result?: unknown; staysShared?: unknown } | null
    if (resp.ok) return { stored: true, text: typeof body?.result === 'string' ? body.result : '', staysShared: body?.staysShared === true }
    const code = typeof body?.error === 'string' ? body.error : ''
    return { stored: false, text: REFUSALS[code] ?? `The key was not stored (HTTP ${resp.status}).` }
  } catch {
    return { stored: false, text: 'The platform did not answer. Check your connection and try again.' }
  }
}

export interface OwnCloudKeyFormProps {
  request: CutoverOwnerKeyRequest
  /** What happens with the stored key, one sentence. */
  next: string
  /** A key is stored already and this one takes its place. */
  replacing?: boolean
  onStored?: () => void
}

export function OwnCloudKeyForm({ request, next, replacing, onStored }: OwnCloudKeyFormProps) {
  const id = useId()
  const formRef = useRef<HTMLFormElement>(null)
  const errorRef = useRef<HTMLParagraphElement>(null)
  const [missing, setMissing] = useState<readonly string[]>([])
  const [error, setError] = useState<string | null>(null)
  const [stored, setStored] = useState('')
  const [shared, setShared] = useState<SharedAnswer | null>(null)
  const [unanswered, setUnanswered] = useState(false)
  const questionRef = useRef<HTMLInputElement>(null)
  const [sending, setSending] = useState(false)

  // The focus moves in the commit that draws the refusal. A timer could run
  // before React drew the text, and the focus was then lost for good. Each try
  // clears the refusal first, so the same one said twice moves the focus twice.
  useLayoutEffect(() => {
    if (error !== null) errorRef.current?.focus()
  }, [error])

  const input = (field: string) => formRef.current?.elements.namedItem(field) as HTMLInputElement | null

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (sending) return
    const credentials: Record<string, string> = {}
    for (const f of request.fields) credentials[f] = input(f)?.value.trim() ?? ''
    const empty = request.fields.filter((f) => credentials[f] === '')
    setMissing(empty)
    setError(null)
    setStored('')
    setUnanswered(shared === null)
    if (empty.length > 0) {
      input(empty[0]!)?.focus()
      return
    }
    if (shared === null) {
      questionRef.current?.focus()
      return
    }
    setSending(true)
    const outcome = await putOwnCloudKey(credentials, shared)
    // The secret never outlives its one use, whatever the answer was.
    for (const f of request.fields) {
      const el = input(f)
      if (el && (outcome.stored || !PLAIN_FIELDS.has(f))) el.value = ''
    }
    setSending(false)
    if (outcome.stored) {
      const said = RESULTS[outcome.text] ?? `The key is stored. ${next}`
      setStored(outcome.staysShared ? `${said} ${STAYS_SHARED}` : said)
      setShared(null) // the answer was about this key only
      onStored?.()
      return
    }
    setError(outcome.text)
  }

  return (
    <form
      ref={formRef}
      onSubmit={(e) => void submit(e)}
      noValidate
      autoComplete="off"
      aria-labelledby={`${id}-title`}
      data-testid="own-cloud-key-form"
      className="mb-3 rounded-md border border-[var(--color-border)] bg-[var(--color-bg)] p-3 text-xs text-[var(--color-text)]"
    >
      <h4 id={`${id}-title`} className="text-sm font-semibold text-[var(--color-text-strong)]">
        {replacing ? `Replace the own key at ${request.provider}` : `Your own key at ${request.provider}`}
      </h4>
      <p id={`${id}-hint`} className="mt-1">
        All fields are required. The key goes to the secret store of this Sovereign and is not shown again. It must
        not be a key the Sovereign has or had.
      </p>
      {request.fields.map((f) => {
        const bad = missing.includes(f)
        return (
          <div key={f} className="mt-3">
            <label htmlFor={`${id}-${f}`} className="block font-medium">
              {FIELD_LABELS[f] ?? f}
            </label>
            <input
              id={`${id}-${f}`}
              name={f}
              type={PLAIN_FIELDS.has(f) ? 'text' : 'password'}
              autoComplete="off"
              autoCapitalize="none"
              autoCorrect="off"
              spellCheck={false}
              required
              aria-invalid={bad}
              aria-describedby={bad ? `${id}-${f}-error` : `${id}-hint`}
              className="mt-1 h-9 w-full rounded-md border border-[var(--color-text-dim)] bg-[var(--color-bg-2)] px-2 font-mono text-sm text-[var(--color-text-strong)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--color-text-strong)]"
            />
            {bad ? (
              <p id={`${id}-${f}-error`} className="mt-1 text-[var(--color-danger)]">
                Enter the {FIELD_LABELS[f] ?? f}.
              </p>
            ) : null}
          </div>
        )
      })}
      <SharedKeyQuestion
        className="mt-3"
        value={shared}
        onChange={(answer) => {
          setShared(answer)
          setUnanswered(false)
        }}
        missing={unanswered}
        firstRef={questionRef}
        hint="With “No” the Sovereign may later replace this key by itself and end it. With “Yes” or “I do not know” it never ends this key."
      />
      {error ? (
        <p ref={errorRef} role="alert" tabIndex={-1} data-testid="own-cloud-key-error" className="mt-3 text-[var(--color-danger)]">
          {error}
        </p>
      ) : null}
      <p role="status" data-testid="own-cloud-key-stored" className="mt-3 empty:hidden">
        {stored}
      </p>
      <Button type="submit" size="sm" className="mt-3" loading={sending} data-testid="own-cloud-key-submit">
        Store the key
      </Button>
    </form>
  )
}
