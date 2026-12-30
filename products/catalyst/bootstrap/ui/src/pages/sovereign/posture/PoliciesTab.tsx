/**
 * PoliciesTab — screen S11 of the posture hub (CMP-072), Policies: which
 * guardrails are on, and what would enforcing one break?
 *
 * Route R6, one row per policy: the mode the values document in Git requests,
 * and for every region the mode that region's own engine carries (the only
 * source of "in force": a committed switch reads "requested, not yet in
 * force" until the engine carries it) and how many of the region's workloads
 * its own findings say would be refused under enforce. A region whose answer
 * is not known says so with the reason. The switch is a step in the page
 * (ModeDialog). The view is pushed by the compliance stream; a read that
 * fails says so.
 */
import { useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { errorSentence, targetOf, usePolicies, type ModeRegion, type PolicyRow } from './api'
import { ModeDialog } from './ModeDialog'
import type { Hub } from './PostureLayout'

/** What the row says of one region: the engine's answer against the request. */
function regionText(p: PolicyRow, r: ModeRegion): string {
  switch (r.state) {
    case 'in-force':
      return `${r.region}: ${r.mode}, in force`
    case 'requested':
      return `${r.region}: ${p.requested} requested, not yet in force (the engine carries ${r.mode})`
    case 'default':
      return `${r.region}: ${r.mode}, the chart's default`
  }
  return `${r.region}: not known — ${r.mode ? `the engine carries ${r.mode}; ${p.requestedReason}` : r.modeReason}`
}

export function PoliciesTab({ hub }: { hub: Hub }) {
  const view = usePolicies(hub.sov)
  const qc = useQueryClient()
  const [open, setOpen] = useState('')
  const [done, setDone] = useState('')
  if (view.error) return <p data-testid="posture-error" className="text-sm text-[var(--color-text-dim)]">{errorSentence(view.error)}</p>
  if (!view.data) return <p data-testid="posture-policies-reading" className="text-sm text-[var(--color-text-dim)]">Reading the policies…</p>
  const rows = view.data.filter((p) => p.regions !== null && p.regions !== undefined)
  if (rows.length === 0) {
    return (
      <p data-testid="posture-policies-none" className="text-sm text-[var(--color-text-dim)]">
        {view.data.length ? 'The API of this Sovereign does not give the mode of its policies by region.' : 'The API lists no policy of this Sovereign.'}
      </p>
    )
  }
  const reread = () => void qc.invalidateQueries({ queryKey: ['posture', hub.sov, 'policies'] })
  const opened = rows.find((p) => p.name === open)
  return (
    <div data-testid="posture-policies">
      {done ? <p data-testid="posture-policies-done" className="mb-2 text-sm">{done}</p> : null}
      {opened ? (
        <ModeDialog
          sov={hub.sov}
          policy={opened}
          onCancel={() => setOpen('')}
          onStale={reread}
          onDone={(s) => {
            setOpen('')
            setDone(s)
            reread()
          }}
        />
      ) : null}
      <table className="w-full text-xs">
        <thead>
          <tr>
            <th>Policy</th>
            <th>Requested in Git</th>
            <th>Mode by region</th>
            <th>Would refuse now</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {rows.map((p) => (
            <tr key={p.name} data-testid="posture-policies-row" data-key={p.name}>
              <td>{p.title || p.name}</td>
              <td data-testid="posture-policies-requested">{p.requested ?? (p.requestedReason ? `not known — ${p.requestedReason}` : "none: the chart's default")}</td>
              <td>
                {(p.regions ?? []).map((r) => <div key={r.region} data-testid="posture-policies-region">{regionText(p, r)}</div>)}
              </td>
              <td>
                {(p.regions ?? []).map((r) => (
                  <div key={r.region} data-testid="posture-policies-failing">{r.region}: {r.failing === null ? `not known — ${r.failingReason}` : r.failing}</div>
                ))}
              </td>
              <td>
                {p.switchable ? (
                  <button type="button" data-testid="posture-policies-switch" onClick={() => { setDone(''); setOpen(p.name) }}>
                    Switch to {targetOf(p)}
                  </button>
                ) : (
                  <span data-testid="posture-policies-fixed">The model fixes this mode.</span>
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}
