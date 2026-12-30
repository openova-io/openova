/**
 * cloudKey.ts — the state of the Sovereign's cloud key and its notice
 * (ADR-0060), as the console reads it: one query that every surface shares,
 * one memory of "put aside", and the acts of the owner that carry no key.
 *
 * The API judges what the owner may do (`takesKey`, `mayDeleteOldKey`); no
 * surface derives that from the reason.
 */

import { useCallback, useSyncExternalStore } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { UNCHANGED, useLiveQuery, type K8sStreamEvent } from '@/lib/useLiveQuery'
import { API_BASE } from '@/shared/config/urls'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import { SELF_QUERY_KEY, fetchSovereignSelf } from '@/shared/lib/sovereignSelf'

export interface CloudKeyNoticeData {
  reason: string
  provider: string
  /** The fields a new key has at this cloud. */
  fields: readonly string[]
  /** The last characters of the id of the key the notice speaks of. */
  keyIdEnd: string
  since: string
  checkedAt: string
  /** What the cloud or the platform said; no key value. */
  detail: string
  takesKey: boolean
  mayDeleteOldKey: boolean
  /** The owner can say that nothing else uses the old key; the Sovereign then ends it. */
  canConfirmUnused: boolean
  /** Names the old key where the owner can say that; '' everywhere else. */
  fingerprint: string
  /** Something else uses the old key, or whether it does cannot be read. */
  keepOldKey: boolean
  /** The notice speaks of a key that was left before, not of the old key the owner can act on here. */
  earlierKey: boolean
  /** The access key page of the cloud; '' when none is known. */
  accessKeysURL: string
  /** The same place through single sign-on; '' when none is set. */
  signInURL: string
  /** How a key is made at this cloud, from its pack. */
  steps: readonly string[]
}

export interface CloudKeyView {
  /** `first`, `replacing`, `disabled`, `settled`, `notice`, or '' on a Sovereign whose cutover has not come so far. */
  state: string
  /** Something else uses the key in use, or nobody said that nothing does. */
  shared: boolean
  replacedAt: string
  /** Since when the old key is switched off; only while it waits for its end. */
  firstKeyDisabledAt: string
  /** The keys the owner can still mark as used by something else. */
  canMarkShared: readonly string[]
  /** The key the owner can enter though no notice asks for one. */
  enter: { provider: string; fields: readonly string[] } | null
  /** An entered key the Sovereign has not taken yet, and until when it waits at least ('' = it is taken next). */
  waiting: { since: string; until: string } | null
  notice: CloudKeyNoticeData | null
}

const text = (v: unknown): string => (typeof v === 'string' ? v : '')
const texts = (v: unknown): string[] => (Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : [])

/** The address when the owner may be sent there, else ''. */
function httpsAddress(v: unknown): string {
  try {
    const url = new URL(text(v))
    return url.protocol === 'https:' ? url.href : ''
  } catch {
    return ''
  }
}

export function parseCloudKeyView(raw: unknown): CloudKeyView | null {
  if (typeof raw !== 'object' || raw === null) return null
  const view = raw as Record<string, unknown>
  const enter = (typeof view.enter === 'object' ? view.enter : null) as Record<string, unknown> | null
  const waiting = (typeof view.waiting === 'object' ? view.waiting : null) as Record<string, unknown> | null
  const n = (typeof view.notice === 'object' ? view.notice : null) as Record<string, unknown> | null
  return {
    state: text(view.state),
    // Whatever is not exactly false is a shared key.
    shared: view.shared !== false,
    replacedAt: text(view.replacedAt),
    firstKeyDisabledAt: text(view.firstKeyDisabledAt),
    canMarkShared: texts(view.canMarkShared),
    enter: enter && texts(enter.fields).length > 0 ? { provider: text(enter.provider), fields: texts(enter.fields) } : null,
    waiting: waiting ? { since: text(waiting.since), until: text(waiting.until) } : null,
    notice: n && text(n.reason) !== ''
      ? {
          reason: text(n.reason),
          provider: text(n.provider),
          fields: texts(n.fields),
          keyIdEnd: text(n.keyIdEnd),
          since: text(n.since),
          checkedAt: text(n.checkedAt),
          detail: text(n.detail),
          takesKey: n.takesKey === true,
          mayDeleteOldKey: n.mayDeleteOldKey === true,
          canConfirmUnused: n.canConfirmUnused === true,
          fingerprint: text(n.fingerprint),
          keepOldKey: n.keepOldKey === true,
          earlierKey: n.earlierKey === true,
          accessKeysURL: httpsAddress(n.accessKeysURL),
          signInURL: httpsAddress(n.signInURL),
          steps: texts(n.steps),
        }
      : null,
  }
}

