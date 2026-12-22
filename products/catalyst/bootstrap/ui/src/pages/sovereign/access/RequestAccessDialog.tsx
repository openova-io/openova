/**
 * RequestAccessDialog.tsx — asks for time-bound access to a target through
 * POST /access/grants. The window is chosen from fixed lengths no longer than
 * the target's longest window; the reason is 10 to 500 characters, and a
 * target that offers accounts needs one of them named, as the route requires.
 */

import { useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { durationMs, requestGrant, sentenceOf, type AccessTargetRow, type GrantRequest } from './access.api'

const WINDOWS: { label: string; ms: number }[] = [
  { label: '15 minutes', ms: 15 * 60_000 },
  { label: '30 minutes', ms: 30 * 60_000 },
  { label: '1 hour', ms: 3_600_000 },
  { label: '2 hours', ms: 2 * 3_600_000 },
  { label: '4 hours', ms: 4 * 3_600_000 },
  { label: '8 hours', ms: 8 * 3_600_000 },
  { label: '12 hours', ms: 12 * 3_600_000 },
]

/** A length under 15 minutes in words: "10 minutes", "7 minutes 30 seconds". */
function shortLabel(ms: number): string {
  const m = Math.floor(ms / 60_000)
  const s = Math.floor((ms % 60_000) / 1000)
  return [m > 0 ? `${m} minute${m === 1 ? '' : 's'}` : '', s > 0 ? `${s} second${s === 1 ? '' : 's'}` : ''].filter(Boolean).join(' ')
}

/**
 * The windows a target allows: every fixed length up to its longest window
 * (1h when it states none); a longest window under 15 minutes is offered as
 * it is.
 */
function windowsOf(t?: AccessTargetRow): { label: string; ms: number }[] {
  const max = durationMs(t?.maxDuration || '1h') || 3_600_000
  const fit = WINDOWS.filter((w) => w.ms <= max)
  return fit.length > 0 ? fit : [{ label: shortLabel(max), ms: max }]
}

/** The window offered first: 1 hour when the target allows it, else the longest that fits. */
function defaultWindow(t?: AccessTargetRow): number {
  const fit = windowsOf(t)
  const hour = fit.find((w) => w.ms === 3_600_000)
  return (hour ?? fit[fit.length - 1]).ms
}

/** A time as RFC 3339 without milliseconds. */
function stamp(t: number): string {
  return new Date(t).toISOString().replace(/\.\d{3}Z$/, 'Z')
}

/**
 * The window that starts now: notBefore and notAfter from the same clock, so
 * the route measures exactly the chosen length whatever the browser's clock
 * says (it accepts a notBefore up to 5 minutes in the past).
 */
function windowFrom(ms: number, now: number = Date.now()): { notBefore: string; notAfter: string } {
  const start = Math.floor(now / 1000) * 1000
  return { notBefore: stamp(start), notAfter: stamp(start + ms) }
}

const keyOf = (t: AccessTargetRow) => `${t.namespace}/${t.name}`

export function RequestAccessDialog({
  id,
  targets,
  fixed,
  onClose,
  onSent,
}: {
  id: string
  targets: AccessTargetRow[]
  fixed?: AccessTargetRow
  onClose: () => void
  onSent: () => void
}) {
  const open = targets.filter((t) => t.mayRequest)
  const [key, setKey] = useState(fixed ? keyOf(fixed) : open[0] ? keyOf(open[0]) : '')
  const target = fixed ?? open.find((t) => keyOf(t) === key)
  const [windowMs, setWindowMs] = useState(() => defaultWindow(target))
  const [account, setAccount] = useState('')
  const [reason, setReason] = useState('')
  const [ticket, setTicket] = useState('')
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const [sent, setSent] = useState('')

  const allowed = windowsOf(target)
  const ms = allowed.some((w) => w.ms === windowMs) ? windowMs : defaultWindow(target)
  const accounts = target?.accounts ?? []
  const accountOK = accounts.length === 0 || accounts.includes(account)
  const trimmed = reason.trim()
  const reasonOK = trimmed.length >= 10 && trimmed.length <= 500
  const ready = !!target && accountOK && reasonOK && !busy && !sent

  const submit = async () => {
    if (!target || !accountOK || !reasonOK) return
    setBusy(true)
    setFailed('')
    const body: GrantRequest = { namespace: target.namespace, target: target.name, reason: trimmed, ...windowFrom(ms) }
    if (accounts.length > 0) body.account = account
    if (ticket.trim()) body.ticket = ticket.trim()
    try {
      const out = (await requestGrant(id, body)) as { grant?: { message?: string }; message?: string }
      setSent(out?.grant?.message || out?.message || 'The request is sent.')
      onSent()
    } catch (e) {
      setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }

  const field = 'w-full rounded border border-[var(--color-border)] bg-[var(--color-bg)] p-1'
  const label = 'block text-xs text-[var(--color-text-dim)]'
  return (
    <ModalShell
      id="access-request"
      open
      title={target ? `Request access to ${target.displayName || target.name}` : 'Request access'}
      subtitle={target ? `${target.namespace}/${target.name}: ${target.approvalRequired ? `${target.approvalCount || 1} approval(s) of the ${target.approverMinTier || 'admin'} tier or above` : 'no approval needed'}` : undefined}
      onClose={onClose}
      primary={sent ? { label: 'Close', onClick: onClose } : { label: 'Send the request', onClick: () => void submit(), loading: busy, disabled: !ready }}
      secondary={sent ? undefined : { label: 'Cancel', onClick: onClose }}
    >
      {sent ? (
        <p data-testid="access-request-sent" className="text-sm">
          {sent}
        </p>
      ) : (
        <div className="space-y-2 text-sm">
          {fixed ? null : open.length === 0 ? (
            <p data-testid="access-request-no-target">No target lets your tier ask for access.</p>
          ) : (
            <label className="block">
              <span className={label}>Target</span>
              <select
                data-testid="access-request-target"
                className={field}
                value={key}
                onChange={(e) => {
                  setKey(e.target.value)
                  setAccount('')
                  setWindowMs(defaultWindow(open.find((t) => keyOf(t) === e.target.value)))
                }}
              >
                {open.map((t) => (
                  <option key={keyOf(t)} value={keyOf(t)}>
                    {`${t.displayName || t.name} (${t.namespace})`}
                  </option>
                ))}
              </select>
            </label>
          )}
          {accounts.length > 0 ? (
            <label className="block">
              <span className={label}>Account</span>
              <select data-testid="access-request-account" required className={field} value={account} onChange={(e) => setAccount(e.target.value)}>
                <option value="">Choose an account</option>
                {accounts.map((a) => (
                  <option key={a} value={a}>
                    {a}
                  </option>
                ))}
              </select>
            </label>
          ) : null}
          <label className="block">
            <span className={label}>Reason (10 to 500 characters)</span>
            <textarea data-testid="access-request-reason" rows={3} maxLength={500} className={field} value={reason} onChange={(e) => setReason(e.target.value)} />
            <span data-testid="access-request-reason-count" className={label}>
              {trimmed.length} of 500{trimmed.length > 0 && trimmed.length < 10 ? ': at least 10 characters' : ''}
            </span>
          </label>
          <label className="block">
            <span className={label}>Ticket (optional)</span>
            <input data-testid="access-request-ticket" className={field} value={ticket} onChange={(e) => setTicket(e.target.value)} />
          </label>
          <label className="block">
            <span className={label}>For how long, from now</span>
            <select data-testid="access-request-window" className={field} value={ms} onChange={(e) => setWindowMs(Number(e.target.value))}>
              {allowed.map((w) => (
                <option key={w.ms} value={w.ms}>
                  {w.label}
                </option>
              ))}
            </select>
          </label>
          {failed ? (
            <p data-testid="access-request-failed" className="text-xs">
              {failed}
            </p>
          ) : null}
        </div>
      )}
    </ModalShell>
  )
}
