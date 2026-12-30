/**
 * MachineOpsListPage.tsx — one tab of /machine-operations: the objects of one
 * kind in the namespace of bp-machine-operations, one row for the copy each
 * region holds (each region runs its own cycle, so each copy has its own
 * status). A sovereign-admin of tier admin or owner adds an object, edits its
 * spec and removes it; the chart's own objects are changed through the chart's
 * values and show no control, and so does a copy the intent routes did not
 * write (no region folder holds it, so the routes cannot change it). Runs are
 * started by their policies and only read here.
 */

import { useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { regionLabel } from '@/pages/sovereign/cloud-list/k8sColumns'
import { meSentence, useMe } from '@/pages/sovereign/posture/decisions'
import { deleteObject, isChartDefault, isIntent, rowsOf, sentenceOf, useMachineOps, useMachineOpsRefresh, type Committed, type Tab } from './machineOps.api'
import { SpecDialog } from './SpecDialog'

const cell = 'px-2 py-1 align-top'
const rowClass = 'border-b border-[var(--color-border)]'
const buttonClass = 'rounded border border-[var(--color-border)] px-2 py-0.5 text-xs disabled:opacity-50'
const primaryClass = 'rounded bg-[var(--color-accent)] px-3 py-1 text-xs text-white disabled:opacity-50'
const dimClass = 'text-xs text-[var(--color-text-dim)]'

type Open = { kind: 'add' } | { kind: 'edit'; name: string; cluster?: string } | { kind: 'remove'; name: string } | null

/** The sentence of a change the API took: committed to Git, applied by each region on its next reconcile. */
function committedSentence(c: Committed): string {
  const sha = typeof c?.commit === 'string' && c.commit !== '' ? c.commit.slice(0, 12) : ''
  return sha
    ? `Committed as ${sha}. Each region applies it on its next reconcile.`
    : 'Committed. Each region applies it on its next reconcile.'
}

export function MachineOpsListPage({ id, tab }: { id: string; tab: Tab }) {
  const q = useMachineOps(tab, id)
  const me = useMe()
  const refresh = useMachineOpsRefresh()
  const [open, setOpen] = useState<Open>(null)
  const [notice, setNotice] = useState('')
  const writable = tab.plural !== null
  const approver = me.data?.approver === true
  const items = q.data ?? []
  const rows = rowsOf(tab, items)
  const regions = items.some((o) => !!o.cluster)

  const done = (c: Committed) => {
    setNotice(committedSentence(c))
    refresh()
  }

  let reason = ''
  if (writable) {
    if (me.error) reason = `Who you are could not be read: ${meSentence(me.error)}`
    else if (me.data && !approver) reason = `Changing a ${tab.noun} needs a sovereign-admin of tier admin or owner.`
  }

  let body
  if (q.isLoading) {
    body = (
      <p data-testid="machine-ops-loading" className="text-sm text-[var(--color-text-dim)]">
        Reading the {tab.label.toLowerCase()}…
      </p>
    )
  } else if (q.error) {
    body = (
      <div data-testid="machine-ops-error" className="text-sm">
        <p className="text-[var(--color-text)]">The list could not be read: {sentenceOf(q.error)}</p>
        <button type="button" data-testid="machine-ops-error-retry" onClick={() => void q.refetch()} className="mt-2 rounded border border-[var(--color-border)] px-2 py-1 text-xs">
          Read again
        </button>
      </div>
    )
  } else if (rows.length === 0) {
    body = (
      <p data-testid="machine-ops-empty" className="text-sm text-[var(--color-text-dim)]">
        {tab.empty}
      </p>
    )
  } else {
    const head = ['Name', ...tab.columns.map((c) => c.head), ...(regions ? ['Region'] : []), ...(writable ? [''] : [])]
    body = (
      <table data-testid="machine-ops-table" className="w-full border-collapse text-sm">
        <thead className="text-xs uppercase tracking-wide text-[var(--color-text-dim)]">
          <tr>
            {head.map((h, i) => (
              <th key={`${i}-${h}`} className="px-2 py-1 text-left font-medium">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map(({ object, cells }) => {
            const name = object.metadata.name
            return (
              <tr key={`${name}/${object.cluster ?? ''}`} data-testid="machine-ops-row" data-name={name} className={rowClass}>
                <td className={cell}>{name}</td>
                {cells.map((v, i) => (
                  <td key={tab.columns[i].head} className={cell}>
                    {v}
                  </td>
                ))}
                {regions ? <td className={cell}>{regionLabel(object.cluster ?? '')}</td> : null}
                {writable ? (
                  <td className={`${cell} whitespace-nowrap space-x-1`}>
                    {isChartDefault(object) ? (
                      <span data-testid="machine-ops-chart-default" className={dimClass}>
                        Set by the chart
                      </span>
                    ) : !isIntent(object) ? (
                      <span data-testid="machine-ops-not-in-folder" className={dimClass}>
                        Not in a region folder
                      </span>
                    ) : (
                      <>
                        <button
                          type="button"
                          data-testid="machine-ops-edit"
                          className={buttonClass}
                          disabled={!approver}
                          onClick={() => setOpen({ kind: 'edit', name, cluster: object.cluster })}
                        >
                          Edit
                        </button>
                        <button type="button" data-testid="machine-ops-remove" className={buttonClass} disabled={!approver} onClick={() => setOpen({ kind: 'remove', name })}>
                          Remove
                        </button>
                      </>
                    )}
                  </td>
                ) : null}
              </tr>
            )
          })}
        </tbody>
      </table>
    )
  }

  return (
    <section data-testid={`machine-ops-${tab.id}`}>
      <div className="mb-2 flex items-center justify-between">
        <h2 className="text-sm font-semibold">{tab.label}</h2>
        {writable ? (
          <div className="text-right">
            <button type="button" data-testid="machine-ops-add" className={primaryClass} disabled={!approver} onClick={() => setOpen({ kind: 'add' })}>
              New {tab.noun}
            </button>
            {reason ? (
              <p data-testid="machine-ops-add-reason" className="text-xs text-[var(--color-text-dim)]">
                {reason}
              </p>
            ) : null}
          </div>
        ) : (
          <p data-testid="machine-ops-read-only" className="text-xs text-[var(--color-text-dim)]">
            A {tab.noun} is started by its policy.
          </p>
        )}
      </div>
      {notice ? (
        <p data-testid="machine-ops-notice" className="mb-2 text-sm text-[var(--color-text)]">
          {notice}
        </p>
      ) : null}
      {body}
      {open?.kind === 'add' ? <SpecDialog id={id} tab={tab} onClose={() => setOpen(null)} onSaved={done} /> : null}
      {open?.kind === 'edit' ? <SpecDialog id={id} tab={tab} name={open.name} cluster={open.cluster} onClose={() => setOpen(null)} onSaved={done} /> : null}
      {open?.kind === 'remove' && tab.plural ? (
        <RemoveDialog plural={tab.plural} noun={tab.noun} name={open.name} onClose={() => setOpen(null)} onRemoved={done} />
      ) : null}
    </section>
  )
}

/** Asks before a removal and shows its refusal in place: a window a policy names is refused with the names. */
function RemoveDialog({ plural, noun, name, onClose, onRemoved }: { plural: string; noun: string; name: string; onClose: () => void; onRemoved: (c: Committed) => void }) {
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const go = async () => {
    setBusy(true)
    setFailed('')
    try {
      const c = await deleteObject(plural, name)
      onRemoved(c)
      onClose()
    } catch (e) {
      setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }
  return (
    <ModalShell
      id="machine-ops-remove"
      open
      title={`Remove ${noun} ${name}`}
      onClose={onClose}
      primary={{ label: 'Remove', onClick: () => void go(), loading: busy, disabled: busy, danger: true }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      <p className="text-sm">The {noun} leaves the folder of every region; each region removes it on its next reconcile.</p>
      {failed ? (
        <p data-testid="machine-ops-remove-failed" className="mt-2 text-sm text-[var(--color-text)]">
          {failed}
        </p>
      ) : null}
    </ModalShell>
  )
}