/* ── The query ──────────────────────────────────────────────────── */

const QUERY_KEY = ['sovereign', 'cloud-key'] as const
/** Where the state changes: the status of the cutover and the runs that replace the key. */
const STATE_KINDS = ['configmap', 'job'] as const
const NO_KINDS = [] as const
const STATE_NAMESPACE = 'catalyst'
const STATUS_CONFIGMAP = 'self-sovereign-cutover-status'
const REPLACEMENT_RUN = 'cloud-key-replacement-'

/** While something is open an object of STATE_KINDS that holds the state makes the console read it again. */
const isOpen = (v: CloudKeyView | null | undefined): boolean => !!v && (v.notice !== null || ['replacing', 'disabled'].includes(v.state))

function holdsState(ev: K8sStreamEvent): boolean {
  const meta = ev.object.metadata as { name?: string; namespace?: string } | undefined
  if (meta?.namespace !== STATE_NAMESPACE || !meta.name) return false
  return ev.kind === 'configmap' ? meta.name === STATUS_CONFIGMAP : ev.kind === 'job' && meta.name.startsWith(REPLACEMENT_RUN)
}

async function readCloudKey(): Promise<CloudKeyView | null> {
  const resp = await fetch(`${API_BASE}/v1/sovereign/cloud-key`, {
    credentials: 'include',
    headers: { Accept: 'application/json' },
  })
  // Not signed in, no owner, or an API without the route: this reader has no notice.
  if (resp.status === 401 || resp.status === 403 || resp.status === 404) return null
  if (!resp.ok) throw new Error(`cloud key: HTTP ${resp.status}`)
  return parseCloudKeyView(await resp.json())
}

export interface CloudKeyQuery {
  view: CloudKeyView | null
  /** The state could not be read. The last known one stays in `view`. */
  unreadable: boolean
  refresh: () => void
}

/** The state of the cloud key, for the owner of a Sovereign; null for everybody else and on the parent. */
export function useCloudKey(): CloudKeyQuery {
  const sovereign = DETECTED_MODE.mode === 'sovereign'
  const open = isOpen(useQueryClient().getQueryData<CloudKeyView | null>(QUERY_KEY))
  const self = useQuery({ queryKey: SELF_QUERY_KEY, queryFn: fetchSovereignSelf, enabled: sovereign && open, staleTime: Infinity, retry: false })
  // With nothing open it depends on no stream: it is read on a mount and when the page gets the focus.
  const { data, isError, refetch } = useLiveQuery<CloudKeyView | null>({
    queryKey: QUERY_KEY,
    queryFn: readCloudKey,
    sovereignId: self.data?.deploymentId ?? '',
    kinds: open ? STATE_KINDS : NO_KINDS,
    reduce: (_, ev) => (holdsState(ev) ? undefined : UNCHANGED),
    enabled: sovereign,
  })
  const refresh = useCallback(() => void refetch(), [refetch])
  return { view: data ?? null, unreadable: isError, refresh }
}

/* ── Put aside ──────────────────────────────────────────────────── */

export const PUT_ASIDE_DAYS = 7
const ASIDE_KEY = 'openova:cloud-key-notice-aside'

interface Aside {
  notice: string
  until: number
}

/** Another reason, or the same one again later, is another notice. */
export const noticeKey = (n: CloudKeyNoticeData): string => `${n.reason}@${n.since}`

const listeners = new Set<() => void>()
/** Serves where the browser gives no storage; it then lasts as long as the page. */
let memory = ''

function readRaw(): string {
  try {
    return localStorage.getItem(ASIDE_KEY) ?? ''
  } catch {
    return memory
  }
}

