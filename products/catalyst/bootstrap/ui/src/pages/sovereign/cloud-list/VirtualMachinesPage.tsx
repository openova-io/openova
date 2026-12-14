/**
 * VirtualMachinesPage — the virtual machines of the Sovereign (INF-260).
 *
 * The page reads the VirtualMachines, the Machines and the machine reports of
 * the informer cache through the generic route
 * GET /api/v1/sovereigns/{id}/k8s/{kind}; the state stream keeps them current
 * (useLiveQuery). One row per VirtualMachine: name, Organization, flavor,
 * image, power state asked and reported (a marker when they differ), address,
 * ownership and conditions. A read that fails shows the error, never an empty
 * list.
 *
 * Create opens the existing install dialog of bp-virtual-machine. A row opens
 * the machine's detail: the tabs and the actions Stop, Start, Resize and
 * Remove, which go through the Application routes (./virtual-machine). The
 * page has no region or placement control: the install dialog owns placement.
 */

import { useMemo, useState } from 'react'
import { useCloud } from '../CloudPage'
import { DETECTED_MODE } from '@/shared/lib/detectMode'
import { useLiveQuery } from '@/lib/useLiveQuery'
import {
  address,
  conditionsText,
  desiredPower,
  fetchVirtualMachines,
  joinRows,
  keyOf,
  organization,
  powerDrifted,
  reduceVirtualMachines,
  VM_KINDS,
  type VMData,
} from './virtual-machine/vm'
import { VirtualMachineDetail } from './virtual-machine/VirtualMachineDetail'

export const VM_BLUEPRINT = 'bp-virtual-machine'

export function VirtualMachinesPage() {
  const { deploymentId } = useCloud()
  const sovereign = DETECTED_MODE.mode === 'sovereign' || !deploymentId
  const base = sovereign ? '/cloud' : `/provision/${deploymentId}/cloud`
  const installHref = sovereign ? `/install/${VM_BLUEPRINT}` : `/provision/${deploymentId}/install/${VM_BLUEPRINT}`
  const [selected, setSelected] = useState('')
  const q = useLiveQuery<VMData>({
    queryKey: ['live', 'virtual-machines', deploymentId],
    queryFn: () => fetchVirtualMachines(deploymentId),
    sovereignId: deploymentId,
    kinds: VM_KINDS,
    enabled: deploymentId !== '',
    reduce: reduceVirtualMachines,
    retry: false,
  })
  const rows = useMemo(() => (q.data ? joinRows(q.data) : null), [q.data])
  const current = rows?.find((r) => keyOf(r.vm.cluster, r.vm.metadata?.namespace, r.vm.metadata?.name) === selected)
  const box = 'rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)] p-6 text-sm text-[var(--color-text-dim)]'
  const headers = ['Name', 'Organization', 'Flavor', 'Image', 'Power state', 'Address', 'Ownership', 'Conditions']

  return (
    <div data-testid="cloud-virtual-machines-page">
      <div className="mb-4 flex items-start justify-between gap-4">
        <div>
          <h2 className="text-lg font-semibold text-[var(--color-text-strong)]">Virtual machines</h2>
          <p className="text-sm text-[var(--color-text-dim)]">The virtual machines Applications of bp-virtual-machine declare. Power state: asked / reported by the cloud.</p>
        </div>
        <a href={installHref} className="rounded-md bg-[var(--color-accent)] px-3 py-1.5 text-xs text-[var(--color-bg)] hover:opacity-90" data-testid="vm-create">
          Create
        </a>
      </div>
      {q.error ? (
        <div className={box} role="alert" data-testid="vm-error">
          The virtual machines cannot be read: {q.error.message}
        </div>
      ) : null}
      {!rows ? (
        q.error ? null : <div className={box}>Loading virtual machines…</div>
      ) : rows.length === 0 ? (
        <div className={box} data-testid="vm-empty">
          No virtual machine on this Sovereign. Create one with the install dialog of bp-virtual-machine.
        </div>
      ) : (
        <div className="overflow-x-auto rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)]">
          <table className="w-full border-collapse text-sm" data-testid="vm-table">
            <thead className="text-xs uppercase tracking-wide text-[var(--color-text-dim)]">
              <tr className="border-b border-[var(--color-border)]">
                {headers.map((h) => (
                  <th key={h} className="px-3 py-2 text-left font-medium">
                    {h}
                  </th>
                ))}
              </tr>
            </thead>
            <tbody>
              {rows.map((r) => {
                const name = r.vm.metadata?.name ?? ''
                const key = keyOf(r.vm.cluster, r.vm.metadata?.namespace, name)
                const drift = powerDrifted(r.vm)
                return (
                  <tr
                    key={key}
                    data-testid={`vm-row-${name}`}
                    className="cursor-pointer border-b border-[var(--color-border)] last:border-0 hover:bg-[var(--color-bg-3)]"
                    onClick={() => setSelected(key)}
                  >
                    <td className="px-3 py-2 text-[var(--color-accent)]">{name}</td>
                    <td className="px-3 py-2 text-[var(--color-text)]">{organization(r.vm)}</td>
                    <td className="px-3 py-2 text-[var(--color-text)]">{r.vm.spec?.flavor ?? '—'}</td>
                    <td className="px-3 py-2 text-[var(--color-text)]">{r.vm.spec?.image ?? '—'}</td>
                    <td className="px-3 py-2 text-[var(--color-text)]" data-testid={`vm-power-${name}`}>
                      {desiredPower(r.vm)} / {r.vm.status?.powerState || '—'}
                      {drift ? (
                        <span className="ml-2 text-[var(--color-warn)]" data-testid={`vm-drift-${name}`} title="The cloud reports another power state than the Application asks for">
                          differs
                        </span>
                      ) : null}
                    </td>
                    <td className="px-3 py-2 text-[var(--color-text)]">{address(r)}</td>
                    <td className="px-3 py-2 text-[var(--color-text)]">{r.machine?.status?.ownership ?? '—'}</td>
                    <td className="px-3 py-2 text-[var(--color-text)]">{conditionsText(r.vm)}</td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>
      )}
      {current ? <VirtualMachineDetail key={selected} row={current} sovereignId={deploymentId} base={base} onClose={() => setSelected('')} /> : null}
    </div>
  )
}
