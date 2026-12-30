/**
 * ParentAccessPanel: "The parent's access", what this installation reports
 * about it, region by region, with the age of the reading. Every state is a
 * word, never a colour alone. A report that has grown old is not known: its
 * facts are no longer shown.
 */

import { useEffect, useId, useState } from 'react'

import type { AccessFact, AccessState, RegionAccess } from '@/shared/types/parentAccess'
import type { ReceivedParentAccess } from './useParentAccess'

/** The API renews a reading each minute; five of them missing is no reading. */
const OLD_AFTER_SECONDS = 5 * 60

const WORD: Record<AccessState, string> = { in: 'In', out: 'Out', 'not-read': 'Not known' }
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

const ageOf = (seconds: number): string => {
  const minutes = Math.floor(seconds / 60)
  if (minutes < 1) return 'less than a minute ago'
  return minutes === 1 ? '1 minute ago' : `${minutes} minutes ago`
}

function sentence(fact: AccessFact, out: string, inside: string): string {
  if (fact.state === 'out') return out
  return fact.why ?? (fact.state === 'in' ? inside : 'it was not read')
}

function Row({ name, fact, children }: { name: string; fact: AccessFact; children: string }) {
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
  const { account, addresses, pullSecrets, requests, rows } = facts
  const calls = `no call since ${when(requests.since)}; the log read runs from ${when(requests.coveredFrom)} to ${when(requests.coveredTo)}`
  return (
    <li className="mt-3" data-testid={`parent-access-region-${facts.region}`}>
      <h4 className="font-semibold text-[var(--color-text-strong)]">Region {facts.region}</h4>
      <dl className="mt-1 space-y-1">
        <Row name="Sign-in account" fact={account}>{sentence(account, 'the account that the parent used is gone', 'the account is still there')}</Row>
        {addresses ? (
          <Row name="Network" fact={addresses}>{sentence(addresses, 'no address of the parent is let in', 'an address of the parent is still let in')}</Row>
        ) : null}
        <Row name="Registry login" fact={pullSecrets}>
          {sentence(pullSecrets, "no login of the parent's registry is kept", "a login of the parent's registry is still kept") +
            (pullSecrets.names.length > 0 ? ` (${pullSecrets.names.join(', ')})` : '')}
        </Row>
        <Row name="Calls of the parent" fact={requests}>{sentence(requests, calls, 'the parent still calls')}</Row>
      </dl>
      {rows.state === 'current' ? null : (
        <p className="mt-1" data-testid={`parent-access-rows-${facts.region}`}>
          The lists of this console may show old rows for this region: {rows.why ?? 'their age is not known'}.
        </p>
      )}
    </li>
  )
}

export function ParentAccessPanel({ access }: { access?: ReceivedParentAccess }) {
  const heading = useId()
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const look = () => setNow(Date.now())
    const timer = setInterval(look, 15_000)
    // A sleeping machine stops its timers.
    document.addEventListener('visibilitychange', look)
    return () => {
      clearInterval(timer)
      document.removeEventListener('visibilitychange', look)
    }
  }, [])
  if (!access) return null
  const { report, receivedAt } = access
  const age = report.ageSeconds + Math.max(0, now - receivedAt) / 1000
  const old = report.readAt !== undefined && age > OLD_AFTER_SECONDS
  const state = old ? 'not-read' : report.state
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
      {/* Only the sentence is announced, not the age that counts on. */}
      <p role="status" className="mt-2">
        <span data-testid="parent-access-state" className={`mr-2 inline-block rounded-full border px-2 py-0.5 font-semibold ${TONE[state]}`}>
          {WORD[state]}
        </span>
        {HEAD[state]}
      </p>
      <p className="mt-1" data-testid="parent-access-age">
        {report.readAt === undefined
          ? 'The first reading has not ended yet.'
          : old
            ? `The last reading was ${ageOf(age)}, which is too old to go by.`
            : `Read ${ageOf(age)} by this Sovereign itself.`}
      </p>
      {old ? null : (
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
