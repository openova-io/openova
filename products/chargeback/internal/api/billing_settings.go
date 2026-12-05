package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/openova-io/openova/products/chargeback/internal/access"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// Billing settings (DESIGN.md §2.11) — operator-only. Today the one setting
// is the discount combination rule: how several percent discounts on one
// rated line combine at statement time.
//
// GET /api/v1/billing-settings → {discount_rule, updated_at}
// PUT /api/v1/billing-settings {discount_rule} → the stored settings;
//     400 names the accepted rules when the value is unknown;
//     audit billing.settings {discount_rule, previous}.
//
// The rule is read at statement run time and recorded on every statement
// the run writes, so changing it never rewrites an issued bill — the next
// run states the new rule.

type billingSettingsBody struct {
	DiscountRule string `json:"discount_rule"`
	// InvoicePrefix is what an issued statement's invoice number starts with
	// (DESIGN.md §8). Absent leaves the stored prefix alone, so a client that
	// only knows about the discount rule cannot silently reset it.
	InvoicePrefix *string `json:"invoice_prefix"`
	// Every key below is likewise ABSENT = unchanged (DESIGN.md §9): the
	// commercial provider and its external-ingest variant, the Sovereign's
	// tax identity and default rate, the credit-note prefix, and the
	// collections schedule.
	CommercialProvider    *string        `json:"commercial_provider"`
	ExternalIngest        *string        `json:"external_ingest"`
	TaxRate               *store.Decimal `json:"tax_rate"`
	TaxRegistrationNumber *string        `json:"tax_registration_number"`
	LegalName             *string        `json:"legal_name"`
	Address               *string        `json:"address"`
	// TaxCountry is the Sovereign's registration country (DESIGN.md §17) —
	// what makes a cross-border reverse-charge determination possible.
	TaxCountry       *string `json:"tax_country"`
	CreditNotePrefix *string `json:"credit_note_prefix"`
	ReminderDays     *[]int  `json:"reminder_days"`
	EscalationDays   *int    `json:"escalation_days"`
	EscalationAction *string `json:"escalation_action"`
	// Modules is the provider-module setting (BSS-150): a list of module
	// names switches on exactly those, null returns to the computed default,
	// absent leaves it alone.
	Modules json.RawMessage `json:"modules"`
}

// billingSettingsView is the settings with the state of every provider module
// (modules.go), which is what the settings screen shows beside the switches.
type billingSettingsView struct {
	store.BillingSettings
	ModuleStates []moduleState `json:"module_states"`
	ModulesError string        `json:"modules_error,omitempty"`
}

func (h *Handler) billingSettingsView(r *http.Request, s store.BillingSettings) billingSettingsView {
	v := h.moduleView(r.Context())
	return billingSettingsView{BillingSettings: s, ModuleStates: v.States, ModulesError: v.Error}
}

func (h *Handler) getBillingSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSovereign(w, r, access.MeteringRead); !ok {
		return
	}
	s, err := h.Store.GetBillingSettings(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.billingSettingsView(r, s))
}

func (h *Handler) putBillingSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireSovereign(w, r, access.SettingsManage); !ok {
		return
	}
	var in billingSettingsBody
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	prev, err := h.Store.GetBillingSettings(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	// discount_rule stays REQUIRED, as lane 1 defined the body: a client
	// that sends nothing is answered 400, never silently kept.
	next := prev
	next.DiscountRule = in.DiscountRule
	if in.InvoicePrefix != nil {
		next.InvoicePrefix = *in.InvoicePrefix
	}
	if in.CommercialProvider != nil {
		next.CommercialProvider = *in.CommercialProvider
	}
	if in.ExternalIngest != nil {
		next.ExternalIngest = *in.ExternalIngest
	}
	if in.TaxRate != nil {
		next.TaxRate = *in.TaxRate
	}
	if in.TaxRegistrationNumber != nil {
		next.TaxRegistrationNumber = *in.TaxRegistrationNumber
	}
	if in.LegalName != nil {
		next.LegalName = *in.LegalName
	}
	if in.Address != nil {
		next.Address = *in.Address
	}
	if in.TaxCountry != nil {
		next.TaxCountry = *in.TaxCountry
	}
	if in.CreditNotePrefix != nil {
		next.CreditNotePrefix = *in.CreditNotePrefix
	}
	if in.ReminderDays != nil {
		next.ReminderDays = append([]int{}, (*in.ReminderDays)...)
	}
	if in.EscalationDays != nil {
		next.EscalationDays = *in.EscalationDays
	}
	if in.EscalationAction != nil {
		next.EscalationAction = *in.EscalationAction
	}
	// Present, the key replaces the list: null decodes to nil (never written,
	// so the computed default applies again), [] to an empty list. It is
	// decoded into a new array, never into the previous one the audit names.
	if len(in.Modules) > 0 {
		next.Modules = nil
		if err := json.Unmarshal(in.Modules, &next.Modules); err != nil {
			writeErr(w, http.StatusBadRequest, "modules must be a list of module names, or null for the computed default")
			return
		}
	}
	s, err := h.Store.UpdateBillingSettings(r.Context(), next)
	switch {
	case errors.Is(err, store.ErrInvalid):
		writeErr(w, http.StatusBadRequest, invalidMessage(err))
		return
	case err != nil:
		storeErr(w, err)
		return
	}
	h.audit(r, nil, "billing.settings", map[string]any{"discount_rule": s.DiscountRule, "previous": prev.DiscountRule,
		"invoice_prefix": s.InvoicePrefix, "previous_invoice_prefix": prev.InvoicePrefix,
		"commercial_provider": s.CommercialProvider, "external_ingest": s.ExternalIngest, "tax_rate": s.TaxRate, "tax_registration_number": s.TaxRegistrationNumber, "tax_country": s.TaxCountry,
		"credit_note_prefix": s.CreditNotePrefix, "reminder_days": s.ReminderDays, "escalation_days": s.EscalationDays, "escalation_action": s.EscalationAction,
		"modules": s.Modules, "previous_modules": prev.Modules})
	writeJSON(w, http.StatusOK, h.billingSettingsView(r, s))
}
