/**
 * VirtualMachineDetail — the tabs and the actions of one virtual machine
 * (INF-260): Overview, Operations (last patch, last scan, findings, links to
 * the reports) and YAML. Stop, Start and Resize edit the Application's
 * parameters, Remove uninstalls the Application; Remove stays disabled while
 * deletionProtection is true and the panel says the two steps.
 */

import { useState } from 'react'
import { objectToYAML } from '@/widgets/cloud-list/YamlEditor'
import { resourceDetailHref } from '../resource.api'
import {
  address,
  conditionsText,
  deletionProtected,
  desiredPower,
  findings,
  lastPatch,
  lastScan,
  observedPower,
  organization,
  powerDrifted,
  removeMachine,
  setParameters,
  type VMRow,
} from './vm'

const TABS = ['Overview', 'Operations', 'YAML'] as const
type Tab = (typeof TABS)[number]

export interface VirtualMachineDetailProps {
  row: VMRow
  sovereignId: string
  base: string
  onClose: () => void
}

export function VirtualMachineDetail({ row, sovereignId, base, onClose }: VirtualMachineDetailProps) {
  const [tab, setTab] = useState<Tab>('Overview')
  const [busy, setBusy] = useState(false)
  const [message, setMessage] = useState('')
  const [error, setError] = useState('')
  const [flavor, setFlavor] = useState(row.vm.spec?.flavor ?? '')
  const name = row.vm.metadata?.name ?? ''
  const ns = row.vm.metadata?.namespace ?? ''
  const protectedVM = deletionProtected(row.vm)
  const power = desiredPower(row.vm)

  async function run(label: string, action: () => Promise<void>) {
    setBusy(true)
    setError('')
    setMessage('')
    try {
      await action()
      setMessage(`${label}: the Application accepted the change; the machine follows it.`)
    } catch (e) {
      setError(`${label}: ${(e as Error).message}`)
    } finally {
      setBusy(false)
    }
  }

  const btn = 'rounded-md border border-[var(--color-border)] px-3 py-1.5 text-xs hover:border-[var(--color-accent)] disabled:cursor-not-allowed disabled:opacity-50'
  const field = (label: string, value: string, testid?: string) => (
    <div key={label} className="flex gap-3 py-1">
      <dt className="w-44 shrink-0 text-[var(--color-text-dim)]">{label}</dt>
      <dd className="text-[var(--color-text)]" data-testid={testid}>
        {value}
      </dd>
    </div>
  )
  const reportLink = (kind: string, r: VMRow['hardening']) =>
    r?.metadata?.name ? (
      <a key={kind} href={resourceDetailHref(base, 'policyreport', r.metadata.namespace, r.metadata.name)} className="text-[var(--color-accent)] hover:underline" data-testid={`vm-report-${kind}`}>
        The {kind} report
      </a>
    ) : null

  return (
    <section className="mt-4 rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-2)] p-4 text-sm" data-testid="vm-detail">
      <div className="mb-3 flex items-center justify-between">
        <h3 className="text-base font-semibold text-[var(--color-text-strong)]">
          {ns}/{name}
        </h3>
        <button type="button" className={btn} onClick={onClose} data-testid="vm-detail-close">
          Close
        </button>
      </div>
      <div className="mb-3 flex flex-wrap items-center gap-2" data-testid="vm-actions">
        <button type="button" className={btn} disabled={busy || power === 'Stopped'} data-testid="vm-action-stop" onClick={() => run('Stop', () => setParameters(sovereignId, name, ns, { powerState: 'Stopped' }))}>
          Stop
        </button>
        <button type="button" className={btn} disabled={busy || power === 'Running'} data-testid="vm-action-start" onClick={() => run('Start', () => setParameters(sovereignId, name, ns, { powerState: 'Running' }))}>
          Start
        </button>
        <input
          aria-label="Flavor"
          className="rounded border border-[var(--color-border)] bg-[var(--color-bg)] px-2 py-1 text-xs text-[var(--color-text)]"
          value={flavor}
          onChange={(e) => setFlavor(e.target.value)}
          data-testid="vm-resize-flavor"
        />
        <button
          type="button"
          className={btn}
          disabled={busy || flavor === '' || flavor === row.vm.spec?.flavor}
          data-testid="vm-action-resize"
          onClick={() => run('Resize', () => setParameters(sovereignId, name, ns, { flavor }))}
        >
          Resize
        </button>
        <button
          type="button"
          className={btn}
          disabled={busy || protectedVM}
          data-testid="vm-action-remove"
          onClick={() => {
            if (window.confirm(`Remove ${ns}/${name}? The machine and its disks are deleted.`)) void run('Remove', () => removeMachine(sovereignId, name, ns))
          }}
        >
          Remove
        </button>
      </div>
      {protectedVM ? (
        <p className="mb-3 text-[var(--color-text-dim)]" data-testid="vm-remove-steps">
          Remove is off while deletion protection is on. Removing takes two steps: first lift the protection by setting the Application&apos;s
          parameter deletionProtection to false; then, once the machine shows it, Remove uninstalls the Application.
        </p>
      ) : null}
      {message ? (
        <p className="mb-3 text-[var(--color-text)]" role="status" data-testid="vm-action-message">
          {message}
        </p>
      ) : null}
      {error ? (
        <p className="mb-3 text-[var(--color-danger)]" role="alert" data-testid="vm-action-error">
          {error}
        </p>
      ) : null}
      <div className="mb-3 flex gap-1 border-b border-[var(--color-border)]" role="tablist">
        {TABS.map((t) => (
          <button
            key={t}
            type="button"
            role="tab"
            aria-selected={tab === t}
            className={`px-3 py-1.5 text-xs ${tab === t ? 'border-b-2 border-[var(--color-accent)] text-[var(--color-text-strong)]' : 'text-[var(--color-text-dim)]'}`}
            onClick={() => setTab(t)}
            data-testid={`vm-tab-${t.toLowerCase()}`}
          >
            {t}
          </button>
        ))}
      </div>
      {tab === 'Overview' ? (
        <dl data-testid="vm-overview">
          {field('Organization', organization(row.vm))}
          {field('Flavor', row.vm.spec?.flavor ?? '—')}
          {field('Image', row.vm.spec?.image ?? '—')}
          {field('Power state asked', power)}
          {field('Power state reported', row.vm.status?.powerState ? `${row.vm.status.powerState}${powerDrifted(row.vm) ? ' (differs from the asked state)' : ''}` : '—', 'vm-overview-observed')}
          {field('Address', address(row))}
          {field('Ownership', row.machine?.status?.ownership ?? '—')}
          {field('Deletion protection', protectedVM ? 'on' : 'off')}
          {field('Conditions', conditionsText(row.vm))}
        </dl>
      ) : null}
      {tab === 'Operations' ? (
        <div data-testid="vm-operations">
          <dl>
            {field('Last patch', lastPatch(row))}
            {field('Last scan', lastScan(row))}
            {field('Open critical and high', findings(row.vulnerability))}
          </dl>
          <div className="mt-2 flex gap-4">
            {reportLink('hardening', row.hardening)}
            {reportLink('vulnerability', row.vulnerability)}
            {!row.hardening && !row.vulnerability ? <span className="text-[var(--color-text-dim)]">The machine has no report yet.</span> : null}
          </div>
          {observedPower(row.vm) === undefined && row.vm.status?.powerState ? (
            <p className="mt-2 text-[var(--color-text-dim)]">The cloud reports the power state {row.vm.status.powerState}, a word this page does not read as running or stopped.</p>
          ) : null}
        </div>
      ) : null}
      {tab === 'YAML' ? (
        <pre className="max-h-96 overflow-auto rounded bg-[var(--color-bg)] p-3 text-xs text-[var(--color-text)]" data-testid="vm-yaml">
          {objectToYAML(row.vm)}
        </pre>
      ) : null}
    </section>
  )
}
