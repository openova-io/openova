/**
 * ParentAccessPanel: "The parent's access", what this installation reports
 * about it, region by region, with the hour of the reading. Every state is a
 * word, never a colour alone. A report that has grown old is not known: its
 * facts are no longer shown.
 */

import { useEffect, useId, useState } from 'react'

import type { AccessFact, AccessState, RegionAccess, RequestsFact } from '@/shared/types/parentAccess'
import type { ReceivedParentAccess } from './useParentAccess'

/** The API renews a reading of over a minute when it is asked; one of over five is not gone by. */
const OLD_AFTER_MS = 5 * 60_000

const WORD: Record<RequestsFact['state'], string> = { in: 'In', out: 'Out', 'not-read': 'Not known', 'no-api': 'No API here' }
const TONE: Record<AccessState, string> = {
  in: 'border-amber-500/40 text-amber-300',
  out: 'border-green-500/40 text-green-300',
  'not-read': 'border-[var(--color-border)] text-[var(--color-text)]',
}
const HEAD: Record<AccessState, string> = {
  in: 'The parent can still get into this Sovereign.',
  out: 'The parent is out of every region of this Sovereign.',
  'not-read': 'It is not known whether the parent can still get in.',
}

const when = (iso?: string): string => {
  const t = iso === undefined ? NaN : Date.parse(iso)
  return Number.isNaN(t) ? 'an unknown time' : new Date(t).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })
}

function sentence(fact: AccessFact | RequestsFact, out: string, inside: string): string {
  if (fact.state === 'out') return out
  if (fact.state === 'no-api') return fact.why ?? "another region's API answers for this region"
  return fact.why ?? (fact.state === 'in' ? inside : 'it was not read')
}

const refused = (n: number): string => (n > 0 ? ` (${n} refused or not served)` : '')

/** What stands behind "out" for the calls: the present log, or the proof on record and the time after it. */
function silence(q: RequestsFact): string {
  if (!q.proof) return `no call was let in since ${when(q.since)}${refused(q.count)}; the log read runs from ${when(q.coveredFrom)} to ${when(q.coveredTo)}`
  const then = q.sinceThen?.state === 'out' ? 'none was let in' : `not known, ${q.sinceThen?.why ?? 'the report does not say'}`
  return `no call was let in from ${when(q.since)}, proven until ${when(q.proof.until)}${refused(q.proof.count)}; since then: ${then}`
}

/** A call on record that was not let in and that the present log and the proof no longer show. */
function recorded(q: RequestsFact): string {
  if (!q.called || q.state === 'in' || q.count > 0) return ''
  return `; the cutover's record keeps ${q.called.count} call(s) of the parent that were refused or not served, the last on ${when(q.called.last)}`
}

function Row({ name, fact, children }: { name: string; fact: AccessFact | RequestsFact; children: string }) {
  return (
    <div className="flex flex-wrap gap-x-2">
      <dt className="font-medium text-[var(--color-text-strong)]">{name}</dt>
      <dd>
        <strong>{WORD[fact.state]}:</strong> {children}
      </dd>
    </div>
  )
}

