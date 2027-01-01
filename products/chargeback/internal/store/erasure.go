package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/lib/pq"
)

// The engine's part in the erasure of a customer (BSS-623). Billing
// coordinates: it publishes the request, every service erases its own rows and
// answers through its outbox. The request carries no mail address, only its
// digest salted with the erasure id, so the engine finds the address by
// digesting the addresses it holds itself.

// ErasureAnsweredSubject is the contract C3 subject of a service's answer.
const ErasureAnsweredSubject = "catalyst.erasure.answered.v1"

// ErasureService is the name under which the engine answers.
const ErasureService = "chargeback"

// erasureMigrationSQL keeps one row per answered erasure. The answer names
// no person; a repeated request sends it again and changes nothing else.
// closed_at marks a customer whose Organization was deleted (CloseCustomer).
// The status cannot say it: a customer that owes money is suspended too.
const erasureMigrationSQL = `
CREATE TABLE IF NOT EXISTS erasures (
	id TEXT PRIMARY KEY,
	answer JSONB NOT NULL,
	done_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE customers ADD COLUMN IF NOT EXISTS closed_at TIMESTAMPTZ;
`

// MigrationErasure is the schema version that adds the answered erasures.
// Located by content, like the others.
var MigrationErasure = func() int {
	for i, m := range migrations {
		if m == erasureMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// ErrErasureStillActive means a customer of a running Organization still has
// the address: the Organization sync would write it back at once, so nothing
// is erased and nothing is answered.
var ErrErasureStillActive = errors.New("the customer of a running Organization still has the address")

// ErrErasureNotInvoiced means a closed customer still gets an invoice. That
// invoice needs the name and tax data, so nothing is erased and nothing is
// answered until the draft is issued or deleted and the use is invoiced.
var ErrErasureNotInvoiced = errors.New("a closed customer has a draft or use that is not invoiced yet")

// ErasureRequest is what the coordinator asks.
type ErasureRequest struct {
	ID            string // the erasure id
	AddressDigest string // hex SHA-256 of "<erasure id>:<address in lower case>"
	KeepMonths    int    // how long this Sovereign keeps the records of a purchase
}

// ErasedItem is one kind of record that went.
type ErasedItem struct {
	What  string `json:"what"`
	Count int64  `json:"count"`
}

// KeptItem is one kind of record that stays. Until is a date (YYYY-MM-DD),
// or nil where no date ends the keeping by itself.
type KeptItem struct {
	What   string  `json:"what"`
	Count  int64   `json:"count"`
	Reason string  `json:"reason"`
	Until  *string `json:"until"`
}

// ErasureAnswer is the payload of ErasureAnsweredSubject.
type ErasureAnswer struct {
	ErasureID string       `json:"erasureId"`
	Service   string       `json:"service"`
	Removed   []ErasedItem `json:"removed"`
	Kept      []KeptItem   `json:"kept"`
}

const erasureLockKey = 7623

type erasureKind int

const (
	erasureText erasureKind = iota
	erasureJSON
	erasureList
)

// erasureColumn is one column in which a person's address can stand.
type erasureColumn struct {
	table, column string
	kind          erasureKind
}

// erasurePersonRows are the tables whose row belongs to the person: the row
// of the address is deleted.
var erasurePersonRows = []struct{ table, column, what string }{
	{"sessions", "email", "sign-in sessions"},
	{"pins", "email", "sign-in codes"},
	{"invites", "email", "invitations"},
	{"saved_views", "owner_email", "saved views"},
	{"notification_preferences", "email", "notification settings"},
	{"notification_deliveries", "recipient", "the log of notifications sent to the person"},
}

// erasureContacts are the columns that name the person as the contact of a
// customer, a partner, an estimate or an access; eraseContacts settles each.
var erasureContacts = []erasureColumn{
	{"customers", "admin_email", erasureText},
	{"customers", "name", erasureText},
	{"partners", "contact_email", erasureText},
	{"estimates", "contact_email", erasureText},
	{"role_bindings", "subject_email", erasureText},
	{"customer_payment_methods", "label", erasureText},
}

// erasureMentions are the columns of records that stay but may name the
// person: the address inside them becomes the pseudonym of the erasure.
var erasureMentions = func() []erasureColumn {
	var out []erasureColumn
	for _, t := range []struct {
		table   string
		kind    erasureKind
		columns string
	}{
		{"account_entries", erasureText, "reference note entered_by"},
		{"account_mappings", erasureText, "description updated_by"},
		{"audit_log", erasureText, "actor action"},
		{"audit_log", erasureJSON, "details"},
		{"budgets", erasureText, "name"},
		{"capacity_placements", erasureText, "updated_by"},
		{"capacity_pool_history", erasureText, "source note changed_by"},
		{"capacity_pools", erasureText, "source note updated_by"},
		{"capacity_resource_classes", erasureText, "set_by"},
		{"commercial_outbox", erasureText, "last_error"},
		{"contract_items", erasureText, "notes"},
		{"contracts", erasureText, "name po_reference notes"},
		{"cost_centre_resources", erasureText, "set_by"},
		{"cost_centres", erasureText, "name"},
		{"cost_sources", erasureText, "last_error"},
		{"customer_payment_methods", erasureText, "created_by removed_by"},
		{"customer_suspensions", erasureText, "reason error actor"},
		{"customers", erasureText, "po_reference external_account_id tax_exempt_reason suspension_reason tax_exemption_scan_ref"},
		{"entitlement_decisions", erasureText, "reason"},
		{"estimates", erasureJSON, "payload"},
		{"event_outbox", erasureText, "ce_subject last_error"},
		{"event_outbox", erasureJSON, "payload"},
		{"finance_periods", erasureText, "closed_by reopened_by reopen_reason"},
		{"finance_reconciliation_lines", erasureText, "detail"},
		{"finance_reconciliations", erasureText, "file_name ran_by"},
		{"invoice_allocations", erasureText, "allocated_by"},
		{"notification_deliveries", erasureText, "subject reason"},
		{"partners", erasureText, "name"},
		{"payment_intents", erasureText, "detail requested_by"},
		{"payments", erasureText, "recorded_by refund_reason note"},
		{"report_deliveries", erasureText, "subject error"},
		{"report_schedules", erasureText, "name"},
		{"role_bindings", erasureText, "granted_by"},
		{"saved_views", erasureText, "name"},
		{"saved_views", erasureJSON, "params"},
		{"spend_stops", erasureText, "last_error"},
		{"statement_disputes", erasureText, "reason opened_by resolved_by note"},
		{"statement_disputes", erasureJSON, "lines"},
		{"statements", erasureText, "cancel_reason dispute_reason"},
		{"usage_events", erasureText, "reason detail"},
	} {
		for _, c := range strings.Fields(t.columns) {
			out = append(out, erasureColumn{t.table, c, t.kind})
		}
	}
	return out
}()

// erasureLists are the recipient lists: the address leaves the list.
var erasureLists = []erasureColumn{
	{"budgets", "notify_emails", erasureList},
	{"collection_reminders", "recipients", erasureList},
	{"report_deliveries", "recipients", erasureList},
	{"report_schedules", "recipients", erasureList},
}

// erasureDocument is one kind of purchase record. at is the instant the
// keeping time counts from, customer the one the record belongs to, only what
// else makes it such a record. carries lists the columns searched for the
// address, so a document of another customer that names the person is reported
// too. end takes the records of customer $1 away on their end day; it is empty
// where they go with another record. The books keep the amounts of a booking and
// a reconciliation, without a name.
type erasureDocument struct {
	what, from, at, customer, only string
	carries                        []string
	end                            string
}

// erasureDocuments are the records of a purchase that stay as they were
// issued, for the keeping time of the Sovereign (erasure_ended.go ends it).
var erasureDocuments = []erasureDocument{
	{"issued invoices", "statements d", "COALESCE(d.issued_at, d.created_at)", "d.customer_id", " AND d.status <> 'draft'",
		[]string{"po_reference", "external_invoice_ref", "discount_detail", "tax_snapshot", "tax_lines", "tax_audit", "cost_centre_lines"},
		`DELETE FROM statements WHERE customer_id = $1`},
	{"electronic invoices", "einvoice_documents d JOIN statements s ON s.id = d.statement_id", "COALESCE(s.issued_at, s.created_at)", "s.customer_id", "",
		[]string{"document", "xml", "qr_payload", "submit_reason", "submit_reference"}, ""},
	{"name and tax data of the customer on its invoices", "customers d JOIN LATERAL (" + erasureIssued + ") i ON i.at IS NOT NULL", "i.at", "d.id", "", []string{"name"}, ""},
	{"credit notes", "credit_notes d", "d.issued_at", "d.customer_id", "", []string{"lines", "reason", "issued_by"},
		`DELETE FROM credit_notes WHERE customer_id = $1`},
	{"payments", "payments d", "d.paid_at", "d.customer_id", "", []string{"reference"}, `DELETE FROM payments WHERE customer_id = $1`},
	{"payment requests", "payment_intents d", "d.created_at", "d.customer_id", "", nil, `DELETE FROM payment_intents WHERE customer_id = $1`},
	{"entries of the customer's account", "account_entries d", "d.entered_at", "d.customer_id", "", nil,
		`DELETE FROM account_entries WHERE customer_id = $1`},
	{"invoice records handed to the finance system", "commercial_outbox d", "d.created_at", "d.customer_id", "",
		[]string{"document", "external_ref"}, `DELETE FROM commercial_outbox WHERE customer_id = $1`},
	{"booking lines", "finance_journal_lines d LEFT JOIN customers c ON c.slug = d.customer_slug", "(d.entry_date::timestamp AT TIME ZONE 'UTC')", "COALESCE(d.customer_id, c.id)",
		" AND (d.customer_name, d.reference, d.memo) <> ('', '', '')",
		[]string{"customer_name", "reference", "memo"},
		`UPDATE finance_journal_lines SET customer_name = '', reference = '', memo = ''
		WHERE customer_id = $1 OR customer_id IS NULL AND customer_slug = (SELECT slug FROM customers WHERE id = $1)`},
	{"reconciliation lines", "finance_reconciliation_lines d JOIN finance_reconciliations r ON r.id = d.run_id", "COALESCE(d.settled_date::timestamp AT TIME ZONE 'UTC', r.ran_at)", "d.customer_id",
		" AND (d.customer_name, d.gateway_reference, d.detail) <> ('', '', '')",
		[]string{"gateway_reference", "customer_name"},
		`UPDATE finance_reconciliation_lines SET customer_name = '', gateway_reference = '', detail = '' WHERE customer_id = $1`},
}

// erasureCast is the cast of the document columns that are not text.
var erasureCast = map[string]string{
	"discount_detail": "::jsonb", "tax_snapshot": "::jsonb", "tax_lines": "::jsonb", "tax_audit": "::jsonb",
	"cost_centre_lines": "::jsonb", "document": "::jsonb", "lines": "::jsonb",
}

// erasureIssued is the date of the last purchase record of customer d; no
// row has a date where the customer has none.
const erasureIssued = `SELECT GREATEST(
	(SELECT max(COALESCE(issued_at, created_at)) FROM statements WHERE customer_id = d.id AND status <> 'draft'),
	(SELECT max(issued_at) FROM credit_notes WHERE customer_id = d.id),
	(SELECT max(paid_at) FROM payments WHERE customer_id = d.id)) AS at`

const erasureDocumentReason = "The law on invoices asks to keep the records of a purchase."

// erasureWord matches an address inside a longer text.
const erasureWord = `[^\s"''<>(),;:=|/\[\]{}\\]+@[^\s"''<>(),;:=|/\[\]{}\\]+`

// erasurePattern matches address as a whole address inside a text or the
// text of a JSON document, never as a part of a longer address. An apostrophe
// after a letter or digit belongs to the address, any other one quotes it.
func erasurePattern(address string) string {
	return `(?:(?<=\\[bfnrt])|(?<![A-Za-z0-9._%+\-])(?<![A-Za-z0-9]'))` + regexp.QuoteMeta(address) + `(?![A-Za-z0-9\-]|\.[A-Za-z0-9])`
}

// EraseCustomer erases the person of the request from the engine's own rows
// and enqueues the answer, in one transaction. A request that was answered
// before sends the same answer again and changes nothing.
func (s *Store) EraseCustomer(ctx context.Context, req ErasureRequest) error {
	if req.ID == "" || req.AddressDigest == "" || req.KeepMonths < 1 {
		return fmt.Errorf("%w: an erasure needs an id, a digest and a keeping time", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, erasureLockKey); err != nil {
		return err
	}
	var answer []byte
	err = tx.QueryRowContext(ctx, `SELECT answer FROM erasures WHERE id = $1`, req.ID).Scan(&answer)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		e := erasure{tx: tx, req: req, out: ErasureAnswer{ErasureID: req.ID, Service: ErasureService, Removed: []ErasedItem{}, Kept: []KeptItem{}}}
		if err := e.run(ctx); err != nil {
			return mapErr(err)
		}
		if answer, err = json.Marshal(e.out); err != nil {
			return err
		}
		digest := ""
		if e.keepDigest {
			digest = req.AddressDigest
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO erasures (id, answer, keep_months, customers, address_digest, mentions_due)
			VALUES ($1, $2, $3, COALESCE($4::uuid[], '{}'), $5, $6::date)`, req.ID, answer, req.KeepMonths, pq.Array(e.toEnd), digest, e.mentionsDue); err != nil {
			return mapErr(err)
		}
	case err != nil:
		return err
	}
	if _, err := EnqueueEvent(ctx, tx, ErasureAnsweredSubject, req.ID, answer); err != nil {
		return err
	}
	return tx.Commit()
}

// erasure is one run over the engine's rows inside tx.
type erasure struct {
	tx      *sql.Tx
	req     ErasureRequest
	address string
	pattern string
	alias   string
	out     ErasureAnswer
	// What the daily run needs to end the keeping (erasure_ended.go).
	toEnd       []string // customers whose records still stand
	mentionsDue *string  // the next end day of a mention, YYYY-MM-DD
	keepDigest  bool
}

func (e *erasure) run(ctx context.Context) error {
	found, err := e.findAddress(ctx)
	if err != nil || !found {
		return err
	}
	e.pattern = erasurePattern(e.address)
	e.alias = "erased:" + e.req.ID
	ids, closed, err := e.customers(ctx)
	if err != nil {
		return err
	}
	if err := e.allInvoiced(ctx, closed); err != nil {
		return err
	}
	for _, step := range []func(context.Context) error{
		func(ctx context.Context) error { return e.documents(ctx, ids, closed) },
		func(ctx context.Context) error { return e.closedCustomers(ctx, closed) },
		e.contacts,
		e.personRows,
		e.lists,
		e.mentions,
	} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

// erasureSearch is every column the address is looked for in.
func erasureSearch() []erasureColumn {
	var cols []erasureColumn
	for _, r := range erasurePersonRows {
		cols = append(cols, erasureColumn{r.table, r.column, erasureText})
	}
	cols = append(cols, erasureContacts...)
	cols = append(cols, erasureLists...)
	return append(cols, erasureMentions...)
}

// findAddress looks for the address whose digest the request carries, as a
// whole value and inside longer texts.
func (e *erasure) findAddress(ctx context.Context) (bool, error) {
	var parts []string
	for _, c := range erasureSearch() {
		text := c.column
		from := c.table
		switch c.kind {
		case erasureJSON:
			text = `regexp_replace(` + c.column + `::text, '\\[bfnrt]', ' ', 'g')`
		case erasureList:
			text = "e"
			from += ", unnest(" + c.column + ") e"
		}
		where := " WHERE position('@' in " + text + ") > 0"
		parts = append(parts,
			"SELECT lower(btrim("+text+")) AS a FROM "+from+where,
			"SELECT lower(rtrim(m[1], '.')) FROM "+from+", regexp_matches("+text+", '("+erasureWord+")', 'g') m"+where)
	}
	for _, d := range erasureDocuments {
		for _, c := range d.carries {
			parts = append(parts, `SELECT lower(rtrim(m[1], '.')) FROM `+d.from+`, regexp_matches(regexp_replace(d.`+c+`::text, '\\[bfnrt]', ' ', 'g'), '(`+erasureWord+`)', 'g') m`)
		}
	}
	err := e.tx.QueryRowContext(ctx, `SELECT a FROM (`+strings.Join(parts, " UNION ")+`) t
		WHERE encode(sha256(convert_to($1 || ':' || a, 'UTF8')), 'hex') = $2 LIMIT 1`, e.req.ID, e.req.AddressDigest).Scan(&e.address)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// customers locks the customers whose contact is the person, in id order,
// and returns them with the closed ones among them.
func (e *erasure) customers(ctx context.Context) (ids, closed []string, err error) {
	rows, err := e.tx.QueryContext(ctx, `SELECT id::text, kind, closed_at IS NOT NULL FROM customers
		WHERE lower(btrim(admin_email)) = $1 ORDER BY id FOR UPDATE`, e.address)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, kind string
		var isClosed bool
		if err := rows.Scan(&id, &kind, &isClosed); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		if isClosed {
			closed = append(closed, id)
		} else if kind == "organization" {
			return nil, nil, fmt.Errorf("%w: customer %s", ErrErasureStillActive, id)
		}
	}
	return ids, closed, rows.Err()
}

// erasureNotInvoiced is true while the closed customer d still gets an
// invoice: a draft statement, or use of a billed customer in no issued
// statement. An informational customer pays nothing, so only its drafts count.
const erasureNotInvoiced = `(EXISTS (SELECT 1 FROM statements WHERE customer_id = d.id AND status = 'draft')
	OR d.charging = 'billed' AND EXISTS (
		SELECT 1 FROM usage_records u JOIN cost_sources s ON s.id = u.source_id AND NOT s.internal
		WHERE u.customer_id = d.id AND u.` + metricSKUFilter + `
		AND NOT EXISTS (SELECT 1 FROM statements i WHERE i.customer_id = d.id AND i.status <> 'draft'
			AND u.window_start >= i.period_start::timestamp AT TIME ZONE 'UTC'
			AND u.window_start < (i.period_end + 1)::timestamp AT TIME ZONE 'UTC')))`

// allInvoiced refuses while a closed customer still gets an invoice. The lock
// on the customer rows keeps a new draft out until this transaction ends.
func (e *erasure) allInvoiced(ctx context.Context, closed []string) error {
	var id string
	err := e.tx.QueryRowContext(ctx, `SELECT d.id::text FROM customers d WHERE d.closed_at IS NOT NULL
		AND (d.id = ANY($1::uuid[]) OR d.name ~* $2)
		AND `+erasureNotInvoiced+`
		ORDER BY d.id LIMIT 1`, pq.Array(closed), e.pattern).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("invoices still to come: %w", err)
	}
	return fmt.Errorf("%w: customer %s", ErrErasureNotInvoiced, id)
}

// closedCustomers forgets the person's closed customers, and the name of the
// person in that of another closed customer no purchase record names.
func (e *erasure) closedCustomers(ctx context.Context, closed []string) error {
	methods, names, err := e.forget(ctx, closed)
	if err != nil {
		return err
	}
	e.removed("stored payment methods", methods)
	e.removed("name and tax data of closed customers without an invoice", names)
	n, err := e.exec(ctx, `UPDATE customers d SET name = regexp_replace(name, $1, $2, 'gi'), updated_at = now()
		WHERE name ~* $1 AND closed_at IS NOT NULL AND (`+erasureIssued+`) IS NULL`, e.pattern, e.alias)
	if err != nil {
		return err
	}
	e.removed("names of closed customers without an invoice", n)
	return nil
}

// forget removes the stored payment methods of the closed customers, and the
// name and tax data of those no purchase record names, and counts both. The
// customer row stays: the usage history hangs on it.
func (e *erasure) forget(ctx context.Context, closed []string) (methods, names int64, err error) {
	methods, err = e.exec(ctx, `UPDATE customer_payment_methods SET status = 'removed', token = '', setup_id = '', setup_url = '',
		brand = '', last4 = '', exp_month = NULL, exp_year = NULL, label = '', removed_at = COALESCE(removed_at, now())
		WHERE customer_id = ANY($1::uuid[]) AND NOT (status = 'removed' AND (token, setup_id, setup_url, brand, last4, label) = ('', '', '', '', '', '')
			AND exp_month IS NULL AND exp_year IS NULL)`, pq.Array(closed))
	if err != nil {
		return 0, 0, err
	}
	names, err = e.exec(ctx, `UPDATE customers d SET name = $2, tax_registration_number = '', tax_exempt_reason = '',
		tax_exemption_number = '', tax_exemption_scan_ref = '', updated_at = now()
		WHERE id = ANY($1::uuid[])
		AND (name, tax_registration_number, tax_exempt_reason, tax_exemption_number, tax_exemption_scan_ref) <> ($2, '', '', '', '')
		AND (`+erasureIssued+`) IS NULL`, pq.Array(closed), e.alias)
	return methods, names, err
}

// contacts blanks the address where the person is a contact. The contact of
// a customer or partner that is still served stays, with its access, and the
// answer says so: without it the invoices would reach nobody.
func (e *erasure) contacts(ctx context.Context) error {
	const running = "It is the contact of a customer that is still served, whose name, tax data and payment methods stay too; name another contact to remove it."
	var kept int64
	if err := e.tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM customers WHERE lower(btrim(admin_email)) = $1 AND closed_at IS NULL)
		+ (SELECT count(*) FROM partners WHERE lower(btrim(contact_email)) = $1 AND status = 'active')`, e.address).Scan(&kept); err != nil {
		return err
	}
	if kept > 0 {
		e.out.Kept = append(e.out.Kept, KeptItem{What: "contact address", Count: kept, Reason: running})
	}
	if err := e.tx.QueryRowContext(ctx, `SELECT count(*) FROM customers WHERE closed_at IS NULL
		AND concat_ws(' ', name, po_reference, external_account_id, tax_exempt_reason, suspension_reason, tax_exemption_scan_ref) ~* $1`, e.pattern).Scan(&kept); err != nil {
		return err
	}
	if kept > 0 {
		e.out.Kept = append(e.out.Kept, KeptItem{What: "mentions in the data of customers still served", Count: kept,
			Reason: "The next invoice carries this data; correct it at the customer to remove them."})
	}
	var blanked int64
	for _, q := range []string{
		`UPDATE customers SET admin_email = '', updated_at = now() WHERE lower(btrim(admin_email)) = $1 AND closed_at IS NOT NULL`,
		`UPDATE partners SET contact_email = '', updated_at = now() WHERE lower(btrim(contact_email)) = $1 AND status <> 'active'`,
		`UPDATE estimates SET contact_email = NULL, client_hash = '', lead = false WHERE lower(btrim(contact_email)) = $1`,
	} {
		n, err := e.exec(ctx, q, e.address)
		if err != nil {
			return err
		}
		blanked += n
	}
	e.removed("contact address", blanked)
	if err := e.tx.QueryRowContext(ctx, `SELECT count(*) FROM role_bindings WHERE subject_email = $1 AND scope_kind = 'sovereign'`, e.address).Scan(&kept); err != nil {
		return err
	}
	if kept > 0 {
		e.out.Kept = append(e.out.Kept, KeptItem{What: "access rights over the whole Sovereign", Count: kept,
			Reason: "They belong to a person who runs the Sovereign; withdraw the right first to remove them."})
	}
	n, err := e.exec(ctx, `DELETE FROM role_bindings b WHERE subject_email = $1 AND scope_kind <> 'sovereign'
		AND NOT EXISTS (SELECT 1 FROM customers c WHERE c.id = b.customer_id AND lower(btrim(c.admin_email)) = $1)
		AND NOT EXISTS (SELECT 1 FROM partners p WHERE p.party_customer_id = b.customer_id AND p.status = 'active' AND lower(btrim(p.contact_email)) = $1)`, e.address)
	if err != nil {
		return err
	}
	e.removed("access rights", n)
	n, err = e.exec(ctx, `UPDATE customer_payment_methods SET label = '' WHERE label ~* $1`, e.pattern)
	if err != nil {
		return err
	}
	e.removed("labels of payment methods", n)
	return nil
}

func (e *erasure) personRows(ctx context.Context) error {
	for _, r := range erasurePersonRows {
		n, err := e.exec(ctx, `DELETE FROM `+r.table+` WHERE lower(btrim(`+r.column+`)) = $1`, e.address)
		if err != nil {
			return err
		}
		e.removed(r.what, n)
	}
	return nil
}

func (e *erasure) lists(ctx context.Context) error {
	var total int64
	for _, c := range erasureLists {
		n, err := e.exec(ctx, `UPDATE `+c.table+` SET `+c.column+` = ARRAY(SELECT x FROM unnest(`+c.column+`) WITH ORDINALITY u(x, o)
			WHERE x !~* $1 ORDER BY o) WHERE EXISTS (SELECT 1 FROM unnest(`+c.column+`) x WHERE x ~* $1)`, e.pattern)
		if err != nil {
			return err
		}
		total += n
	}
	e.removed("entries in recipient lists", total)
	return nil
}

// mentions replaces the address in the records that stay by the pseudonym of
// the erasure: what was done stays readable, not who the person was. The data
// of a customer that is still served stays (contacts reports it).
func (e *erasure) mentions(ctx context.Context) error {
	var total int64
	for _, c := range erasureMentions {
		cast, only := "", ""
		if c.kind == erasureJSON {
			cast = "::jsonb"
		}
		if c.table == "customers" {
			only = " AND closed_at IS NOT NULL"
		}
		n, err := e.exec(ctx, `UPDATE `+c.table+` SET `+c.column+` = regexp_replace(`+c.column+`::text, $1, $2, 'gi')`+cast+`
			WHERE `+c.column+`::text ~* $1`+only, e.pattern, e.alias)
		if err != nil {
			return err
		}
		total += n
	}
	e.removed("mentions in the history, now a pseudonym", total)
	return nil
}

func (e *erasure) exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := e.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("erasure %q: %w", strings.Join(strings.Fields(query)[:3], " "), err)
	}
	return res.RowsAffected()
}

func (e *erasure) removed(what string, n int64) {
	if n > 0 {
		e.out.Removed = append(e.out.Removed, ErasedItem{What: what, Count: n})
	}
}
