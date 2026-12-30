/**
 * PlanDialog.tsx — a new migration plan: the source, its network and storage
 * maps, cold or warm, where the machines land, the machines picked from the
 * source by name with the flavor of each, and the hooks around the cut-over.
 * Save commits the plan; the controller then inspects every machine and writes
 * its concerns into the status, read on the page of the plan.
 */
import { useRef, useState } from 'react'
import { ModalShell } from '@/components/CrudModals/_shared'
import { ABSENT, putObject, searchMachines, sentenceOf, str, type MigrationObject, type SourceMachine } from '../sources/migration.api'
import { Field, Problems, buttonClass, cellClass, inputClass, rowClass } from '../sources/fields'
import { EMPTY_HOOK, EMPTY_PLAN, bytesText, mapsOf, planProblems, planSpec, type PlanForm, type PlanHook } from './model'

export function PlanDialog({
  open,
  onClose,
  onSaved,
  sources,
  networkMaps,
  storageMaps,
}: {
  open: boolean
  onClose: () => void
  onSaved: (name: string) => void
  sources: MigrationObject[]
  networkMaps: MigrationObject[]
  storageMaps: MigrationObject[]
}) {
  const [f, setF] = useState<PlanForm>(EMPTY_PLAN)
  const [shown, setShown] = useState(false)
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const [text, setText] = useState('')
  const [found, setFound] = useState<SourceMachine[] | null>(null)
  const [searching, setSearching] = useState(false)
  const [searchFailed, setSearchFailed] = useState('')
  const sourceType = str(sources.find((s) => s.metadata.name === f.provider)?.spec?.type)
  const problems = planProblems(f, sourceType)
  const set = (k: 'name' | 'network' | 'storage' | 'precopy' | 'lagFactor' | 'grace' | 'region' | 'zone' | 'organization') => (e: { target: { value: string } }) =>
    setF((p) => ({ ...p, [k]: e.target.value }))
  const setVm = (id: string, k: 'flavor' | 'group', v: string) => setF((p) => ({ ...p, vms: p.vms.map((m) => (m.id === id ? { ...m, [k]: v } : m)) }))
  const setHook = (i: number, k: keyof PlanHook, v: string) => setF((p) => ({ ...p, hooks: p.hooks.map((h, j) => (j === i ? { ...h, [k]: v } : h)) }))

  // The number of the latest search: an answer to an older one, or to a search
  // of a source no longer chosen, is dropped.
  const latest = useRef(0)

  /** Forgets the search: a running one's answer is dropped when it lands. */
  function dropSearch() {
    latest.current += 1
    setFound(null)
    setSearchFailed('')
    setSearching(false)
  }

  function reset() {
    setF(EMPTY_PLAN)
    setShown(false)
    setFailed('')
    setText('')
    dropSearch()
  }

  function close() {
    reset()
    onClose()
  }

  function chooseSource(provider: string) {
    // The maps and the machines belong to one source: a new source starts them again.
    setF((p) => ({ ...p, provider, network: '', storage: '', vms: [], type: 'cold' }))
    dropSearch()
  }

  async function search() {
    const n = ++latest.current
    setSearchFailed('')
    setSearching(true)
    try {
      const machines = await searchMachines(f.provider, text.trim(), 50)
      if (n === latest.current) setFound(machines)
    } catch (e) {
      if (n !== latest.current) return
      setFound(null)
      setSearchFailed(sentenceOf(e))
    } finally {
      if (n === latest.current) setSearching(false)
    }
  }

  async function save() {
    setShown(true)
    setFailed('')
    if (problems.length) return
    setBusy(true)
    try {
      await putObject('migrationplan', f.name, planSpec(f), ABSENT)
      const name = f.name
      reset()
      onSaved(name)
    } catch (e) {
      setFailed(sentenceOf(e))
    } finally {
      setBusy(false)
    }
  }

  const chosen = new Set(f.vms.map((v) => v.id))
  const vsphere = sourceType === 'vsphere'
  return (
    <ModalShell
      id="migration-plan"
      open={open}
      title="New plan"
      subtitle="The machines of one source, where they land, and how they move."
      onClose={close}
      primary={{ label: 'Save', onClick: () => void save(), loading: busy, disabled: busy }}
      secondary={{ label: 'Cancel', onClick: close }}
    >
      <Field label="Name">
        <input data-testid="migration-plan-name" className={inputClass} value={f.name} onChange={set('name')} />
      </Field>
      <Field label="Source">
        <select data-testid="migration-plan-provider" className={inputClass} value={f.provider} onChange={(e) => chooseSource(e.target.value)}>
          <option value="">—</option>
          {sources.map((s) => (
            <option key={s.metadata.name} value={s.metadata.name}>
              {s.metadata.name}
            </option>
          ))}
        </select>
      </Field>
      <Field label="Network map" hint="The maps of the chosen source.">
        <select data-testid="migration-plan-network" className={inputClass} value={f.network} onChange={set('network')}>
          <option value="">—</option>
          {mapsOf(networkMaps, f.provider).map((m) => (
            <option key={m.metadata.name} value={m.metadata.name}>
              {m.metadata.name}
            </option>
          ))}
        </select>
      </Field>
      <Field label="Storage map">
        <select data-testid="migration-plan-storage" className={inputClass} value={f.storage} onChange={set('storage')}>
          <option value="">—</option>
          {mapsOf(storageMaps, f.provider).map((m) => (
            <option key={m.metadata.name} value={m.metadata.name}>
              {m.metadata.name}
            </option>
          ))}
        </select>
      </Field>
      <Field label="Type" hint="Cold stops each machine, then copies it. Warm copies it running, then stops it for the last copy.">
        <select
          data-testid="migration-plan-type"
          className={inputClass}
          value={f.type}
          onChange={(e) => setF((p) => ({ ...p, type: e.target.value === 'warm' ? 'warm' : 'cold' }))}
        >
          <option value="cold">Cold</option>
          <option value="warm" disabled={sourceType === 'image'}>
            Warm
          </option>
        </select>
      </Field>
      {f.type === 'warm' ? (
        <div className="grid grid-cols-2 gap-2">
          <Field label="Pre-copy interval, minutes" hint="5 to 1440.">
            <input data-testid="migration-plan-precopy" className={inputClass} value={f.precopy} onChange={set('precopy')} />
          </Field>
          <Field label="Lag alarm factor" hint="2 to 24 intervals behind.">
            <input data-testid="migration-plan-lag" className={inputClass} value={f.lagFactor} onChange={set('lagFactor')} />
          </Field>
        </div>
      ) : null}
      <Field label="Shutdown grace, seconds" hint="How long a guest has to stop before it is powered off: 0 to 3600.">
        <input data-testid="migration-plan-grace" className={inputClass} value={f.grace} onChange={set('grace')} />
      </Field>
      <div className="grid grid-cols-3 gap-2">
        <Field label="Region">
          <input data-testid="migration-plan-region" className={inputClass} value={f.region} onChange={set('region')} />
        </Field>
        <Field label="Zone" hint="Optional.">
          <input data-testid="migration-plan-zone" className={inputClass} value={f.zone} onChange={set('zone')} />
        </Field>
        <Field label="Organization">
          <input data-testid="migration-plan-organization" className={inputClass} value={f.organization} onChange={set('organization')} />
        </Field>
      </div>

      <h3 className="mt-3 text-sm font-semibold">Machines</h3>
      {vsphere ? (
        <div className="mb-2 flex gap-2">
          <input
            data-testid="migration-plan-search"
            className={inputClass}
            placeholder="A part of the machine name"
            value={text}
            onChange={(e) => setText(e.target.value)}
          />
          <button type="button" data-testid="migration-plan-search-go" className={buttonClass} disabled={searching} onClick={() => void search()}>
            Search
          </button>
        </div>
      ) : (
        <p data-testid="migration-plan-search-off" className="mb-2 text-xs text-[var(--color-text-dim)]">
          {f.provider ? 'This source lists no machines to search.' : 'Choose the source to search its machines.'}
        </p>
      )}
      {searchFailed ? (
        <p data-testid="migration-plan-search-failed" role="alert" className="text-xs text-[var(--color-danger,#b91c1c)]">
          The machines could not be read: {searchFailed}
        </p>
      ) : null}
      {found && !found.length ? (
        <p data-testid="migration-plan-search-empty" className="text-xs text-[var(--color-text-dim)]">
          No machine of the source holds that name.
        </p>
      ) : null}
      {found?.length ? (
        <table data-testid="migration-plan-found" className="mb-2 w-full text-xs">
          <tbody>
            {found.map((m) => (
              <tr key={m.id} className={rowClass}>
                <td className={cellClass}>{m.name}</td>
                <td className={cellClass}>{m.poweredOn ? 'running' : 'stopped'}</td>
                <td className={cellClass}>{m.guestFamily || '—'}</td>
                <td className={cellClass}>{bytesText(m.diskBytes)}</td>
                <td className={cellClass}>
                  <button
                    type="button"
                    data-testid={`migration-plan-add-${m.id}`}
                    className={buttonClass}
                    disabled={chosen.has(m.id)}
                    onClick={() => setF((p) => ({ ...p, vms: [...p.vms, { id: m.id, name: m.name, flavor: '', group: '' }] }))}
                  >
                    {chosen.has(m.id) ? 'Added' : 'Add'}
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}
      {f.vms.length ? (
        <table data-testid="migration-plan-vms" className="mb-2 w-full text-xs">
          <thead>
            <tr>
              <th className="px-2 text-left">Machine</th>
              <th className="px-2 text-left">Flavor</th>
              <th className="px-2 text-left">Group</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {f.vms.map((v) => (
              <tr key={v.id} className={rowClass}>
                <td className={cellClass}>{v.name || v.id}</td>
                <td className={cellClass}>
                  <input
                    data-testid={`migration-plan-flavor-${v.id}`}
                    aria-label={`Flavor of ${v.name || v.id}`}
                    className={inputClass}
                    value={v.flavor}
                    onChange={(e) => setVm(v.id, 'flavor', e.target.value)}
                  />
                </td>
                <td className={cellClass}>
                  <input
                    data-testid={`migration-plan-group-${v.id}`}
                    aria-label={`Group of ${v.name || v.id}`}
                    className={inputClass}
                    value={v.group}
                    onChange={(e) => setVm(v.id, 'group', e.target.value)}
                  />
                </td>
                <td className={cellClass}>
                  <button
                    type="button"
                    data-testid={`migration-plan-remove-${v.id}`}
                    className={buttonClass}
                    onClick={() => setF((p) => ({ ...p, vms: p.vms.filter((m) => m.id !== v.id) }))}
                  >
                    Remove
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}

      <h3 className="mt-3 text-sm font-semibold">Hooks</h3>
      {f.hooks.map((h, i) => (
        <fieldset key={i} data-testid={`migration-plan-hook-${i}`} className="mb-2 rounded border border-[var(--color-border)] p-2">
          <div className="grid grid-cols-2 gap-2">
            <Field label="Name">
              <input data-testid={`migration-plan-hook-${i}-name`} className={inputClass} value={h.name} onChange={(e) => setHook(i, 'name', e.target.value)} />
            </Field>
            <Field label="Image" hint="Pinned by digest.">
              <input data-testid={`migration-plan-hook-${i}-image`} className={inputClass} value={h.image} onChange={(e) => setHook(i, 'image', e.target.value)} />
            </Field>
            <Field label="When">
              <select data-testid={`migration-plan-hook-${i}-phase`} className={inputClass} value={h.phase} onChange={(e) => setHook(i, 'phase', e.target.value)}>
                <option value="PreCutover">Before the cut-over</option>
                <option value="PostCutover">After the cut-over</option>
              </select>
            </Field>
            <Field label="Runs">
              <select data-testid={`migration-plan-hook-${i}-scope`} className={inputClass} value={h.scope} onChange={(e) => setHook(i, 'scope', e.target.value)}>
                <option value="PerVM">Once a machine</option>
                <option value="PerMigration">Once a migration</option>
              </select>
            </Field>
            <Field label="Timeout, seconds" hint="10 to 7200.">
              <input data-testid={`migration-plan-hook-${i}-timeout`} className={inputClass} value={h.timeout} onChange={(e) => setHook(i, 'timeout', e.target.value)} />
            </Field>
            <Field label="On failure">
              <select data-testid={`migration-plan-hook-${i}-failure`} className={inputClass} value={h.onFailure} onChange={(e) => setHook(i, 'onFailure', e.target.value)}>
                <option value="Abort">Stop the migration</option>
                <option value="Continue">Go on</option>
              </select>
            </Field>
          </div>
          <Field label="Arguments" hint="One a line.">
            <textarea data-testid={`migration-plan-hook-${i}-args`} className={inputClass} rows={2} value={h.args} onChange={(e) => setHook(i, 'args', e.target.value)} />
          </Field>
          <button
            type="button"
            data-testid={`migration-plan-hook-${i}-remove`}
            className={buttonClass}
            onClick={() => setF((p) => ({ ...p, hooks: p.hooks.filter((_, j) => j !== i) }))}
          >
            Remove the hook
          </button>
        </fieldset>
      ))}
      <button
        type="button"
        data-testid="migration-plan-add-hook"
        className={buttonClass}
        disabled={f.hooks.length >= 10}
        onClick={() => setF((p) => ({ ...p, hooks: [...p.hooks, { ...EMPTY_HOOK }] }))}
      >
        Add a hook
      </button>

      {shown ? <Problems id="migration-plan-problems" problems={problems} /> : null}
      {failed ? (
        <p data-testid="migration-plan-failed" role="alert" className="mt-2 text-xs text-[var(--color-danger,#b91c1c)]">
          The plan was not saved: {failed}
        </p>
      ) : null}
    </ModalShell>
  )
}