function RegionFacts({ facts }: { facts: RegionAccess }) {
  const { account, handoverAccount, addresses, pullSecrets, requests, rows } = facts
  const asSet = `as set on ${when(addresses?.setAt)}, no address of the parent is let in; the cloud's firewall itself is not measured here`
  const pull = pullSecrets.secret === undefined ? "no login of the parent's registry is kept" : `the pull Secret ${pullSecrets.secret} keeps no login of the parent's registry; other Secrets are not looked at`
  return (
    <li className="mt-3" data-testid={`parent-access-region-${facts.region}`}>
      <h4 className="font-semibold text-[var(--color-text-strong)]">Region {facts.region}</h4>
      <dl className="mt-1 space-y-1">
        <Row name="Sign-in account" fact={account}>{sentence(account, 'the account that the parent used is gone', 'the account is still there')}</Row>
        {handoverAccount ? (
          <Row name="Hand-over account" fact={handoverAccount}>
            {sentence(handoverAccount, 'the first login that this region gave out is gone', 'the first login that this region gave out is still good')}
          </Row>
        ) : null}
        {addresses ? (
          <Row name="Network settings" fact={addresses}>{sentence(addresses, asSet, 'the settings still let an address of the parent in')}</Row>
        ) : null}
        <Row name="Registry login" fact={pullSecrets}>
          {sentence(pullSecrets, pull, "a login of the parent's registry is still kept") +
            (pullSecrets.names.length > 0 ? ` (${pullSecrets.names.join(', ')})` : '')}
        </Row>
        <Row name="Calls of the parent" fact={requests}>{sentence(requests, silence(requests), 'the parent called and was let in') + recorded(requests)}</Row>
      </dl>
      {rows.state === 'current' ? null : (
        <p className="mt-1" data-testid={`parent-access-rows-${facts.region}`}>
          The lists of this console may show old rows for this region: {rows.why ?? 'their age is not known'}.
        </p>
      )}
    </li>
  )
}

export function ParentAccessPanel({ access, onReadAgain }: { access?: ReceivedParentAccess; onReadAgain: () => void }) {
  const heading = useId()
  const report = access?.report
  // The hour of the reading on this machine's clock, which may differ from the Sovereign's.
  const readAt = access && report?.readAt !== undefined ? access.receivedAt - report.ageSeconds * 1000 : undefined
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (readAt === undefined) return
    const look = () => setNow(Date.now())
    // One timer, for the moment the reading becomes too old. A sleeping machine stops it.
    const timer = setTimeout(look, Math.max(0, readAt + OLD_AFTER_MS - Date.now()) + 1_000)
    document.addEventListener('visibilitychange', look)
    return () => {
      clearTimeout(timer)
      document.removeEventListener('visibilitychange', look)
    }
  }, [readAt])
  if (!access || (!report && !access.failed)) return null
  const old = readAt !== undefined && now - readAt > OLD_AFTER_MS
  const state = !report || old ? 'not-read' : report.state
  const time = readAt === undefined ? '' : when(new Date(readAt).toISOString())
  return (
    <section
      aria-labelledby={heading}
      data-testid="parent-access"
      data-state={state}
      className="mt-5 rounded-lg border border-[var(--color-border)] bg-[var(--color-bg)] p-4 text-xs text-[var(--color-text)]"
    >
      <h3 id={heading} className="text-sm font-semibold text-[var(--color-text-strong)]">
        The parent&apos;s access
      </h3>
      <div role="status">
        <p className="mt-2">
          <span data-testid="parent-access-state" className={`mr-2 inline-block rounded-full border px-2 py-0.5 font-semibold ${TONE[state]}`}>
            {WORD[state]}
          </span>
          {HEAD[state]}
        </p>
        <p className="mt-1" data-testid="parent-access-age">
          {readAt === undefined
            ? report ? 'The first reading has not ended yet.' : 'There is no reading yet.'
            : old
              ? `The last reading is of ${time}, which is too old to go by.`
              : `Read on ${time} by this Sovereign itself.`}
          {access.failed ? ' The last try to read it got no answer.' : ''}
        </p>
      </div>
      <button
        type="button"
        data-testid="parent-access-read-again"
        onClick={onReadAgain}
        className="mt-2 min-h-6 rounded border border-[var(--color-border)] px-2 py-1 font-medium text-[var(--color-text-strong)]"
      >
        Read again
      </button>
      {!report || old ? null : (
        <>
          {report.readAt !== undefined && report.notRead.length > 0 ? (
            <p className="mt-1" data-testid="parent-access-missing">Not read: {report.notRead.join('; ')}.</p>
          ) : null}
          <ul>
            {report.regions.map((r, i) => (
              <RegionFacts key={`${i}-${r.region}`} facts={r} />
            ))}
          </ul>
        </>
      )}
    </section>
  )
}
