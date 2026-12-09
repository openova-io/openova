/**
 * AccessRequestsPage.tsx — the tab Requests of /access: the grants that wait
 * for an approval. An approver approves or rejects from the row; the subject
 * of a request withdraws it. Approve is disabled with the reason when the
 * signed-in person may not give the next approval, so the refusal of the
 * route is never the first thing a person learns.
 */

import { useState } from 'react'
import { useSession } from '@/shared/lib/useSession'
import { useConsoleScope } from '@/shared/lib/useConsoleScope'
import { approveGrant, deleteGrant, isPending, sentenceOf, useAccessGrants, useAccessRefresh, useAccessTargets, when, type AccessGrantRow, type AccessTargetRow } from './access.api'
import { ConfirmDialog, Loading, ReadFailed, Table, buttonClass, cell, primaryClass, rowClass } from './parts'

const same = (a?: string | null, b?: string | null) => !!a && !!b && a.toLowerCase() === b.toLowerCase()

/**
 * Why the signed-in person may not approve a grant, or '' when they may. A
 * target that is not read (its read waits or failed) names no tier, so the
 * reason says so instead of guessing one.
 */
function approveBlock(g: AccessGrantRow, t: AccessTargetRow | undefined, me: string | null, orgScoped: boolean): string {
  if (same(g.subject, me)) return 'You asked for this access; another person approves it.'
  if ((g.approvals ?? []).some((a) => same(a.by, me))) return 'You approved it; another person gives the next approval.'
  if (orgScoped) return 'An Organization session does not approve access.'
  if (!t) return 'The target could not be read.'
  if (!t.mayApprove) return `Approving needs the ${t.approverMinTier || 'admin'} tier or above.`
  return ''
}

function ApproveButton({ id, g, block, onDone }: { id: string; g: AccessGrantRow; block: string; onDone: () => void }) {
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const go = async () => {
    setBusy(true)
    setFailed('')
    try {
      await approveGrant(id, g.namespace, g.name)
      onDone()
    } catch (e) {
      setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }
  return (
    <span className="inline-block">
      <button type="button" data-testid="access-request-approve" className={primaryClass} disabled={!!block || busy} onClick={() => void go()}>
        {busy ? 'Approving…' : 'Approve'}
      </button>
      {block ? (
        <span data-testid="access-request-approve-reason" className="block text-xs text-[var(--color-text-dim)]">
          {block}
        </span>
      ) : null}
      {failed ? (
        <span data-testid="access-request-approve-failed" className="block text-xs">
          {failed}
        </span>
      ) : null}
    </span>
  )
}

export function AccessRequestsPage({ id }: { id: string }) {
  const session = useSession()
  const scope = useConsoleScope()
  const grants = useAccessGrants(id)
  const targets = useAccessTargets(id)
  const refresh = useAccessRefresh()
  const [reject, setReject] = useState<AccessGrantRow | null>(null)

  const rows = (grants.data ?? []).filter(isPending)
  const targetOf = (g: AccessGrantRow) => (targets.data ?? []).find((t) => t.namespace === g.namespace && t.name === g.target)
  const mine = (g: AccessGrantRow) => same(g.subject, session.email)

  let body
  if (grants.isLoading) body = <Loading what="the requests" />
  else if (grants.error) body = <ReadFailed error={grants.error} onRetry={() => void grants.refetch()} />
  else if (rows.length === 0)
    body = (
      <p data-testid="access-requests-empty" className="text-sm text-[var(--color-text-dim)]">
        No request waits for an approval.
      </p>
    )
  else
    body = (
      <Table testid="access-requests-table" head={['Who', 'Target', 'Reason', 'Window', 'Approvals', '']}>
        {rows.map((g) => {
          const t = targetOf(g)
          return (
            <tr key={`${g.namespace}/${g.name}`} data-testid="access-request-row" data-key={`${g.namespace}/${g.name}`} className={rowClass}>
              <td className={cell}>{g.subject}</td>
              <td className={cell}>
                {t?.displayName || g.target}
                <span className="block text-xs text-[var(--color-text-dim)]">{g.namespace}</span>
              </td>
              <td className={cell}>
                {g.reason}
                {g.ticket ? <span className="block text-xs text-[var(--color-text-dim)]">Ticket {g.ticket}</span> : null}
              </td>
              <td className={cell}>
                {when(g.notBefore)} to {when(g.notAfter)}
              </td>
              <td className={cell} data-testid="access-request-approvals">
                {(g.approvals ?? []).length} of {g.approvalsNeeded}
              </td>
              <td className={`${cell} space-x-1 whitespace-nowrap`}>
                <ApproveButton id={id} g={g} block={approveBlock(g, t, session.email, scope.orgScoped)} onDone={refresh} />
                {mine(g) || (!scope.orgScoped && (!t || t.mayApprove)) ? (
                  <button type="button" data-testid="access-request-reject" className={buttonClass} onClick={() => setReject(g)}>
                    {mine(g) ? 'Withdraw' : 'Reject'}
                  </button>
                ) : null}
              </td>
            </tr>
          )
        })}
      </Table>
    )

  return (
    <section data-testid="access-requests">
      <h2 className="mb-2 text-sm font-semibold">Requests that wait for an approval</h2>
      {body}
      {reject ? (
        <ConfirmDialog
          id="request-reject"
          title={mine(reject) ? 'Withdraw your request' : `Reject the request of ${reject.subject}`}
          text={mine(reject) ? 'The request is removed and nobody can approve it any more.' : 'The request is removed; the person may ask again with a better reason.'}
          action={mine(reject) ? 'Withdraw' : 'Reject'}
          run={async () => {
            await deleteGrant(id, reject.namespace, reject.name)
            refresh()
          }}
          onClose={() => setReject(null)}
        />
      ) : null}
    </section>
  )
}
