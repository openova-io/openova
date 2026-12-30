/**
 * AccessTargetsPage.tsx — the tab Targets of /access: the pods a person may ask
 * to reach, the approval each needs and the longest window. An admin adds,
 * edits and deletes a target from its row; a person whose tier may ask
 * requests access from the row.
 */

import { useState } from 'react'
import { useSession } from '@/shared/lib/useSession'
import { atLeast, callerTier, deleteTarget, useAccessRefresh, useAccessTargets, type AccessTargetRow } from './access.api'
import { ConfirmDialog, Loading, ReadFailed, Table, buttonClass, cell, primaryClass, rowClass } from './parts'
import { TargetDialog } from './TargetDialog'
import { RequestAccessDialog } from './RequestAccessDialog'

type Open = { kind: 'add' } | { kind: 'edit'; t: AccessTargetRow } | { kind: 'delete'; t: AccessTargetRow } | { kind: 'request'; t: AccessTargetRow } | null

function approvalText(t: AccessTargetRow): string {
  if (!t.approvalRequired) return 'none'
  return `${t.approvalCount || 1} of ${t.approverMinTier || 'admin'} or above`
}

export function AccessTargetsPage({ id }: { id: string }) {
  const session = useSession()
  const q = useAccessTargets(id)
  const refresh = useAccessRefresh()
  const [open, setOpen] = useState<Open>(null)
  const admin = atLeast(callerTier(session.tier ?? '', session.roles ?? []), 'admin')
  const rows = q.data ?? []

  let body
  if (q.isLoading) body = <Loading what="the targets" />
  else if (q.error) body = <ReadFailed error={q.error} onRetry={() => void q.refetch()} />
  else if (rows.length === 0)
    body = (
      <p data-testid="access-targets-empty" className="text-sm text-[var(--color-text-dim)]">
        No target yet. A target names the pods a person may ask to reach{admin ? '; add the first one.' : '; an admin adds it.'}
      </p>
    )
  else
    body = (
      <Table testid="access-targets-table" head={['Target', 'Namespace', 'Pods', 'Approval', 'Longest window', 'Ready', '']}>
        {rows.map((t) => (
          <tr key={`${t.namespace}/${t.name}`} data-testid="access-target-row" data-key={`${t.namespace}/${t.name}`} className={rowClass}>
            <td className={cell}>{t.displayName || t.name}</td>
            <td className={cell}>{t.namespace}</td>
            <td className={cell}>
              {Object.entries(t.selector ?? {})
                .map(([k, v]) => `${k}=${v}`)
                .join(', ')}
            </td>
            <td className={cell}>{approvalText(t)}</td>
            <td className={cell}>{t.maxDuration || '1h'}</td>
            <td className={cell}>{t.ready || 'Unknown'}</td>
            <td className={`${cell} whitespace-nowrap space-x-1`}>
              {t.mayRequest ? (
                <button type="button" data-testid="access-target-request" className={buttonClass} onClick={() => setOpen({ kind: 'request', t })}>
                  Request
                </button>
              ) : null}
              {admin ? (
                <>
                  <button type="button" data-testid="access-target-edit" className={buttonClass} onClick={() => setOpen({ kind: 'edit', t })}>
                    Edit
                  </button>
                  <button type="button" data-testid="access-target-delete" className={buttonClass} onClick={() => setOpen({ kind: 'delete', t })}>
                    Delete
                  </button>
                </>
              ) : null}
            </td>
          </tr>
        ))}
      </Table>
    )

  return (
    <section data-testid="access-targets">
      <div className="mb-2 flex items-center justify-between">
        <h2 className="text-sm font-semibold">Targets</h2>
        <div className="text-right">
          <button type="button" data-testid="access-target-add" className={primaryClass} disabled={!admin} onClick={() => setOpen({ kind: 'add' })}>
            Add target
          </button>
          {admin ? null : (
            <p data-testid="access-target-add-reason" className="text-xs text-[var(--color-text-dim)]">
              Adding a target needs the admin tier or above.
            </p>
          )}
        </div>
      </div>
      {body}
      {open?.kind === 'add' ? <TargetDialog id={id} onClose={() => setOpen(null)} onSaved={refresh} /> : null}
      {open?.kind === 'edit' ? <TargetDialog id={id} target={open.t} onClose={() => setOpen(null)} onSaved={refresh} /> : null}
      {open?.kind === 'request' ? <RequestAccessDialog id={id} targets={rows} fixed={open.t} onClose={() => setOpen(null)} onSent={refresh} /> : null}
      {open?.kind === 'delete' ? (
        <ConfirmDialog
          id="target-delete"
          title={`Delete target ${open.t.namespace}/${open.t.name}`}
          text="The target leaves Git and nobody can ask for access to these pods any more. A target that a grant still names is refused until the grant ends."
          action="Delete"
          run={async () => {
            await deleteTarget(id, open.t.namespace, open.t.name)
            refresh()
          }}
          onClose={() => setOpen(null)}
        />
      ) : null}
    </section>
  )
}
