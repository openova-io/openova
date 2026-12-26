/**
 * ModelAccessSection — the key with which the platform's models are called, rendered inside the SettingsPage
 * `<SectionCard id="model-access">` anchor. Not a tab, no sub-page, no menu entry.
 *
 * A sovereign-admin stores an API key of the model provider, once: PUT /api/v1/sovereign/simulation-credential
 * writes it to the secret store, and nothing reads it back. Axon finds it within half a minute, tries it with
 * each model, and GET of the same route says how that went. The key lives in the form's input alone: no React
 * state, no storage, no log. After a key is stored the section looks once more by itself; "Look again" does
 * the rest, so nothing here asks in a loop.
 */

import { useCallback, useEffect, useId, useRef, useState, type FormEvent } from 'react'
import { API_BASE } from '@/shared/config/urls'

const ROUTE = `${API_BASE}/v1/sovereign/simulation-credential`
/** Axon looks for a new key every 30 seconds; the try takes a moment more. */
const LOOK_AFTER_MS = 40_000

interface ModelAccess {
  stored: { version: number; updatedAt?: string }
  /** What Axon reports; only a sign-in has a known end. */
  axon: { state: string; expiresAt?: string; lastRefreshAt?: string }
}

type Load =
  | { status: 'loading' }
  | { status: 'failed'; code: string }
  | { status: 'loaded'; access: ModelAccess }

const REASONS: Record<string, string> = {
  unauthenticated: 'Your session has ended. Sign in again.',
  forbidden: 'Only an administrator of this Sovereign can see and set the key.',
  'axon-unavailable': 'The model service does not answer now, so it is not known whether the stored key works. A key can still be stored.',
  'openbao-unavailable': 'The secret store does not answer now. Try again in a few minutes.',
  'openbao-not-configured': 'This installation has no secret store for the key.',
  'version-moved': 'Somebody stored another key at the same moment. Paste yours again.',
  'not-a-credential-document': 'The platform did not take this key. Copy it again, whole.',
}

const reason = (code: string) => REASONS[code] ?? `The platform did not answer as expected (${code}).`

/** The JSON of the answer, or the code of its refusal. */
async function call(init?: RequestInit): Promise<{ body: unknown } | { code: string }> {
  try {
    const resp = await fetch(ROUTE, { ...init, headers: { Accept: 'application/json', 'Content-Type': 'application/json' } })
    const body = (await resp.json().catch(() => null)) as { error?: unknown } | null
    if (resp.ok) return { body }
    return { code: typeof body?.error === 'string' ? body.error : resp.status === 401 ? 'unauthenticated' : `HTTP ${resp.status}` }
  } catch {
    return { code: 'no connection' }
  }
}

async function readAccess(): Promise<Load> {
  const answer = await call()
  if ('code' in answer) return { status: 'failed', code: answer.code }
  const access = answer.body as ModelAccess | null
  return access?.axon && access.stored ? { status: 'loaded', access } : { status: 'failed', code: 'an answer without a state' }
}

/** What the state means for the person who reads it. */
function told({ stored, axon }: ModelAccess, justStored: boolean): { tone: 'good' | 'bad' | 'open'; text: string } {
  // the last try is about the stored key only when it is younger than the key
  const tried = Date.parse(axon.lastRefreshAt || '') >= Date.parse(stored.updatedAt || '')
  if (axon.expiresAt) {
    return axon.state === 'valid'
      ? { tone: 'open', text: 'A sign-in is in use. A key that is stored here takes its place when the sign-in ends.' }
      : { tone: 'bad', text: 'The stored sign-in no longer works. Store a key to replace it.' }
  }
  if (tried && axon.state === 'valid') {
    return { tone: 'good', text: `Connected. Every model answered on ${new Date(axon.lastRefreshAt!).toLocaleString()}.` }
  }
  if (tried && axon.state === 'rejected') {
    return {
      tone: 'bad',
      text: 'The provider refused the stored key, so no model answers. Check that it was copied whole and that its account has credit, then store it again.',
    }
  }
  if (axon.state === 'absent' && !justStored) return { tone: 'open', text: 'Not connected: no key is stored.' }
  return { tone: 'open', text: 'A key is stored and is being tried with each model. This takes about half a minute.' }
}