function writeRaw(raw: string): void {
  try {
    if (raw === '') localStorage.removeItem(ASIDE_KEY)
    else localStorage.setItem(ASIDE_KEY, raw)
  } catch {
    memory = raw
  }
  listeners.forEach((l) => l())
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener)
  window.addEventListener('storage', listener)
  return () => {
    listeners.delete(listener)
    window.removeEventListener('storage', listener)
  }
}

export function putAside(n: CloudKeyNoticeData): void {
  writeRaw(JSON.stringify({ notice: noticeKey(n), until: Date.now() + PUT_ASIDE_DAYS * 86_400_000 } satisfies Aside))
}

export function takeBack(): void {
  writeRaw('')
}

function asideUntil(raw: string, n: CloudKeyNoticeData | null): number | null {
  if (n === null || raw === '') return null
  try {
    const aside = JSON.parse(raw) as Partial<Aside>
    return aside.notice === noticeKey(n) && typeof aside.until === 'number' && aside.until > Date.now() ? aside.until : null
  } catch {
    return null
  }
}

/** Until when the owner put this notice aside, or null. */
export function useAsideUntil(n: CloudKeyNoticeData | null): number | null {
  return asideUntil(useSyncExternalStore(subscribe, readRaw), n)
}

/* ── The acts that carry no key ─────────────────────────────────── */

const REFUSALS: Record<string, string> = {
  unauthenticated: 'Your session has ended. Sign in again.',
  'owner-only': 'Only the owner of this Sovereign can do this.',
  'too-many-tries': 'Too many tries. Wait a minute and try again.',
  'nothing-to-check': 'Nothing about the cloud key is open any more.',
  'replacement-not-installed': 'This Sovereign has no job that checks the cloud key yet. Update the Sovereign, then try again.',
  'no-such-key': 'The Sovereign does not know this key any more. Nothing was changed.',
  'is-replaced-key': 'This key was replaced already. Nothing was changed.',
  'is-shared-key': 'The old key is marked as used by something else. The Sovereign does not end it.',
  'not-the-old-key': 'The old key is another one by now, so nothing was noted. Load the page again and look at its notice.',
  'not-asked': 'The Sovereign does not ask about the old key any more. Nothing was changed.',
}

export interface ActResult {
  ok: boolean
  text: string
}

async function post(path: string, body: object | null, done: (result: string) => string): Promise<ActResult> {
  try {
    const resp = await fetch(`${API_BASE}/v1/sovereign/cloud-key/${path}`, {
      method: 'POST',
      credentials: 'include',
      headers: { Accept: 'application/json', ...(body ? { 'Content-Type': 'application/json' } : {}) },
      ...(body ? { body: JSON.stringify(body) } : {}),
    })
    const got = (await resp.json().catch(() => null)) as { error?: unknown; result?: unknown } | null
    if (resp.ok) return { ok: true, text: done(text(got?.result)) }
    return { ok: false, text: REFUSALS[text(got?.error)] ?? `The Sovereign did not take this (HTTP ${resp.status}). Try again in a few minutes.` }
  } catch {
    return { ok: false, text: 'The platform did not answer. Check your connection and try again.' }
  }
}

/** Asks the Sovereign to look at the cloud now. */
export const requestCheck = (): Promise<ActResult> =>
  post('check', null, (result) =>
    result === 'running' ? 'A check is running already. Its result appears here.' : 'The Sovereign checks now. The result appears here within a few minutes.',
  )

/** Tells the Sovereign that something else uses this key too. There is no way back. */
export const markShared = (key: 'current' | 'old'): Promise<ActResult> =>
  post('shared', { key }, (result) => {
    if (key === 'current') return 'Noted: something else uses this key. The Sovereign does not end it.'
    return `Noted: something uses the old key. The Sovereign does not end it, and switches it on again if it is off${result === 'marked-not-started' ? ', at its next pass' : ''}.`
  })

/** Tells the Sovereign that nothing else uses the old key the page showed, which the cloud does not tell. */
export const confirmUnused = (fingerprint: string): Promise<ActResult> =>
  post('unused', { key: 'old', fingerprint }, (result) =>
    `Noted. The Sovereign switches the old key off${result === 'marked-not-started' ? ' at its next pass,' : ''} once its own checks are met, and deletes it after at least seven days. Until then you can bring it back here.`,
  )
