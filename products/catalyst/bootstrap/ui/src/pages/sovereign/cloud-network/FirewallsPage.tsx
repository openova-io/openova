/**
 * FirewallsPage — the web application firewall in front of each Gateway
 * (NET-259, ADR-0038 WF6).
 *
 * One row per Gateway of the Sovereign with the state of its
 * WebApplicationFirewall: implementation, mode, level, ready and the time of
 * the last proof, or "no web application firewall in the path". The state
 * stream keeps the rows current (useLiveQuery). A read that fails shows the
 * error, never an empty list.
 *
 * Ready, its reason and the last proof are the hourly proof's: the page shows
 * them as read and "not proven yet" when the proof has not written them. A
 * reason the object's status gives (an implementation that needs a listener
 * the kit does not open says so there) is shown beside ready.
 *
 * The dialog offers only the implementations the write route answers it would
 * take for the Gateway, and shows the reason of each other one. Without one to
 * offer, or without that answer, nothing can be saved.
 *
 * A row's Add, Change and Remove open a dialog that commits the
 * sovereign-admin's choice through the firewall write route (./firewall): one
 * commit per call, never a write to the cluster. The page keeps, per Gateway,
 * the base the write route last answered; the next write is based on it, never
 * on the live read. A commit the region has not shown yet is its own state:
 * "committed, not applied yet". The write acts on the primary region alone, so
 * the row of a Gateway of another region is shown and never written from.
 */

import { useMemo, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useCloud } from '../CloudPage'
import { useLiveQuery } from '@/lib/useLiveQuery'
import {
  choiceOf,
  choiceText,
  fetchFirewalls,
  fetchOptions,
  FIREWALL_KINDS,
  implementationOf,
  joinRows,
  lastProofText,
  LEVELS,
  MODES,
  NO_FIREWALL,
  NOT_PROVEN,
  readyText,
  writeFirewall,
  type Base,
  type Choice,
  type FirewallData,
  type K8sObject,
  type Row,
} from './firewall'

const box = 'rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)] p-6 text-sm text-[var(--color-text-dim)]'
const cell = 'px-3 py-2 text-[var(--color-text)]'
const button = 'rounded-md border border-[var(--color-border)] px-2 py-1 text-xs text-[var(--color-text)] hover:bg-[var(--color-bg-3)] disabled:opacity-50'

