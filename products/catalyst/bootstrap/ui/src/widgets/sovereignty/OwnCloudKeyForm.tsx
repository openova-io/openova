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
  'status-unavailable': 'The state of the cutover cannot be read now. Nothing was stored. Try again in a few minutes.',
  'not-requested': 'The cutover does not ask for a key now. Nothing was stored.',
  'key-in-use': 'The cutover is working with the stored key right now. Nothing was stored. Try again when this step has ended.',
  'invalid-body': 'The key is not complete or holds a character that no key has. Check every field.',
  'bootstrap-key': 'This is, in whole or in part, the key the Sovereign was created with. Create a new key at the cloud and enter every part of that one.',
  'cannot-compare': 'The key cannot be compared with the bootstrap key now. Nothing was stored. Try again in a few minutes.',
}

async function putOwnCloudKey(credentials: Record<string, string>): Promise<string | null> {
  try {
    const resp = await fetch(`${API_BASE}/v1/sovereign/cutover/own-cloud-key`, {
      method: 'PUT',
      headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
      body: JSON.stringify({ credentials }),
    })
    if (resp.ok) return null
    const body = (await resp.json().catch(() => null)) as { error?: unknown } | null
    const code = typeof body?.error === 'string' ? body.error : ''
    return REFUSALS[code] ?? `The key was not stored (HTTP ${resp.status}).`
  } catch {
    return 'The platform did not answer. Check your connection and try again.'
  }
}

export interface OwnCloudKeyFormProps {
  request: CutoverOwnerKeyRequest
  /** A key is stored already and this one takes its place. */
  replacing?: boolean
  onStored?: () => void
}

export function OwnCloudKeyForm({ request, replacing, onStored }: OwnCloudKeyFormProps) {
  const id = useId()
  const formRef = useRef<HTMLFormElement>(null)
  const errorRef = useRef<HTMLParagraphElement>(null)
  const [missing, setMissing] = useState<readonly string[]>([])
  const [error, setError] = useState<string | null>(null)
  const [stored, setStored] = useState(false)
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
    setStored(false)
    if (empty.length > 0) {
      input(empty[0]!)?.focus()
      return
    }
    setSending(true)
    const refusal = await putOwnCloudKey(credentials)
    // The secret never outlives its one use, whatever the answer was.
    for (const f of request.fields) {
      const el = input(f)
      if (el && (refusal === null || !PLAIN_FIELDS.has(f))) el.value = ''
    }
    setSending(false)
    if (refusal === null) {
      setStored(true)
      onStored?.()
      return
    }
    setError(refusal)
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
        All fields are required. The key goes to the secret store of this Sovereign and is not shown again. It must not
        be the key the Sovereign was created with.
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
              <p id={`${id}-${f}-error`} className="mt-1 text-red-300">
                Enter the {FIELD_LABELS[f] ?? f}.
              </p>
            ) : null}
          </div>
        )
      })}
      {error ? (
        <p ref={errorRef} role="alert" tabIndex={-1} data-testid="own-cloud-key-error" className="mt-3 text-red-300">
          {error}
        </p>
      ) : null}
      <p role="status" data-testid="own-cloud-key-stored" className="mt-3 empty:hidden">
        {stored ? 'The key is stored. The cutover goes on with it.' : ''}
      </p>
      <Button type="submit" size="sm" className="mt-3" loading={sending} data-testid="own-cloud-key-submit">
        Store the key
      </Button>
    </form>
  )
}
