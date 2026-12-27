/**
 * OrganizationSettingsPage: the settings of the session's own Organization
 * (ACC-623), shown at /settings of an Organization's console.
 *
 * An owner changes the name and the kind of environment a new application
 * gets; everyone else of the Organization reads them. What the installation
 * decides (address, plan) is shown and not editable. The API decides both the
 * Organization and the right to change it; `canEdit` only spares a person a
 * form that would be refused.
 */
import { useState } from 'react'
import type { FormEvent, ReactNode } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useLiveQuery } from '@/lib/useLiveQuery'
import { getOrgSettings, putOrgSettings } from './org.api'
import type { OrgSettings, OrgSettingsChange } from './org.api'

const KEY = ['org-settings']

const ENVIRONMENT_TYPES: readonly { value: string; label: string }[] = [
  { value: 'prod', label: 'Production' },
  { value: 'stg', label: 'Staging' },
  { value: 'uat', label: 'Acceptance' },
  { value: 'dev', label: 'Development' },
  { value: 'poc', label: 'Trial' },
]

const FIELD =
  'w-full rounded-md border border-[var(--color-border)] bg-[var(--color-input)] px-3 py-2 text-sm'
const DIM = 'text-sm text-[var(--color-text-dim)]'

/** Whether the settings as read lack a part of `change`. */
function notYetRead(change: OrgSettingsChange | null, now: OrgSettings | undefined): boolean {
  if (!change || !now) return false
  return (
    (change.displayName !== undefined && change.displayName !== now.displayName) ||
    (change.defaultEnvironmentType !== undefined && change.defaultEnvironmentType !== now.defaultEnvironmentType)
  )
}

function environmentLabel(value: string): string {
  return ENVIRONMENT_TYPES.find((t) => t.value === value)?.label ?? value
}

function Fact({ id, label, children }: { id: string; label: string; children: ReactNode }) {
  return (
    <div>
      <dt className={DIM}>{label}</dt>
      <dd className="text-sm" data-testid={`org-settings-${id}`}>
        {children}
      </dd>
    </div>
  )
}

export function OrganizationSettingsPage() {
  const client = useQueryClient()
  const [draft, setDraft] = useState<OrgSettingsChange>({})
  const [accepted, setAccepted] = useState<OrgSettingsChange | null>(null)
  // The settings are read from the record, which is ahead of the installation:
  // only the answer to the change says whether it is in effect.
  const [inEffect, setInEffect] = useState(false)

  const settings = useLiveQuery({
    queryKey: KEY,
    queryFn: getOrgSettings,
    sovereignId: '',
    kinds: ['organization'],
  })
  const save = useMutation({
    mutationFn: putOrgSettings,
    onSuccess: (applied, change) => {
      setAccepted(change)
      setInEffect(applied !== null)
      if (!applied) return client.invalidateQueries({ queryKey: KEY })
      client.setQueryData(KEY, applied)
      setDraft({})
    },
  })

  const now = settings.data
  if (!now) {
    return settings.isError ? (
      <p role="alert" className="text-sm" data-testid="org-settings-error">
        The settings of this Organization could not be read: {settings.error.message}
      </p>
    ) : (
      <p className={DIM} data-testid="org-settings-loading">
        Loading…
      </p>
    )
  }

  const displayName = draft.displayName ?? now.displayName
  const environmentType = draft.defaultEnvironmentType ?? now.defaultEnvironmentType
  const change: OrgSettingsChange = {}
  if (displayName.trim() !== now.displayName) change.displayName = displayName.trim()
  if (environmentType !== now.defaultEnvironmentType) change.defaultEnvironmentType = environmentType
  const applying = notYetRead(accepted, now)
  const ready = Object.keys(change).length > 0 && displayName.trim() !== '' && !save.isPending && !applying

  function submit(e: FormEvent) {
    e.preventDefault()
    if (ready) save.mutate(change)
  }

  return (
    <div className="flex max-w-xl flex-col gap-6" data-testid="org-settings">
      {now.canEdit ? (
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <label className="flex flex-col gap-1">
            <span className={DIM}>Name of the Organization</span>
            <input
              className={FIELD}
              value={displayName}
              maxLength={128}
              onChange={(e) => setDraft((d) => ({ ...d, displayName: e.target.value }))}
              data-testid="org-settings-display-name"
            />
          </label>
          <label className="flex flex-col gap-1">
            <span className={DIM}>Environment of a new application</span>
            <select
              className={FIELD}
              value={environmentType}
              onChange={(e) => setDraft((d) => ({ ...d, defaultEnvironmentType: e.target.value }))}
              data-testid="org-settings-environment-type"
            >
              {environmentType === '' ? <option value="">Not chosen</option> : null}
              {ENVIRONMENT_TYPES.map((t) => (
                <option key={t.value} value={t.value}>
                  {t.label}
                </option>
              ))}
            </select>
            {change.defaultEnvironmentType ? (
              <span className={DIM} data-testid="org-settings-environment-type-hint">
                Your Organization gets an environment of this type if it has none. The one it has stays.
              </span>
            ) : null}
          </label>
          <div>
            <button
              type="submit"
              disabled={!ready}
              className="rounded-md bg-[var(--color-accent)] px-4 py-2 text-sm font-medium text-white disabled:opacity-50"
              data-testid="org-settings-save"
            >
              {save.isPending ? 'Saving…' : 'Save'}
            </button>
          </div>
          {save.isError ? (
            <p role="alert" className="text-sm" data-testid="org-settings-save-error">
              Not saved: {save.error.message}
            </p>
          ) : applying ? (
            <p role="status" className={DIM} data-testid="org-settings-applying">
              The change is recorded and is being applied.
            </p>
          ) : accepted ? (
            <p role="status" className={DIM} data-testid="org-settings-saved">
              {inEffect ? 'Saved.' : 'Saved. The change takes effect within a few minutes.'}
            </p>
          ) : null}
        </form>
      ) : (
        <>
          <p className={DIM} data-testid="org-settings-read-only">
            {now.role === 'owner'
              ? 'This Organization is being set up or removed. Its settings cannot be changed now.'
              : 'Only an owner of this Organization changes its settings.'}
          </p>
          <dl className="flex flex-col gap-4">
            <Fact id="display-name-value" label="Name of the Organization">
              {now.displayName}
            </Fact>
            <Fact id="environment-type-value" label="Environment of a new application">
              {environmentLabel(now.defaultEnvironmentType) || 'Not chosen'}
            </Fact>
          </dl>
        </>
      )}
      <dl className="flex flex-col gap-4">
        <Fact id="slug" label="Short name">
          {now.slug}
        </Fact>
        {now.address ? (
          <Fact id="address" label="Address">
            {now.address}
          </Fact>
        ) : null}
        {now.tier ? (
          <Fact id="tier" label="Tier">
            {now.tier}
          </Fact>
        ) : null}
      </dl>
    </div>
  )
}
