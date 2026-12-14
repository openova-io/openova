import { useState, type FormEvent } from 'react'
import { Link } from 'react-router-dom'
import { api } from '../api/client'
import type { BillingSettings, Module, ModuleState } from '../api/types'
import { Field, Notice, PageHeader, Skeleton } from '../components/ui'
import { parseReminderDays, reminderScheduleText } from '../lib/account'
import { ESCALATION_ACTIONS, billingBody, billingFormFrom, validateBilling, type BillingForm } from '../lib/billing'
import { when } from '../lib/format'
import { hasErrors, type Errors } from '../lib/forms'
import { useAction } from '../lib/useAction'
import { useQuery } from '../lib/useQuery'
import { BillingUplink } from './BillingUplink'

/** The provider modules the engine knows (store.Modules); a stored list naming another is malformed. */
const KNOWN_MODULES: readonly string[] = ['partners', 'capacity', 'contracts', 'finance', 'einvoice', 'external-billing']

/**
 * Billing settings (DESIGN.md §8 + §9): how invoices and credit notes are
 * numbered, the Sovereign's tax identity and default rate, and the
 * collections schedule, and the six provider modules (BSS-150). One PUT
 * /billing-settings carries only what changed; the discount combination rule
 * keeps its own card on the Discounts page.
 */
