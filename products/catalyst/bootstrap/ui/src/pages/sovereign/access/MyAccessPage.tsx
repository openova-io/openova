/**
 * MyAccessPage.tsx — the tab My access of /access: the grants of the
 * signed-in person. A grant in force opens the access client of bp-guacamole
 * in a new tab; the person withdraws a request, ends a window early or
 * removes an ended grant from its row.
 */

import { useState } from 'react'
import { useSession } from '@/shared/lib/useSession'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import { clientURL, deleteGrant, isPending, useAccessGrants, useAccessRefresh, useAccessTargets, when, type AccessGrantRow } from './access.api'
import { ConfirmDialog, Loading, ReadFailed, Table, buttonClass, cell, primaryClass, rowClass } from './parts'
import { RequestAccessDialog } from './RequestAccessDialog'

/**
 * The word of the row's removal: Withdraw while it waits for approvals, Remove
 * once it ended (Expired or Invalid), End otherwise: its window runs, is
 * scheduled, or it is approved and not yet applied.
 */
function endWord(g: AccessGrantRow): string {
  if (isPending(g)) return 'Withdraw'
  if (g.phase === 'Expired' || g.phase === 'Invalid') return 'Remove'
  return 'End'
}

function stateOf(g: AccessGrantRow): string {
  if (g.suspended) return `Suspended${g.suspendReason ? `: ${g.suspendReason}` : ''}`
  if (isPending(g)) return `Waiting for approval (${(g.approvals ?? []).length} of ${g.approvalsNeeded})`
  return g.phase || 'Unknown'
}

export function MyAccessPage({ id }: { id: string }) {
  const session = useSession()
  const grants = useAccessGrants(id)
  const targets = useAccessTargets(id)
  const refresh = useAccessRefresh()
  const [asking, setAsking] = useState(false)
  const [ending, setEnding] = useState<AccessGrantRow | null>(null)
  const fqdn = DETECTED_MODE.sovereignFQDN ?? null

  const me = (session.email ?? '').toLowerCase()
  const rows = (grants.data ?? []).filter((g) => me !== '' && g.subject.toLowerCase() === me)
  const mayAsk = (targets.data ?? []).some((t) => t.mayRequest)

  let body
  if (grants.isLoading || session.loading) body = <Loading what="your access" />
  else if (grants.error) body = <ReadFailed error={grants.error} onRetry={() => void grants.refetch()} />
  else if (rows.length === 0)
    body = (
      <p data-testid="access-mine-empty" className="text-sm text-[var(--color-text-dim)]">
        You have no access yet. Ask for it on a target and another person approves it.
      </p>
    )
  else
    body = (
      <Table testid="access-mine-table" head={['Target', 'Reason', 'Window', 'State', '']}>
        {rows.map((g) => {
          const live = g.phase === 'Active' && g.inForce && !g.suspended
          return (
            <tr key={`${g.namespace}/${g.name}`} data-testid="access-mine-row" data-key={`${g.namespace}/${g.name}`} className={rowClass}>
              <td className={cell}>
                {g.target}
                <span className="block text-xs text-[var(--color-text-dim)]">{g.namespace}</span>
              </td>
              <td className={cell}>{g.reason}</td>
              <td className={cell}>
                {when(g.notBefore)} to {when(g.notAfter)}
              </td>
              <td className={cell} data-testid="access-mine-state">
                {stateOf(g)}
                {g.message ? <span className="block text-xs text-[var(--color-text-dim)]">{g.message}</span> : null}
              </td>
              <td className={`${cell} space-x-1 whitespace-nowrap`}>
                {live && fqdn ? (
                  <a data-testid="access-mine-connect" className={primaryClass} href={clientURL(fqdn, g.namespace, g.name)} target="_blank" rel="noopener noreferrer">
                    Connect
                  </a>
                ) : null}
                {live && !fqdn ? (
                  <span data-testid="access-mine-connect-reason" className="text-xs text-[var(--color-text-dim)]">
                    The address of this Sovereign is not known here, so Connect cannot open.
                  </span>
                ) : null}
                <button type="button" data-testid="access-mine-end" className={buttonClass} disabled={g.suspended} onClick={() => setEnding(g)}>
                  {endWord(g)}
                </button>
                {g.suspended ? (
                  <span data-testid="access-mine-end-reason" className="block text-xs text-[var(--color-text-dim)]">
                    A suspended grant stays until an approver resumes it.
                  </span>
                ) : null}
              </td>
            </tr>
          )
        })}
      </Table>
    )

  return (
    <section data-testid="access-mine">
      <div className="mb-2 flex items-center justify-between">
        <h2 className="text-sm font-semibold">My access</h2>
        <div className="text-right">
          <button type="button" data-testid="access-mine-request" className={primaryClass} disabled={!mayAsk} onClick={() => setAsking(true)}>
            Request access
          </button>
          {mayAsk ? null : (
            <p data-testid="access-mine-request-reason" className="text-xs text-[var(--color-text-dim)]">
              No target lets your tier ask for access.
            </p>
          )}
        </div>
      </div>
      {body}
      {asking ? <RequestAccessDialog id={id} targets={targets.data ?? []} onClose={() => setAsking(false)} onSent={refresh} /> : null}
      {ending ? (
        <ConfirmDialog
          id="mine-end"
          title={`${endWord(ending)} your access to ${ending.target}`}
          text={endWord(ending) === 'End' ? 'The window closes now and an open session ends.' : 'The grant is removed.'}
          action={endWord(ending)}
          run={async () => {
            await deleteGrant(id, ending.namespace, ending.name)
            refresh()
          }}
          onClose={() => setEnding(null)}
        />
      ) : null}
    </section>
  )
}
