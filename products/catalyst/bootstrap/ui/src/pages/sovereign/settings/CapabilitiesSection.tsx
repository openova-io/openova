/**
 * CapabilitiesSection — the catalogue choices of the Sovereign, rendered inside the SettingsPage
 * `<SectionCard id="capabilities">` anchor (SVC-300). Not a tab, no sub-page, no menu entry.
 *
 * For each capability the sovereign-admin may set a choice: which implementations are offered, which one is
 * the default, and whether an Organization may pick another offered one (allowed) or not (fixed). A capability
 * without a choice offers every installed implementation. Save sends the whole set to
 * PUT /api/v1/catalog/policy, which commits it to the Sovereign's GitOps repository; the answer is "applied"
 * (200) or "committed" (202, Flux has not applied it yet).
 *
 * The section shows "none" only after both reads succeeded and came back empty; a failed read shows its
 * reason and a retry, never an empty list.
 */

import { useCallback, useEffect, useMemo, useState } from 'react'
import { AlertTriangle, CheckCircle2, Loader2 } from 'lucide-react'
import {
  getCatalogPolicy,
  listCapabilities,
  putCatalogPolicy,
  type CapabilityItem,
  type CatalogChoice,
} from '@/lib/catalog.api'
import { choiceProblem } from './catalogChoice'

type Load =
  | { status: 'loading' }
  | { status: 'failed'; message: string }
  | { status: 'loaded'; items: CapabilityItem[] }

type Save =
  | { status: 'idle' }
  | { status: 'saving' }
  | { status: 'applied' }
  | { status: 'committed' }
  | { status: 'error'; message: string }

/** Choices by capability name; a capability without an entry has no choice set. */
type Choices = Record<string, CatalogChoice>

function toPolicy(choices: Choices) {
  return {
    capabilities: Object.keys(choices)
      .sort()
      .map((name) => ({ ...choices[name], offered: [...choices[name].offered].sort() })),
  }
}

