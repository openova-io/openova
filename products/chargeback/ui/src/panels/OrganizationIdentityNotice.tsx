import { useState } from 'react'
import { api } from '../api/client'
import type { Customer } from '../api/types'
import { Confirm, Notice } from '../components/ui'
import { when } from '../lib/format'
import { useAction } from '../lib/useAction'

/**
 * Whose record this is (DESIGN.md §4.2): the closed record of an earlier
 * Organization says so, and a record the synchronisation could not decide
 * waits here for the sovereign-admin. The answer repeats the identity the
 * page showed, so it can never land on an Organization that came later.
 */
export function OrganizationIdentityNotice({ customer: c, canDecide, onChanged }: { customer: Customer; canDecide: boolean; onChanged: () => void | Promise<void> }) {
  const [dialog, setDialog] = useState<'continue' | 'close' | null>(null)
  const act = useAction()
  const slug = c.org_former_slug || c.org_slug || c.slug

  if (c.org_closed_at) {
    return (
      <Notice kind="info">
        This is the closed record of an earlier Organization <span className="mono">{slug}</span>, closed {when(c.org_closed_at)}. It keeps that Organization's own usage and invoices and
        takes no new usage.
      </Notice>
    )
  }
  if (!c.org_candidate_uid) return null

  const decide = async (decision: 'continue' | 'close') => {
    const done = decision === 'continue' ? `${c.name} continues this record` : `the record of the earlier ${slug} is closed`
    const ok = await act.run(done, () => api.post(`/customers/${c.id}/organization-identity`, { decision, candidate: c.org_candidate_uid }), onChanged)
    if (ok) setDialog(null)
  }

  const failed = act.error ? <Notice kind="bad">{act.error}</Notice> : null

  return (
    <>
      <Notice kind="warn">
        It cannot be told whether the Organization <span className="mono">{slug}</span>
        {c.org_candidate_since ? ` created ${when(c.org_candidate_since)}` : ''} is the one this record belongs to, or a new one that took the name. Nothing is billed for it until this is
        decided; usage is kept for 31 days.
        {canDecide ? (
          <span className="row" style={{ marginTop: 8 }}>
            <button onClick={() => setDialog('continue')} disabled={act.busy}>
              Same Organization
            </button>
            <button onClick={() => setDialog('close')} disabled={act.busy}>
              A new Organization
            </button>
          </span>
        ) : null}
      </Notice>
      {dialog === 'continue' ? (
        <Confirm
          title={`${slug} is the same Organization`}
          confirmLabel="Continue this record"
          busy={act.busy}
          onClose={() => setDialog(null)}
          onConfirm={() => decide('continue')}
          body={<>The Organization continues this record: its usage, prices, balance and invoices.{failed}</>}
        />
      ) : null}
      {dialog === 'close' ? (
        <Confirm
          title={`${slug} is a new Organization`}
          danger
          confirmLabel="Close this record"
          busy={act.busy}
          onClose={() => setDialog(null)}
          onConfirm={() => decide('close')}
          body={<>This record is closed for good and keeps its own usage and invoices. The new Organization gets an empty record at the next synchronisation, within the hour.{failed}</>}
        />
      ) : null}
    </>
  )
}
