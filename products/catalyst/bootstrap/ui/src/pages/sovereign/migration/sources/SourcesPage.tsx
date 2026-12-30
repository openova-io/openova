/**
 * SourcesPage.tsx — the sources of machines to migrate: each one's type, its
 * address, its Ready state with the reason, the credential epoch it names and
 * the server product it reported. New source and Set login open dialogs; the
 * page holds no form.
 */
import { useState } from 'react'
import { meSentence, useMe } from '@/pages/sovereign/posture/decisions'
import { conditionOf, sentenceOf, str, useMigrationList, useRefreshMigration } from './migration.api'
import { SourceDialog } from './SourceDialog'
import { CredentialDialog } from './CredentialDialog'
import { buttonClass, cellClass, headClass, primaryClass, rowClass } from './fields'
import { epochOf, proposedEpoch, sourceCells, type CredentialTarget } from './model'

export const NOT_AN_ADMIN = 'Only a sovereign-admin of tier admin or owner changes the migration objects.'
export const READING_RIGHTS = 'Reading who you are…'

const HEADS = ['Name', 'Type', 'Address', 'Ready', 'Credential', 'Server', '']

export function SourcesPage({ sovereignId }: { sovereignId: string }) {
  const q = useMigrationList(sovereignId, 'sourceprovider')
  const me = useMe()
  const refresh = useRefreshMigration()
  const [creating, setCreating] = useState(false)
  const [login, setLogin] = useState<CredentialTarget | null>(null)
  const may = me.data?.approver === true
  const why = me.isError ? meSentence(me.error) : may ? undefined : me.isLoading ? READING_RIGHTS : NOT_AN_ADMIN

  let body
  if (q.isLoading) body = <p data-testid="migration-sources-loading" className="text-sm text-[var(--color-text-dim)]">Reading the sources…</p>
  else if (q.isError)
    body = (
      <div data-testid="migration-sources-error" role="alert" className="text-sm">
        <p>The list could not be read: {sentenceOf(q.error)}</p>
        <button type="button" className={buttonClass} onClick={() => void q.refetch()}>
          Read again
        </button>
      </div>
    )
  else if (!q.data?.length)
    body = (
      <p data-testid="migration-sources-empty" className="text-sm text-[var(--color-text-dim)]">
        No source is registered. A source is a vCenter server, or disk image files fetched by address.
      </p>
    )
  else
    body = (
      <table data-testid="migration-sources-table" className="table w-full border-collapse text-sm">
        <thead className={headClass}>
          <tr>
            {HEADS.map((h) => (
              <th key={h} className="px-2 py-1 text-left">
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {q.data.map((o) => {
            const cells = sourceCells(o)
            const ready = conditionOf(o, 'Ready')
            return (
              <tr key={o.metadata.name} data-testid="migration-source-row" className={rowClass}>
                {cells.map((c, i) => (
                  <td key={HEADS[i]} className={cellClass} title={i === 3 ? ready?.message : undefined}>
                    {c}
                  </td>
                ))}
                <td className={cellClass}>
                  {str(o.spec?.type) === 'vsphere' ? (
                    <button
                      type="button"
                      data-testid={`migration-source-login-${o.metadata.name}`}
                      className={buttonClass}
                      disabled={!may}
                      title={why}
                      onClick={() => setLogin({ name: o.metadata.name, spec: o.spec ?? {}, epoch: proposedEpoch(o) })}
                    >
                      Set login
                    </button>
                  ) : null}
                </td>
              </tr>
            )
          })}
        </tbody>
      </table>
    )

  return (
    <section>
      <div className="mb-3 flex items-center justify-between">
        <p className="text-sm text-[var(--color-text-dim)]">The servers and image stores the machines are read from.</p>
        <button type="button" data-testid="migration-new-source" className={primaryClass} disabled={!may} title={why} onClick={() => setCreating(true)}>
          New source
        </button>
      </div>
      {body}
      <SourceDialog
        open={creating}
        onClose={() => setCreating(false)}
        onSaved={(name, spec) => {
          setCreating(false)
          refresh()
          // A vCenter server needs its login at the epoch the spec names before it connects.
          if (spec.type === 'vsphere') setLogin({ name, spec, epoch: epochOf(spec) })
        }}
      />
      <CredentialDialog
        target={login}
        onClose={() => setLogin(null)}
        onSaved={() => {
          setLogin(null)
          refresh()
        }}
      />
    </section>
  )
}
