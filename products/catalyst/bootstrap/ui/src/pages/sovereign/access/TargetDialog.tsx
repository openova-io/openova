/**
 * TargetDialog.tsx — adds or edits an AccessTarget through
 * PUT /access/targets/{ns}/{name}. The route replaces the whole spec and an
 * edit cannot send the version of the file it read (no read route returns
 * it), so an edit reads the full object again just before the save and lays
 * over it ONLY the fields the person changed in the dialog: every other field,
 * recording, controls, break-glass and any field the dialog does not show, is
 * sent exactly as read, so a change another admin made since the dialog
 * opened stays. An add sends If-Match: absent, so it never replaces a target
 * that exists.
 */

import { useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { AccessError, durationMs, getTargetObject, putTarget, sentenceOf, type AccessTargetRow, type AccessTargetSpec } from './access.api'

/** Who may ask: developer or above. Who approves: the definition allows operator, admin and owner. */
const REQUESTER_TIERS = ['developer', 'operator', 'admin', 'owner']
const APPROVER_TIERS = ['operator', 'admin', 'owner']
const NAME = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/

interface Draft {
  namespace: string
  name: string
  displayName: string
  selector: string
  required: boolean
  count: string
  approverMinTier: string
  requesterMinTier: string
  maxDuration: string
}

function draftOf(t?: AccessTargetRow): Draft {
  return {
    namespace: t?.namespace ?? '',
    name: t?.name ?? '',
    displayName: t?.displayName ?? '',
    selector: Object.entries(t?.selector ?? {})
      .map(([k, v]) => `${k}=${v}`)
      .join('\n'),
    required: t ? t.approvalRequired : true,
    count: String(t?.approvalCount || 1),
    approverMinTier: t?.approverMinTier || 'admin',
    requesterMinTier: t?.requesterMinTier || 'admin',
    maxDuration: t?.maxDuration || '1h',
  }
}

/** The pod labels of the text, one key=value a line; null when a line is not one. */
function parseSelector(text: string): Record<string, string> | null {
  const out: Record<string, string> = {}
  for (const line of text.split('\n').map((l) => l.trim()).filter(Boolean)) {
    const i = line.indexOf('=')
    if (i <= 0 || i === line.length - 1) return null
    out[line.slice(0, i).trim()] = line.slice(i + 1).trim()
  }
  return Object.keys(out).length > 0 ? out : null
}

function problems(d: Draft): string[] {
  const out: string[] = []
  if (!NAME.test(d.namespace)) out.push('The namespace is a lower-case name.')
  if (!NAME.test(d.name)) out.push('The name is a lower-case name of letters, digits and dashes.')
  if (!parseSelector(d.selector)) out.push('The pods are named by at least one label, one key=value a line.')
  const ms = durationMs(d.maxDuration)
  if (ms < 5 * 60_000 || ms > 12 * 3_600_000) out.push('The longest window is between 5m and 12h, written like 30m or 2h.')
  const n = Number(d.count)
  if (d.required && (!Number.isInteger(n) || n < 1 || n > 5)) out.push('The number of approvals is between 1 and 5.')
  return out
}

/** The spec of an add: the fields of the dialog. */
function specOf(d: Draft): AccessTargetSpec {
  const spec: AccessTargetSpec = {
    kind: 'pod',
    pod: { selector: parseSelector(d.selector) ?? {} },
    policy: {
      approval: { required: d.required, ...(d.required ? { count: Number(d.count) } : {}), approvers: { minTier: d.approverMinTier } },
      maxDuration: d.maxDuration.trim(),
      requesters: { minTier: d.requesterMinTier },
    },
  }
  const shown = d.displayName.trim()
  if (shown !== '') spec.displayName = shown
  return spec
}

/**
 * The spec of an edit: the spec as read just before the save, with only the
 * fields changed since the dialog opened (was) laid over it.
 */
function changedOver(current: AccessTargetSpec, was: Draft, d: Draft): AccessTargetSpec {
  const spec = JSON.parse(JSON.stringify(current)) as AccessTargetSpec
  const policy = () => (spec.policy ??= {})
  const approval = () => (policy().approval ??= {})
  if (d.displayName.trim() !== was.displayName.trim()) {
    const shown = d.displayName.trim()
    if (shown === '') delete spec.displayName
    else spec.displayName = shown
  }
  if (d.selector !== was.selector) spec.pod = { ...(spec.pod ?? {}), selector: parseSelector(d.selector) ?? {} }
  if (d.required !== was.required) approval().required = d.required
  // Turning approval on writes the count the dialog shows with it.
  if (d.required && (d.count !== was.count || !was.required)) approval().count = Number(d.count)
  if (d.approverMinTier !== was.approverMinTier) {
    const a = approval()
    a.approvers = { ...(a.approvers ?? {}), minTier: d.approverMinTier }
  }
  if (d.requesterMinTier !== was.requesterMinTier) {
    const p = policy()
    p.requesters = { ...(p.requesters ?? {}), minTier: d.requesterMinTier }
  }
  if (d.maxDuration.trim() !== was.maxDuration.trim()) policy().maxDuration = d.maxDuration.trim()
  return spec
}

export function TargetDialog({ id, target, onClose, onSaved }: { id: string; target?: AccessTargetRow; onClose: () => void; onSaved: () => void }) {
  const [d, setD] = useState<Draft>(() => draftOf(target))
  // The fields as the dialog opened: a save writes only those that differ from them.
  const [was] = useState<Draft>(() => draftOf(target))
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const [shown, setShown] = useState(false)
  const errs = problems(d)
  const set = <K extends keyof Draft>(k: K, v: Draft[K]) => setD((p) => ({ ...p, [k]: v }))

  const save = async () => {
    setShown(true)
    if (errs.length > 0) return
    setBusy(true)
    setFailed('')
    try {
      const spec = target ? changedOver((await getTargetObject(id, d.namespace, d.name)).spec, was, d) : specOf(d)
      await putTarget(id, d.namespace, d.name, spec, !target)
      onSaved()
      onClose()
    } catch (e) {
      if (!target && e instanceof AccessError && e.status === 409) setFailed(`A target ${d.namespace}/${d.name} exists: edit it from its row.`)
      else if (target && e instanceof AccessError && e.code === 'intent-not-ready') setFailed('The last change to this target is not applied yet. Try again in a moment.')
      else setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }

  const field = 'w-full rounded border border-[var(--color-border)] bg-[var(--color-bg)] p-1'
  const label = 'block text-xs text-[var(--color-text-dim)]'
  return (
    <ModalShell
      id="access-target"
      open
      title={target ? `Edit target ${target.namespace}/${target.name}` : 'Add a target'}
      subtitle="A target names the pods a person may ask to reach, who may ask, and who approves."
      onClose={onClose}
      primary={{ label: 'Save', onClick: () => void save(), loading: busy, disabled: busy }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      <div className="space-y-2 text-sm">
        <label className="block">
          <span className={label}>Namespace</span>
          <input data-testid="access-target-namespace" className={field} value={d.namespace} disabled={!!target} onChange={(e) => set('namespace', e.target.value)} />
        </label>
        <label className="block">
          <span className={label}>Name</span>
          <input data-testid="access-target-name" className={field} value={d.name} disabled={!!target} onChange={(e) => set('name', e.target.value)} />
        </label>
        <label className="block">
          <span className={label}>Display name (optional)</span>
          <input data-testid="access-target-display" className={field} value={d.displayName} onChange={(e) => set('displayName', e.target.value)} />
        </label>
        <label className="block">
          <span className={label}>Pods: one label key=value a line</span>
          <textarea data-testid="access-target-selector" rows={2} className={field} value={d.selector} onChange={(e) => set('selector', e.target.value)} />
        </label>
        <label className="flex items-center gap-2">
          <input type="checkbox" data-testid="access-target-required" checked={d.required} onChange={(e) => set('required', e.target.checked)} />
          <span>A request needs approval</span>
        </label>
        {d.required ? (
          <label className="block">
            <span className={label}>Approvals needed</span>
            <input data-testid="access-target-count" type="number" min={1} max={5} className={field} value={d.count} onChange={(e) => set('count', e.target.value)} />
          </label>
        ) : null}
        <label className="block">
          <span className={label}>Who approves: this tier or above</span>
          <select data-testid="access-target-approver-tier" className={field} value={d.approverMinTier} onChange={(e) => set('approverMinTier', e.target.value)}>
            {APPROVER_TIERS.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        </label>
        <label className="block">
          <span className={label}>Who may ask: this tier or above</span>
          <select data-testid="access-target-requester-tier" className={field} value={d.requesterMinTier} onChange={(e) => set('requesterMinTier', e.target.value)}>
            {REQUESTER_TIERS.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        </label>
        <label className="block">
          <span className={label}>Longest window (5m to 12h)</span>
          <input data-testid="access-target-max" className={field} value={d.maxDuration} onChange={(e) => set('maxDuration', e.target.value)} />
        </label>
        {shown && errs.length > 0 ? (
          <ul data-testid="access-target-problems" className="list-disc pl-4 text-xs">
            {errs.map((p) => (
              <li key={p}>{p}</li>
            ))}
          </ul>
        ) : null}
        {failed ? (
          <p data-testid="access-target-failed" className="text-xs">
            {failed}
          </p>
        ) : null}
      </div>
    </ModalShell>
  )
}