/** What is wrong with a pasted text, before it is sent; '' when it can be a key. */
function wrongKey(key: string): string {
  if (key === '') return 'Paste the key.'
  if (key.startsWith('sk-ant-admin')) return 'This is an admin key, which cannot ask a model. Create a key under API keys.'
  if (!/^sk-ant-(?!oat|ort)[\x21-\x7e]+$/.test(key)) return 'This is not an API key of the Claude Console: it begins with sk-ant-api and has no spaces.'
  return ''
}

const TONES = { good: 'text-[var(--color-success)]', bad: 'text-[var(--color-error)]', open: 'text-[var(--color-text)]' }

export function ModelAccessSection() {
  const id = useId()
  const inputRef = useRef<HTMLInputElement>(null)
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined)
  const [load, setLoad] = useState<Load>({ status: 'loading' })
  const [justStored, setJustStored] = useState(false)
  const [error, setError] = useState('')
  const [sending, setSending] = useState(false)

  const look = useCallback(() => {
    let cancelled = false
    void readAccess().then((next) => {
      if (!cancelled) setLoad(next)
    })
    return () => {
      cancelled = true
    }
  }, [])

  useEffect(() => {
    const cancel = look()
    return () => {
      cancel()
      clearTimeout(timer.current)
    }
  }, [look])

  async function submit(e: FormEvent) {
    e.preventDefault()
    const input = inputRef.current
    if (sending || !input) return
    const key = input.value.trim()
    const wrong = wrongKey(key)
    setError(wrong)
    if (wrong) return input.focus()
    setSending(true)
    const answer = await call({ method: 'PUT', body: JSON.stringify({ apiKey: { key } }) })
    // the key never outlives its one use, whatever the answer was
    input.value = ''
    setSending(false)
    if ('code' in answer) return setError(reason(answer.code))
    setJustStored(true)
    look()
    clearTimeout(timer.current)
    timer.current = setTimeout(look, LOOK_AFTER_MS)
  }

  if (load.status === 'loading') {
    return (
      <p className="text-xs text-[var(--color-text-dim)]" data-testid="settings-model-access-loading">
        Reading the state of the key…
      </p>
    )
  }
  const now = load.status === 'loaded' ? told(load.access, justStored) : { tone: 'bad' as const, text: reason(load.code) }
  const canStore = load.status === 'loaded' || load.code === 'axon-unavailable'

  return (
    <div data-testid="settings-model-access-section">
      <div className="flex flex-wrap items-center gap-3">
        <p role="status" className={`text-sm ${TONES[now.tone]}`} data-testid="settings-model-access-state">
          {now.text}
        </p>
        <button
          type="button"
          onClick={() => look()}
          className="rounded-md border border-[var(--color-border)] px-3 py-1 text-xs text-[var(--color-text)]"
          data-testid="settings-model-access-look"
        >
          Look again
        </button>
      </div>
      {canStore ? (
        <form onSubmit={(e) => void submit(e)} noValidate autoComplete="off" className="mt-4" data-testid="settings-model-access-form">
          <p id={`${id}-hint`} className="text-xs text-[var(--color-text-dim)]">
            Create an API key under{' '}
            <a className="underline" href="https://platform.claude.com/settings/keys" target="_blank" rel="noreferrer">
              API keys in the Claude Console
            </a>
            ; its account needs credit. The key goes to the secret store of this Sovereign and is not shown again.
          </p>
          <label htmlFor={`${id}-key`} className="mt-3 block text-xs font-medium text-[var(--color-text)]">
            API key
          </label>
          <input
            ref={inputRef}
            id={`${id}-key`}
            type="password"
            autoComplete="off"
            autoCapitalize="none"
            autoCorrect="off"
            spellCheck={false}
            required
            onInput={() => setError('')}
            aria-invalid={error !== ''}
            aria-describedby={error ? `${id}-error` : `${id}-hint`}
            data-testid="settings-model-access-key"
            className="mt-1 h-9 w-full max-w-xl rounded-md border border-[var(--color-border)] bg-[var(--color-bg)] px-2 font-mono text-sm text-[var(--color-text-strong)]"
          />
          {error ? (
            <p id={`${id}-error`} role="alert" className="mt-1 text-xs text-[var(--color-error)]" data-testid="settings-model-access-error">
              {error}
            </p>
          ) : null}
          <button
            type="submit"
            disabled={sending}
            className="mt-3 block rounded-md bg-[var(--color-accent)] px-4 py-2 text-sm font-semibold text-white disabled:cursor-not-allowed disabled:opacity-50"
            data-testid="settings-model-access-store"
          >
            {sending ? 'Storing…' : 'Store the key'}
          </button>
        </form>
      ) : null}
    </div>
  )
}
