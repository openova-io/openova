import { useState, type FormEvent } from 'react'
import { Link } from 'react-router-dom'
import { api } from '../api/client'
import { DataTable } from '../components/DataTable'
import { Badge, Field, Modal, Notice, Skeleton } from '../components/ui'
import { today, when } from '../lib/format'
import { useAction } from '../lib/useAction'
import { useQuery } from '../lib/useQuery'

/** One day this instance reported: GET /billing-settings/uplink days[]. */
export interface UplinkDay {
  day: string
  revision: number
  queued_at: string
  accepted_at?: string
  closed: boolean
}

/** GET /billing-settings/uplink. The link secret is never answered, only whether one is stored. */
export interface UplinkSettings {
  mode: 'push' | 'none'
  url: string
  secret_set: boolean
  instance_id: string
  updated_at: string
  days: UplinkDay[]
}

export interface UplinkForm {
  mode: 'push' | 'none'
  url: string
  secret: string
}

/** What is wrong with the form, field by field; empty when it may be sent. */
export function validateUplink(f: UplinkForm, secretSet: boolean): Partial<Record<keyof UplinkForm, string>> {
  const errs: Partial<Record<keyof UplinkForm, string>> = {}
  const url = f.url.trim()
  if (url && !/^https:\/\/[^/\s]+/.test(url)) errs.url = 'The address must be https://, with a host.'
  else if (!url && f.mode === 'push') errs.url = "The parent's address is needed to report to it."
  if (f.secret !== f.secret.trim()) errs.secret = 'Paste the secret as the parent issued it, without spaces around it.'
  else if (!f.secret && !secretSet && f.mode === 'push') errs.secret = 'The link secret the parent issued for this instance is needed.'
  return errs
}

/** The day before the given one, YYYY-MM-DD: what the daily build reports. */
export function yesterday(d = new Date()): string {
  return today(new Date(d.getTime() - 24 * 60 * 60 * 1000))
}

/** Where one reported day stands, as a badge and a sentence. */
export function dayState(d: UplinkDay): { badge: string; kind: 'ok' | 'warn' | 'bad'; text: string } {
  if (d.closed) return { badge: 'closed', kind: 'bad', text: "the parent closed that month; this day's usage is no longer accepted" }
  if (d.accepted_at) return { badge: 'accepted', kind: 'ok', text: `accepted ${when(d.accepted_at)}` }
  return { badge: 'queued', kind: 'warn', text: 'waiting for the parent' }
}

/**
 * Where this instance reports its usage (BSS-302): the parent's intake
 * address and the link secret it issued, and the days reported. The daily
 * build states yesterday's usage at 01:00 UTC and sends a new revision of a
 * day whenever its lines changed; Report a day now does the same at once.
 * Each statement leaves through the commercial outbox, where a refused one
 * stays with the parent's reason.
 */
