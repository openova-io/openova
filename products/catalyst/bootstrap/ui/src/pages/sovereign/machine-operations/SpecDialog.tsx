/**
 * SpecDialog.tsx — adds an object of a Machine operations tab, or edits the
 * spec of one, through PUT /sovereign/machine-ops/{plural}/catalyst-infra/{name}.
 * The spec is edited as one JSON object; the route checks it against the
 * schema of the kind and answers the fields it refuses.
 *
 * An add starts from the tab's template and sends If-Match: absent, so it
 * never replaces an object that any region folder holds, applied or not. An
 * edit starts from the spec of the row's own region copy and, just before the
 * save, reads that copy again: when its spec differs from the one the dialog
 * opened with, someone else changed the object and nothing is saved. The save
 * then sends the change-id of that copy as If-Match, and the route compares it
 * with the copy of every region folder in Git: a change committed and not yet
 * applied carries another change-id, so the route answers 409 conflict and a
 * save never overwrites a change the person did not see.
 */

import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ModalShell } from '@/components/CrudModals/_shared'
import {
  ABSENT,
  CHANGED,
  MachineOpsError,
  canonical,
  changeIdOf,
  getObject,
  nameProblem,
  parseSpec,
  putSpec,
  sentenceOf,
  type Committed,
  type OpsObject,
  type Tab,
} from './machineOps.api'

function pretty(spec: unknown): string {
  return JSON.stringify(spec ?? {}, null, 2)
}

export function SpecDialog({
  id,
  tab,
  name,
  cluster,
  onClose,
  onSaved,
}: {
  id: string
  tab: Tab
  /** The object an edit changes; absent for an add. */
  name?: string
  /** The cluster whose copy an edit reads (the row's region); absent when one cluster answered the list. */
  cluster?: string
  onClose: () => void
  onSaved: (c: Committed) => void
}) {
  const edit = name !== undefined
  const holder = cluster || id
  const base = useQuery({
    queryKey: ['machine-ops-object', holder, tab.kind, name ?? ''],
    queryFn: () => getObject(holder, tab.kind, name ?? ''),
    enabled: edit,
    retry: false,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
  })
  const [newName, setNewName] = useState('')
  // What the person typed; until then the spec the dialog opened with.
  const [typed, setTyped] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const [shown, setShown] = useState(false)

  const opened = edit ? (base.data ? pretty(base.data.spec) : '') : pretty(tab.template?.spec)
  const text = typed ?? opened
  const target = edit ? (name ?? '') : newName.trim()
  const parsed = parseSpec(text)
  const problems = [...(edit ? [] : [nameProblem(target)]), parsed.problem].filter((p) => p !== '')
  const ready = !edit || !!base.data

  const save = async () => {
    setShown(true)
    if (problems.length > 0 || !parsed.spec || tab.plural === null) return
    setBusy(true)
    setFailed('')
    try {
      let ifMatch = ABSENT
      if (edit) {
        let now: OpsObject
        try {
          now = await getObject(holder, tab.kind, target)
        } catch (e) {
          if (e instanceof MachineOpsError && e.status === 404) {
            setFailed(CHANGED)
            return
          }
          throw e
        }
        ifMatch = changeIdOf(now)
        // A copy without a change-id is not the one the routes wrote; the edit has nothing to match.
        if (ifMatch === '' || canonical(now.spec ?? {}) !== canonical(base.data?.spec ?? {})) {
          setFailed(CHANGED)
          return
        }
      }
      const c = await putSpec(tab.plural, target, parsed.spec, ifMatch)
      onSaved(c)
      onClose()
    } catch (e) {
      const conflict = e instanceof MachineOpsError && e.status === 409 && e.code === 'conflict'
      if (conflict && edit) setFailed(CHANGED)
      else if (conflict) setFailed(`A ${tab.noun} ${target} exists, or is committed and not yet applied: edit it from its row.`)
      else setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }

  const field = 'w-full rounded border border-[var(--color-border)] bg-[var(--color-bg)] p-1'
  const label = 'block text-xs text-[var(--color-text-dim)]'
  let content
  if (edit && base.isLoading) {
    content = (
      <p data-testid="machine-ops-spec-loading" className="text-sm text-[var(--color-text-dim)]">
        Reading the {tab.noun}…
      </p>
    )
  } else if (edit && base.error) {
    content = (
      <p data-testid="machine-ops-spec-read-failed" className="text-sm text-[var(--color-text)]">
        The {tab.noun} could not be read: {sentenceOf(base.error)}
      </p>
    )
  } else {
    content = (
      <div className="space-y-2 text-sm">
        {edit ? null : (
          <label className="block">
            <span className={label}>Name</span>
            <input data-testid="machine-ops-spec-name" className={field} value={newName} onChange={(e) => setNewName(e.target.value)} />
          </label>
        )}
        <label className="block">
          <span className={label}>Spec (one JSON object)</span>
          <textarea data-testid="machine-ops-spec-text" rows={14} className={`${field} font-mono text-xs`} value={text} onChange={(e) => setTyped(e.target.value)} />
        </label>
        {tab.template ? (
          <p data-testid="machine-ops-spec-hint" className="text-xs text-[var(--color-text-dim)]">
            {tab.template.hint}
          </p>
        ) : null}
        {shown && problems.length > 0 ? (
          <ul data-testid="machine-ops-spec-problems" className="list-disc pl-4 text-xs">
            {problems.map((p) => (
              <li key={p}>{p}</li>
            ))}
          </ul>
        ) : null}
        {failed ? (
          <p data-testid="machine-ops-spec-failed" className="text-xs">
            {failed}
          </p>
        ) : null}
      </div>
    )
  }

  return (
    <ModalShell
      id="machine-ops-spec"
      open
      title={edit ? `Edit ${tab.noun} ${target}` : `New ${tab.noun}`}
      subtitle="The change is committed into the folder of every region; each region applies it on its next reconcile."
      onClose={onClose}
      primary={{ label: 'Save', onClick: () => void save(), loading: busy, disabled: busy || !ready }}
      secondary={{ label: 'Cancel', onClick: onClose }}
    >
      {content}
    </ModalShell>
  )
}