export function CapabilitiesSection() {
  const [load, setLoad] = useState<Load>({ status: 'loading' })
  const [saved, setSaved] = useState<Choices>({})
  const [choices, setChoices] = useState<Choices>({})
  const [save, setSave] = useState<Save>({ status: 'idle' })

  // fetchChoices reads both documents; its state changes happen in the answer's callbacks only.
  const fetchChoices = useCallback(() => {
    let cancelled = false
    Promise.all([getCatalogPolicy(), listCapabilities()])
      .then(([policy, items]) => {
        if (cancelled) return
        const byName: Choices = {}
        for (const c of policy.capabilities) {
          byName[c.name] = { ...c, organizationChoice: c.organizationChoice ?? 'allowed' }
        }
        setSaved(byName)
        setChoices(byName)
        setLoad({ status: 'loaded', items })
      })
      .catch((err: unknown) => {
        if (cancelled) return
        setLoad({ status: 'failed', message: err instanceof Error ? err.message : String(err) })
      })
    return () => {
      cancelled = true
    }
  }, [])

  useEffect(() => fetchChoices(), [fetchChoices])

  function retry() {
    setLoad({ status: 'loading' })
    fetchChoices()
  }

  const dirty = useMemo(
    () => JSON.stringify(toPolicy(choices)) !== JSON.stringify(toPolicy(saved)),
    [choices, saved],
  )
  const problems = Object.values(choices).map(choiceProblem).filter(Boolean)
  const canSave = load.status === 'loaded' && dirty && problems.length === 0 && save.status !== 'saving'

  function update(name: string, change: (c: CatalogChoice) => CatalogChoice) {
    setChoices((prev) => ({ ...prev, [name]: change(prev[name]) }))
    setSave({ status: 'idle' })
  }

  function toggleSet(item: CapabilityItem, on: boolean) {
    setChoices((prev) => {
      const next = { ...prev }
      if (on) {
        next[item.name] = {
          name: item.name,
          offered: item.implementations.map((i) => i.blueprint),
          default: item.default,
          organizationChoice: item.organizationChoice ?? 'allowed',
        }
      } else {
        delete next[item.name]
      }
      return next
    })
    setSave({ status: 'idle' })
  }

  async function handleSave() {
    if (!canSave) return
    setSave({ status: 'saving' })
    try {
      const { applied } = await putCatalogPolicy(toPolicy(choices))
      setSaved(choices)
      setSave({ status: applied ? 'applied' : 'committed' })
    } catch (err) {
      setSave({ status: 'error', message: err instanceof Error ? err.message : String(err) })
    }
  }

  if (load.status === 'loading') {
    return (
      <div className="flex items-center gap-2 text-xs text-[var(--color-text-dim)]" data-testid="settings-capabilities-loading">
        <Loader2 className="h-3.5 w-3.5 animate-spin" /> Reading the catalogue choices…
      </div>
    )
  }
  if (load.status === 'failed') {
    return (
      <div className="flex flex-wrap items-center gap-3 text-xs text-[var(--color-error)]" data-testid="settings-capabilities-failed">
        <AlertTriangle className="h-3.5 w-3.5" />
        <span data-testid="settings-capabilities-failed-reason">Could not read the catalogue choices: {load.message}</span>
        <button
          type="button"
          onClick={retry}
          className="rounded-md border border-[var(--color-border)] px-3 py-1 text-xs text-[var(--color-text)]"
          data-testid="settings-capabilities-retry"
        >
          Retry
        </button>
      </div>
    )
  }
  if (load.items.length === 0) {
    return (
      <p className="text-sm text-[var(--color-text-dim)]" data-testid="settings-capabilities-empty">
        This Sovereign&apos;s catalogue declares no capability, so there is no choice to set.
      </p>
    )
  }

  return (
    <div data-testid="settings-capabilities-section">
      <ul className="space-y-4">
        {load.items.map((item) => {
          const choice = choices[item.name]
          const problem = choice ? choiceProblem(choice) : ''
          return (
            <li key={item.name} className="rounded-md border border-[var(--color-border)] p-4" data-testid={`settings-capability-${item.name}`}>
              <label className="flex items-center gap-2 text-sm font-medium text-[var(--color-text-strong)]">
                <input
                  type="checkbox"
                  checked={!!choice}
                  onChange={(e) => toggleSet(item, e.target.checked)}
                  data-testid={`settings-capability-${item.name}-set`}
                />
                {item.title || item.name}
              </label>
              {!choice ? (
                <p className="mt-1 text-xs text-[var(--color-text-dim)]">No choice set: every installed implementation is offered.</p>
              ) : (
                <div className="mt-3 space-y-3">
                  <fieldset>
                    <legend className="text-xs text-[var(--color-text-dim)]">Offered implementations</legend>
                    {item.implementations.map((im) => (
                      <label key={im.blueprint} className="mr-4 inline-flex items-center gap-1 text-sm text-[var(--color-text)]">
                        <input
                          type="checkbox"
                          checked={choice.offered.includes(im.blueprint)}
                          onChange={(e) =>
                            update(item.name, (c) => ({
                              ...c,
                              offered: e.target.checked
                                ? [...c.offered, im.blueprint]
                                : c.offered.filter((b) => b !== im.blueprint),
                            }))
                          }
                          data-testid={`settings-capability-${item.name}-offer-${im.blueprint}`}
                        />
                        {im.title || im.blueprint}
                        {!im.available && im.unavailableReason ? (
                          <span className="text-xs text-[var(--color-text-dimmer)]"> ({im.unavailableReason})</span>
                        ) : null}
                      </label>
                    ))}
                  </fieldset>
                  <div className="flex flex-wrap gap-4">
                    <label className="text-xs text-[var(--color-text-dim)]">
                      Default{' '}
                      <select
                        value={choice.default}
                        onChange={(e) => update(item.name, (c) => ({ ...c, default: e.target.value }))}
                        className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg)] px-2 py-1 text-sm"
                        data-testid={`settings-capability-${item.name}-default`}
                      >
                        {choice.offered.includes(choice.default) ? null : <option value={choice.default}>{choice.default}</option>}
                        {choice.offered.map((b) => (
                          <option key={b} value={b}>
                            {b}
                          </option>
                        ))}
                      </select>
                    </label>
                    <label className="text-xs text-[var(--color-text-dim)]">
                      An Organization{' '}
                      <select
                        value={choice.organizationChoice}
                        onChange={(e) =>
                          update(item.name, (c) => ({ ...c, organizationChoice: e.target.value as 'allowed' | 'fixed' }))
                        }
                        className="rounded-md border border-[var(--color-border)] bg-[var(--color-bg)] px-2 py-1 text-sm"
                        data-testid={`settings-capability-${item.name}-choice`}
                      >
                        <option value="allowed">may pick another offered one</option>
                        <option value="fixed">always gets the default</option>
                      </select>
                    </label>
                  </div>
                  {problem ? (
                    <p className="text-xs text-[var(--color-error)]" data-testid={`settings-capability-${item.name}-problem`}>
                      {problem}
                    </p>
                  ) : null}
                </div>
              )}
            </li>
          )
        })}
      </ul>
      <div className="mt-6 flex flex-wrap items-center justify-between gap-4 border-t border-[var(--color-border)] pt-4">
        <SaveStatus save={save} />
        <button
          type="button"
          onClick={handleSave}
          disabled={!canSave}
          className="rounded-md bg-[var(--color-accent)] px-4 py-2 text-sm font-semibold text-white disabled:cursor-not-allowed disabled:opacity-50"
          data-testid="settings-capabilities-save"
        >
          {save.status === 'saving' ? 'Saving…' : 'Save'}
        </button>
      </div>
    </div>
  )
}

function SaveStatus({ save }: { save: Save }) {
  switch (save.status) {
    case 'saving':
      return (
        <span className="flex items-center gap-2 text-xs text-[var(--color-text-dim)]" data-testid="settings-capabilities-status-saving">
          <Loader2 className="h-3.5 w-3.5 animate-spin" /> Committing the choices…
        </span>
      )
    case 'applied':
      return (
        <span className="flex items-center gap-2 text-xs text-[var(--color-success)]" data-testid="settings-capabilities-status-applied">
          <CheckCircle2 className="h-3.5 w-3.5" /> Saved and applied.
        </span>
      )
    case 'committed':
      return (
        <span className="flex items-center gap-2 text-xs text-[var(--color-text-dim)]" data-testid="settings-capabilities-status-committed">
          <CheckCircle2 className="h-3.5 w-3.5" /> Committed; Flux has not applied it yet.
        </span>
      )
    case 'error':
      return (
        <span className="flex items-center gap-2 text-xs text-[var(--color-error)]" data-testid="settings-capabilities-status-error">
          <AlertTriangle className="h-3.5 w-3.5" /> {save.message}
        </span>
      )
    default:
      return <span className="text-xs text-[var(--color-text-dim)]" data-testid="settings-capabilities-status-idle" />
  }
}