export function FirewallsPage() {
  const { deploymentId } = useCloud()
  const [bases, setBases] = useState<Record<string, Base>>({})
  const [editing, setEditing] = useState<{ row: Row; remove: boolean } | null>(null)
  const q = useLiveQuery<FirewallData>({
    queryKey: ['live', 'firewalls', deploymentId],
    queryFn: () => fetchFirewalls(deploymentId),
    sovereignId: deploymentId,
    kinds: FIREWALL_KINDS,
    enabled: deploymentId !== '',
    retry: false,
  })
  const rows = useMemo(() => (q.data ? joinRows(q.data, bases) : null), [q.data, bases])
  const headers = ['Gateway', 'Namespace', 'Implementation', 'Mode', 'Level', 'State', 'Ready', 'Last proof', '']
  const keep = (target: string, base: Base) => setBases((b) => ({ ...b, [target]: base }))

  return (
    <div data-testid="cloud-firewalls-page">
      <div className="mb-4">
        <h2 className="text-lg font-semibold text-[var(--color-text-strong)]">Firewalls</h2>
        <p className="text-sm text-[var(--color-text-dim)]">
          The web application firewall in front of each Gateway. Ready and the last proof are written by the hourly proof; a choice is committed to Git and applied by the region.
        </p>
      </div>
      {q.error ? (
        <div className={box} role="alert" data-testid="fw-error">
          The firewalls cannot be read: {q.error.message}
        </div>
      ) : null}
      {!rows ? (
        q.error ? null : <div className={box}>Loading firewalls…</div>
      ) : rows.length === 0 ? (
        <div className={box} data-testid="fw-empty">
          No Gateway on this Sovereign.
        </div>
      ) : (
        <div className="overflow-x-auto rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)]">
          <table className="w-full border-collapse text-sm" data-testid="fw-table">
            <thead className="text-xs uppercase tracking-wide text-[var(--color-text-dim)]">
              <tr className="border-b border-[var(--color-border)]">
                {headers.map((h, i) => (
                  <th key={h || i} className="px-3 py-2 text-left font-medium">
                    {h}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => (
                <FirewallRow key={r.key} row={r} onEdit={(remove) => setEditing({ row: r, remove })} />
              ))}
            </tbody>
          </table>
        </div>
      )}
      {editing ? (
        <FirewallDialog
          key={editing.row.key}
          sovereignId={deploymentId}
          row={editing.row}
          remove={editing.remove}
          base={bases[editing.row.target]}
          onBase={(b) => keep(editing.row.target, b)}
          onClose={() => setEditing(null)}
        />
      ) : null}
    </div>
  )
}

function FirewallRow({ row, onEdit }: { row: Row; onEdit: (remove: boolean) => void }) {
  const name = row.gateway.metadata?.name ?? ''
  const s = row.state
  const id = `${row.writer ? '' : `${row.gateway.cluster}-`}${row.gateway.metadata?.namespace ?? ''}-${name}`
  const live: K8sObject | undefined = s.kind === 'none' ? undefined : s.live
  const hasFirewall = s.kind === 'live' || (s.kind === 'pending' && s.base.committed !== null)
  return (
    <tr data-testid={`fw-row-${id}`} className="border-b border-[var(--color-border)] last:border-0">
      <td className="px-3 py-2 text-[var(--color-accent)]">{name}</td>
      <td className={cell}>{row.gateway.metadata?.namespace ?? '—'}</td>
      {s.kind === 'none' ? (
        <td className={`${cell} text-[var(--color-text-dim)]`} colSpan={6} data-testid={`fw-none-${id}`}>
          {NO_FIREWALL}
        </td>
      ) : (
        <>
          <td className={cell}>{s.kind === 'pending' ? (s.base.committed?.implementation ?? '—') : implementationOf(s.live)}</td>
          <td className={cell}>{s.kind === 'pending' ? (s.base.committed?.mode ?? '—') : (s.live.spec?.mode ?? '—')}</td>
          <td className={cell}>{s.kind === 'pending' ? (s.base.committed?.level ?? '—') : (s.live.spec?.level ?? '—')}</td>
          <td className={cell} data-testid={`fw-state-${id}`}>
            {s.kind === 'live' ? (
              'applied'
            ) : (
              <span className="text-[var(--color-warn)]">
                {s.base.committed === null ? 'removal committed, not applied yet' : 'committed, not applied yet'}
                {s.base.state === 'awaiting-approval' ? (
                  <>
                    {' — waits for approval'}
                    {s.base.pullRequestUrl ? (
                      <a className="ml-1 text-[var(--color-accent)]" href={s.base.pullRequestUrl} target="_blank" rel="noreferrer">
                        pull request
                      </a>
                    ) : null}
                  </>
                ) : null}
              </span>
            )}
          </td>
          <td className={cell} data-testid={`fw-ready-${id}`}>
            {readyText(live)}
            {live?.status?.reason ? <span className="ml-1 text-[var(--color-text-dim)]">({live.status.reason})</span> : null}
          </td>
          <td className={cell} data-testid={`fw-proof-${id}`}>
            {lastProofText(live)}
          </td>
        </>
      )}
      <td className={`${cell} whitespace-nowrap`}>
        {!row.writer ? (
          <span className="text-xs text-[var(--color-text-dim)]">{row.gateway.cluster}: written from the primary region</span>
        ) : (
          <button type="button" className={button} data-testid={`fw-edit-${id}`} onClick={() => onEdit(false)}>
            {hasFirewall ? 'Change' : 'Add'}
          </button>
        )}
        {row.writer && hasFirewall ? (
          <button type="button" className={`${button} ml-2`} data-testid={`fw-remove-${id}`} onClick={() => onEdit(true)}>
            Remove
          </button>
        ) : null}
      </td>
    </tr>
  )
}

interface DialogProps {
  sovereignId: string
  row: Row
  remove: boolean
  base: Base | undefined
  onBase: (b: Base) => void
  onClose: () => void
}

function FirewallDialog({ sovereignId, row, remove, base, onBase, onClose }: DialogProps) {
  const ns = row.gateway.metadata?.namespace ?? ''
  const name = row.gateway.metadata?.name ?? ''
  const live = row.state.kind === 'none' ? undefined : row.state.live
  const [choice, setChoice] = useState<Choice>(() => choiceOf(live, base))
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const options = useQuery({
    queryKey: ['firewall-options', sovereignId, ns, name],
    queryFn: () => fetchOptions(sovereignId, ns, name),
    enabled: !remove,
    retry: false,
    gcTime: 0,
  })
  const offered = (options.data ?? []).filter((o) => o.available)
  const refused = (options.data ?? []).filter((o) => !o.available)
  // A firewall whose implementation is not offered is never moved to another
  // one unasked: the select stays empty until the sovereign-admin chooses.
  const wanted = choice.implementation || offered[0]?.name
  const implementation = offered.find((o) => o.name === wanted)?.name ?? ''

  async function submit() {
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const res = await writeFirewall(sovereignId, ns, name, base, remove ? null : { ...choice, implementation })
      if (res.ok) {
        onBase(res.base)
        onClose()
        return
      }
      if (res.conflict) {
        onBase(res.conflict)
        setNotice(
          `Git holds another version of this firewall (${choiceText(res.conflict.committed)}). The next write is based on it: check the choice and ${remove ? 'remove' : 'save'} again.`,
        )
        return
      }
      setError(res.fields ? `${res.message} (${res.fields.join(', ')})` : res.message)
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(false)
    }
  }

  const select = 'mt-1 w-full rounded-md border border-[var(--color-border)] bg-[var(--color-bg)] px-2 py-1 text-sm text-[var(--color-text)]'
  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-black/40">
      <div role="dialog" aria-modal="true" aria-label={`Firewall of ${name}`} data-testid="fw-dialog" className="w-[28rem] rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)] p-5">
        <h3 className="mb-3 text-base font-semibold text-[var(--color-text-strong)]">
          {remove ? 'Remove the firewall of' : 'Firewall of'} {ns}/{name}
        </h3>
        {remove ? (
          <p className="text-sm text-[var(--color-text)]">One commit removes the web application firewall in front of this Gateway; the region applies it.</p>
        ) : (
          <div className="grid gap-3 text-sm text-[var(--color-text)]">
            <label>
              Implementation
              <select className={select} data-testid="fw-implementation" value={implementation} disabled={offered.length === 0} onChange={(e) => setChoice({ ...choice, implementation: e.target.value })}>
                {implementation === '' ? <option value="">{options.isPending ? 'loading…' : offered.length === 0 ? 'none available' : 'choose one'}</option> : null}
                {offered.map((o) => (
                  <option key={o.name} value={o.name}>
                    {o.name}
                  </option>
                ))}
              </select>
            </label>
            {options.error ? (
              <div className="text-[var(--color-danger)]" role="alert" data-testid="fw-options-error">
                The implementations cannot be read: {options.error.message}
              </div>
            ) : null}
            {refused.map((o) => (
              <p key={o.name} className="text-xs text-[var(--color-text-dim)]" data-testid={`fw-unavailable-${o.name}`}>
                {o.name} is not available here: {o.reason}
              </p>
            ))}
            <label>
              Mode
              <select className={select} data-testid="fw-mode" value={choice.mode} onChange={(e) => setChoice({ ...choice, mode: e.target.value })}>
                {MODES.map((v) => (
                  <option key={v} value={v}>
                    {v}
                  </option>
                ))}
              </select>
            </label>
            <label>
              Level
              <select className={select} data-testid="fw-level" value={choice.level} onChange={(e) => setChoice({ ...choice, level: Number(e.target.value) })}>
                {LEVELS.map((v) => (
                  <option key={v} value={v}>
                    {v}
                  </option>
                ))}
              </select>
            </label>
          </div>
        )}
        {notice ? (
          <div className="mt-3 text-sm text-[var(--color-warn)]" role="status" data-testid="fw-notice">
            {notice}
          </div>
        ) : null}
        {error ? (
          <div className="mt-3 text-sm text-[var(--color-danger)]" role="alert" data-testid="fw-write-error">
            {error}
          </div>
        ) : null}
        <div className="mt-4 flex justify-end gap-2">
          <button type="button" className={button} onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <button type="button" className={button} data-testid="fw-submit" onClick={() => void submit()} disabled={busy || (!remove && implementation === '')}>
            {remove ? 'Remove' : 'Save'}
          </button>
        </div>
        <p className="mt-3 text-xs text-[var(--color-text-dim)]">Ready and the last proof stay {NOT_PROVEN} until the hourly proof runs.</p>
      </div>
    </div>
  )
}