export function Billing() {
  const settings = useQuery<BillingSettings>('/billing-settings')
  const [edits, setEdits] = useState<Partial<BillingForm>>({})
  const [errors, setErrors] = useState<Errors<BillingForm>>({})
  const [moduleEdits, setModuleEdits] = useState<Partial<Record<Module, boolean>>>({})
  const act = useAction()

  if (settings.error && !settings.data) {
    return (
      <div className="stack">
        <PageHeader title="Billing" />
        <Notice kind="bad">{settings.error}</Notice>
      </div>
    )
  }
  if (!settings.data) return <Skeleton lines={6} />
  const saved = settings.data
  const form: BillingForm = { ...billingFormFrom(saved), ...edits }
  const set = <K extends keyof BillingForm>(k: K, v: BillingForm[K]) => setEdits((e) => ({ ...e, [k]: v }))
  // The provider modules: the switches start from what the engine decides
  // now (a stored list, or the computed default with its reason). A save
  // sends the whole list once a switch moved, or while the stored list names
  // a module the engine does not know, which that save repairs. A setting
  // that could not be read also sets modules_error, with every switch off;
  // that alone is no edit, and writing that list would switch every module off.
  const states: ModuleState[] = saved.module_states ?? []
  const switchedOn = (st: ModuleState) => moduleEdits[st.module] ?? st.enabled
  const moved = (st: ModuleState) => switchedOn(st) !== st.enabled
  const malformed = (saved.modules ?? []).some((m) => !KNOWN_MODULES.includes(m))
  const modules = states.some(moved) || malformed ? states.filter(switchedOn).map((st) => st.module) : null
  const fields = billingBody(saved, form)
  const body = fields || modules ? { ...(fields ?? { discount_rule: saved.discount_rule }), ...(modules ? { modules } : {}) } : null
  const dirty = body !== null
  const days = parseReminderDays(form.reminder_days)
  const external = saved.commercial_provider === 'external'

  const save = async (e: FormEvent) => {
    e.preventDefault()
    const errs = validateBilling(form)
    setErrors(errs)
    if (hasErrors(errs)) return
    if (!body) {
      act.setError('Nothing changed.')
      return
    }
    const changed = Object.keys(body).filter((k) => k !== 'discount_rule')
    await act.run(`saved ${changed.map((k) => k.replace(/_/g, ' ')).join(', ')}`, () => api.put('/billing-settings', body), async () => {
      await settings.reload()
      setEdits({})
      setModuleEdits({})
    })
  }

  return (
    <div className="stack" style={{ maxWidth: 820 }}>
      <PageHeader title="Billing" sub={<>{saved.updated_at ? `last changed ${when(saved.updated_at)}` : 'never changed'} · invoicing {external ? "through the operator's billing system" : 'from this Sovereign'}</>} />
      {act.error ? <Notice kind="bad">{act.error}</Notice> : null}
      {act.ok ? <Notice kind="ok">{act.ok}</Notice> : null}
      {external ? <Notice kind="info">The operator's billing system numbers invoices and collects. The prefixes and the collections schedule below apply to what this product keeps on its side; the tax identity is still printed on every rated bill it exports.</Notice> : null}

      <form className="stack" onSubmit={(e) => void save(e)}>
        <div className="card">
          <h2>Numbering</h2>
          <p className="muted small">
            Invoice numbers are gapless per calendar year and assigned at issue; credit notes are numbered the same way under their own prefix, so one is never mistaken for the other. Changing a prefix affects the next number issued, never an issued document.
          </p>
          <div className="grid2">
            <Field label="Invoice prefix" error={errors.invoice_prefix} help="Upper-case letters, digits or dashes; INV gives INV-2026-00001.">
              <input value={form.invoice_prefix} onChange={(e) => set('invoice_prefix', e.target.value.toUpperCase())} className="mono" placeholder="INV" />
            </Field>
            <Field label="Credit-note prefix" error={errors.credit_note_prefix} help="Must differ from the invoice prefix; CN gives CN-2026-00001.">
              <input value={form.credit_note_prefix} onChange={(e) => set('credit_note_prefix', e.target.value.toUpperCase())} className="mono" placeholder="CN" />
            </Field>
          </div>
        </div>

        <div className="card">
          <div className="card-head">
            <h2>Tax</h2>
            <span className="hint">
              <Link to="/tax">rules, categories and rates by country</Link>
            </span>
          </div>
          <p className="muted small">
            The Sovereign's own tax identity, frozen onto every invoice at issue (DESIGN.md §9.4), and the default rate a supply no rule covers is taxed at. Rates that differ by country, region or
            category of supply — and the reverse-charge wording a registered business abroad is invoiced with — are rules, and live on <Link to="/tax">Configure &rarr; Tax</Link>.
          </p>
          <div className="grid2">
            <Field label="Tax rate (%)" error={errors.tax_rate} help="Applied to the net subtotal where no rule covers the supply. 0 for no tax.">
              <input value={form.tax_rate} onChange={(e) => set('tax_rate', e.target.value)} inputMode="decimal" placeholder="5" aria-label="Tax rate" />
            </Field>
            <Field label="Tax registration number" error={errors.tax_registration_number} help="The Sovereign's own registration, printed on every invoice.">
              <input value={form.tax_registration_number} onChange={(e) => set('tax_registration_number', e.target.value)} className="mono" placeholder="OM1234567890" />
            </Field>
          </div>
          <div className="grid2">
            {/* DESIGN.md §17 — the country the seller is REGISTERED in. It is
                what decides whether a buyer is domestic or cross-border, so
                without it reverse charge cannot be determined at all. */}
            <Field
              label="Registration country"
              error={errors.tax_country}
              help={form.tax_country.trim() ? 'ISO 3166-1 alpha-2. A registered business in another country is invoiced under reverse charge.' : 'ISO 3166-1 alpha-2. Empty: no cross-border determination is made, so a business abroad is invoiced at the domestic rate.'}
            >
              <input value={form.tax_country} onChange={(e) => set('tax_country', e.target.value.toUpperCase())} className="mono" maxLength={2} placeholder="OM" aria-label="Registration country" />
            </Field>
            <Field label="Legal name" error={errors.legal_name} help="The seller as it appears on the invoice.">
              <input value={form.legal_name} onChange={(e) => set('legal_name', e.target.value)} />
            </Field>
          </div>
          <Field label="Address" error={errors.address}>
            <input value={form.address} onChange={(e) => set('address', e.target.value)} />
          </Field>
        </div>

        <div className="card">
          <div className="card-head">
            <h2>Collections</h2>
            <span className="hint">
              <Link to="/collections">open the aging report</Link>
            </span>
          </div>
          <p className="muted small">When an invoice is reminded about, measured from its due date, and what happens once it is escalated. The daily pass and Run collections now both follow this (DESIGN.md §9.6).</p>
          <Field label="Reminder days" error={errors.reminder_days} help={days.error ? 'Comma-separated whole days; negative is before the due date.' : `Reads: ${reminderScheduleText(days.values)}.`}>
            <input value={form.reminder_days} onChange={(e) => set('reminder_days', e.target.value)} className="mono" placeholder="-3, 0, 7, 14, 30" aria-label="Reminder days" />
          </Field>
          <div className="grid2">
            <Field label="Escalate after (days)" error={errors.escalation_days} help="Days past the due date before the escalation action runs. 0 turns escalation off.">
              <input value={form.escalation_days} onChange={(e) => set('escalation_days', e.target.value)} inputMode="numeric" placeholder="45" aria-label="Escalation days" />
            </Field>
            <Field label="Escalation action" error={errors.escalation_action} help={ESCALATION_ACTIONS.find((a) => a.value === form.escalation_action)?.help ?? 'What happens on the escalation day.'}>
              <select value={form.escalation_action} onChange={(e) => set('escalation_action', e.target.value)} aria-label="Escalation action">
                <option value="">choose…</option>
                {ESCALATION_ACTIONS.map((a) => (
                  <option key={a.value} value={a.value}>
                    {a.label}
                  </option>
                ))}
              </select>
            </Field>
          </div>
        </div>

        <div className="card">
          <h2>Provider modules</h2>
          <p className="muted small">
            Functions a provider uses beside selling and metering. A module that is off is not in the menu, and every route of it answers that it is off. Rating, statements and customers are never a module.
          </p>
          {saved.modules_error ? <Notice kind="bad">{saved.modules_error}</Notice> : null}
          {states.length === 0 ? <Notice kind="warn">The engine did not report its provider modules, so they cannot be switched here.</Notice> : null}
          {states.map((st) => (
            <label key={st.module} className="row">
              <input type="checkbox" checked={switchedOn(st)} onChange={(e) => setModuleEdits((m) => ({ ...m, [st.module]: e.target.checked }))} aria-label={st.label} />
              <span>
                <strong>{st.label}</strong> <span className="muted small">{moved(st) ? (switchedOn(st) ? 'on once saved' : 'off once saved') : st.reason}</span>
              </span>
            </label>
          ))}
        </div>

        <div className="row between">
          <span className="muted small">{dirty ? `${Object.keys(body).length - 1} field${Object.keys(body).length === 2 ? '' : 's'} changed` : 'No changes'}</span>
          <span className="btn-row">
            <button
              type="button"
              onClick={() => {
                setEdits({})
                setModuleEdits({})
                setErrors({})
                act.clear()
              }}
              disabled={!dirty || act.busy}
            >
              Reset
            </button>
            <button className="primary" disabled={act.busy || !dirty}>
              Save
            </button>
          </span>
        </div>
      </form>

      {/* BSS-302: its own document and its own save, outside the form above. */}
      <BillingUplink />
    </div>
  )
}
