package store

import (
	"context"
	"strings"
)

// PROVIDER MODULES (BSS-150). Six functions of the engine that a provider
// uses and a Sovereign that only sells and meters does not: each is shown or
// hidden by one setting, billing_settings.modules. The commerce ring (rating,
// statements, customers, price books) is never a module.
const (
	ModulePartners        = "partners"
	ModuleCapacity        = "capacity"
	ModuleContracts       = "contracts"
	ModuleFinance         = "finance"
	ModuleEInvoice        = "einvoice"
	ModuleExternalBilling = "external-billing"
)

// Modules is the closed list, in display order.
var Modules = []string{ModulePartners, ModuleCapacity, ModuleContracts, ModuleFinance, ModuleEInvoice, ModuleExternalBilling}

// ValidModule reports whether s names a module of the closed list.
func ValidModule(s string) bool { return oneOf(s, Modules) }

// normalizeModules trims and lower-cases every entry, drops repeats and puts
// the known names in the order of Modules; an unknown name is kept, after
// them, so Validate names it. nil stays nil: never written.
func normalizeModules(in []string) []string {
	if in == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, m := range in {
		seen[strings.ToLower(strings.TrimSpace(m))] = true
	}
	out := make([]string, 0, len(seen))
	for _, m := range Modules {
		if seen[m] {
			out = append(out, m)
			delete(seen, m)
		}
	}
	for _, m := range in {
		if k := strings.ToLower(strings.TrimSpace(m)); seen[k] {
			out = append(out, k)
			delete(seen, k)
		}
	}
	return out
}

// modulesMigrationSQL adds the stored list (NULL = never written, so the
// computed default applies) and an index that keeps the audit-trail part of
// ModuleEvidence a range read.
const modulesMigrationSQL = `
ALTER TABLE billing_settings ADD COLUMN IF NOT EXISTS modules TEXT[];
CREATE INDEX IF NOT EXISTS audit_log_action_idx ON audit_log (action text_pattern_ops);
`

// MigrationModules is the schema_migrations version of the modules
// migration, located by CONTENT like the others: its test stands a database
// at the version before it, which is the shape of an engine that predates
// the setting.
var MigrationModules = func() int {
	for i, m := range migrations {
		if m == modulesMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// moduleEvidence is, per module, what shows that this installation has used
// it: a row in one of its tables, or an entry of its audit trail. Seeded rows
// (shapes from the seed, the account map of the migration) are not use.
var moduleEvidence = []struct{ module, expr string }{
	{ModulePartners, `EXISTS (SELECT 1 FROM partners) OR EXISTS (SELECT 1 FROM partner_tiers) OR EXISTS (SELECT 1 FROM audit_log WHERE action LIKE 'partner.%')`},
	{ModuleCapacity, `EXISTS (SELECT 1 FROM capacity_regions) OR EXISTS (SELECT 1 FROM capacity_resource_classes) OR EXISTS (SELECT 1 FROM sku_shapes WHERE source = 'manual') OR EXISTS (SELECT 1 FROM audit_log WHERE action LIKE 'capacity.%')`},
	{ModuleContracts, `EXISTS (SELECT 1 FROM contracts) OR EXISTS (SELECT 1 FROM audit_log WHERE action LIKE 'contract.%')`},
	{ModuleFinance, `EXISTS (SELECT 1 FROM finance_periods) OR EXISTS (SELECT 1 FROM finance_reconciliations) OR EXISTS (SELECT 1 FROM account_mappings WHERE updated_by <> 'migration') OR EXISTS (SELECT 1 FROM audit_log WHERE action LIKE 'finance.%')`},
	{ModuleEInvoice, `EXISTS (SELECT 1 FROM einvoice_documents) OR EXISTS (SELECT 1 FROM audit_log WHERE action LIKE 'statement.einvoice%')`},
	{ModuleExternalBilling, `EXISTS (SELECT 1 FROM commercial_outbox) OR EXISTS (SELECT 1 FROM audit_log WHERE action LIKE 'commercial.%')`},
}

// ModuleEvidence reports, per module, whether this installation has used it
// (moduleEvidence), in one read. It is what the default of a setting that was
// never written is computed from, so every replica computes the same.
func (s *Store) ModuleEvidence(ctx context.Context) (map[string]bool, error) {
	exprs := make([]string, len(moduleEvidence))
	vals := make([]bool, len(moduleEvidence))
	dest := make([]any, len(moduleEvidence))
	for i, e := range moduleEvidence {
		exprs[i] = "(" + e.expr + ")"
		dest[i] = &vals[i]
	}
	if err := s.db.QueryRowContext(ctx, "SELECT "+strings.Join(exprs, ", ")).Scan(dest...); err != nil {
		return nil, mapErr(err)
	}
	out := make(map[string]bool, len(moduleEvidence))
	for i, e := range moduleEvidence {
		out[e.module] = vals[i]
	}
	return out, nil
}