export function BillingUplink() {
  const q = useQuery<UplinkSettings>('/billing-settings/uplink')
  const act = useAction()
  const [editing, setEditing] = useState<UplinkForm | null>(null)
  const [errors, setErrors] = useState<Partial<Record<keyof UplinkForm, string>>>({})
  const [runDay, setRunDay] = useState<string | null>(null)
  // What a reported day did, in the server's numbers; act.ok carries a
  // fixed label and the revision is only known from the answer.
  const [note, setNote] = useState('')

  if (q.error && !q.data) {
    return (
      <div className="card">
        <h2>Usage reporting</h2>
        <Notice kind="bad">{q.error}</Notice>
      </div>
    )
  }
  if (!q.data) return <Skeleton lines={3} />
  const u = q.data
  const push = u.mode === 'push'

  const save = async (e: FormEvent) => {
    e.preventDefault()
    if (!editing) return
    const errs = validateUplink(editing, u.secret_set)
    setErrors(errs)
    if (Object.keys(errs).length > 0) return
    const body = { mode: editing.mode, url: editing.url.trim(), secret: editing.secret }
    setNote('')
    const done = await act.run(editing.mode === 'push' ? 'usage is reported to the parent' : 'usage reporting is off', () => api.put('/billing-settings/uplink', body), q.reload)
    if (done) setEditing(null)
  }

  const run = async (e: FormEvent) => {
    e.preventDefault()
    if (!runDay) return
    let label = ''
    setNote('')
    const done = await act.run(
      'reported',
      async () => {
        const r = await api.post<{ day: string; revision: number; queued: boolean }>('/billing-settings/uplink/run', { day: runDay })
        label = r.queued ? `${r.day}: revision ${r.revision} is queued for the parent` : `${r.day}: the usage is unchanged since revision ${r.revision}; nothing new was sent`
      },
      q.reload,
    )
    if (done) {
      act.clear()
      setRunDay(null)
      setNote(label)
    }
  }

  return (
    <div className="card">
      <div className="card-head">
        <h2>Usage reporting</h2>
        <span className="hint">
          <Link to="/finance/outbox">deliveries in the commercial outbox</Link>
        </span>
      </div>
      <p className="muted small">
        An instance of a parent Sovereign reports its usage to the parent once a day, as a statement of each day with a revision number; a day whose usage changed afterwards is sent again as the next revision. The parent issues the link secret
        when it registers this instance under the id below.
      </p>
      {act.error && !editing && runDay === null ? <Notice kind="bad">{act.error}</Notice> : null}
      {act.ok ? <Notice kind="ok">{act.ok}</Notice> : null}
      {note ? <Notice kind="ok">{note}</Notice> : null}
      <dl className="kv">
        <dt>Reporting</dt>
        <dd>{push ? <>to the parent at <span className="mono">{u.url}</span></> : 'off — this instance reports its usage to no parent'}</dd>
        <dt>Link secret</dt>
        <dd>{u.secret_set ? 'stored' : 'none stored'}</dd>
        <dt>This instance</dt>
        <dd className="mono">{u.instance_id || '—'}</dd>
        <dt>Last changed</dt>
        <dd>{u.updated_at ? when(u.updated_at) : 'never'}</dd>
      </dl>
      <div className="btn-row">
        <button
          type="button"
          onClick={() => {
            act.clear()
            setNote('')
            setErrors({})
            setEditing({ mode: u.mode, url: u.url, secret: '' })
          }}
        >
          Change
        </button>
        <button
          type="button"
          disabled={!push || act.busy}
          onClick={() => {
            act.clear()
            setNote('')
            setRunDay(yesterday())
          }}
        >
          Report a day now
        </button>
      </div>
      <DataTable<UplinkDay>
        columns={[
          { key: 'day', header: 'Day', value: (d) => d.day, render: (d) => <span className="mono">{d.day}</span> },
          { key: 'revision', header: 'Revision', value: (d) => d.revision, numeric: true },
          { key: 'queued_at', header: 'Queued', value: (d) => d.queued_at, render: (d) => when(d.queued_at) },
          {
            key: 'state',
            header: 'At the parent',
            value: (d) => dayState(d).badge,
            render: (d) => {
              const s = dayState(d)
              return (
                <span>
                  <Badge status={s.badge} kind={s.kind} /> <span className="muted small">{s.text}</span>
                </span>
              )
            },
          },
        ]}
        rows={u.days}
        rowKey={(d) => d.day}
        dense
        emptyTitle="No day reported yet"
        emptyBody={push ? 'The daily build reports yesterday at 01:00 UTC.' : 'Reporting is off.'}
      />

      {editing ? (
        <Modal
          title="Usage reporting"
          onClose={() => setEditing(null)}
          footer={
            <>
              <button type="button" onClick={() => setEditing(null)} disabled={act.busy}>
                Cancel
              </button>
              <button className="primary" type="submit" form="uplink-form" disabled={act.busy}>
                Save
              </button>
            </>
          }
        >
          <form id="uplink-form" className="stack" onSubmit={(e) => void save(e)}>
            {act.error ? <Notice kind="bad">{act.error}</Notice> : null}
            <Field label="Reporting" help={editing.mode === 'push' ? 'Every day is stated and sent to the parent.' : 'Nothing is sent; the address and the secret are kept.'}>
              <select value={editing.mode} onChange={(e) => setEditing({ ...editing, mode: e.target.value === 'push' ? 'push' : 'none' })} aria-label="Reporting">
                <option value="push">to a parent</option>
                <option value="none">off</option>
              </select>
            </Field>
            <Field label="Parent's intake address" error={errors.url} help="The https address of the parent's billing engine.">
              <input value={editing.url} onChange={(e) => setEditing({ ...editing, url: e.target.value })} className="mono" placeholder="https://billing.parent.example" aria-label="Parent's intake address" />
            </Field>
            <Field label="Link secret" error={errors.secret} help={u.secret_set ? 'A secret is stored; leave this empty to keep it.' : 'The secret the parent issued for this instance.'}>
              <input type="password" autoComplete="off" value={editing.secret} onChange={(e) => setEditing({ ...editing, secret: e.target.value })} aria-label="Link secret" />
            </Field>
          </form>
        </Modal>
      ) : null}

      {runDay !== null ? (
        <Modal
          title="Report a day now"
          onClose={() => setRunDay(null)}
          footer={
            <>
              <button type="button" onClick={() => setRunDay(null)} disabled={act.busy}>
                Cancel
              </button>
              <button className="primary" type="submit" form="uplink-run" disabled={act.busy || !runDay}>
                Report
              </button>
            </>
          }
        >
          <form id="uplink-run" className="stack" onSubmit={(e) => void run(e)}>
            {act.error ? <Notice kind="bad">{act.error}</Notice> : null}
            <Field label="Day" help="The day's usage is stated now; a new revision is sent only when it changed since the last one.">
              <input type="date" value={runDay} max={today()} onChange={(e) => setRunDay(e.target.value)} aria-label="Day" />
            </Field>
          </form>
        </Modal>
      ) : null}
    </div>
  )
}
