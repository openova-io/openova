package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

const (
	erasePerson    = "jane.doe+shop@example.com"
	eraseNeighbour = "x" + erasePerson        // ends in the address
	eraseLonger    = erasePerson + ".example" // begins with it
	eraseID        = "4c5a0c52-7c1b-4f0e-9d3a-1f2e3d4c5b6a"
	eraseClosed    = "00000000-0000-4000-8000-000000000001" // with an invoice
	eraseEmpty     = "00000000-0000-4000-8000-000000000002" // closed, no invoice
	eraseStatement = "00000000-0000-4000-8000-000000000003"
	eraseServed    = "00000000-0000-4000-8000-000000000004"
)

func eraseRequest(id string) store.ErasureRequest {
	sum := sha256.Sum256([]byte(id + ":" + erasePerson))
	return store.ErasureRequest{ID: id, AddressDigest: hex.EncodeToString(sum[:]), KeepMonths: 84}
}

// eraseKeptColumns are the text columns the erasure leaves alone, each with
// its reason. A whole table stands as "table.*".
var eraseKeptColumns = map[string]string{
	"erasures.*":                                     "the answers: ids, counts and dates, no person; a salted digest until its last use",
	"erasure_ended.*":                                "kinds and counts, no person",
	"account_entries.kind":                           "a fixed word",
	"account_entries.currency":                       "a currency code",
	"account_mappings.key":                           "a key of the chart of accounts",
	"account_mappings.account_code":                  "a number of the chart of accounts",
	"allocation_settings.*":                          "a setting of the Sovereign",
	"billing_settings.*":                             "the seller's own data",
	"budget_alerts.*":                                "a period",
	"budgets.currency":                               "a currency code",
	"budgets.period":                                 "a fixed word",
	"budgets.thresholds":                             "numbers",
	"capacity_placements.sku":                        "a price key",
	"capacity_placements.class":                      "a fixed word",
	"capacity_pool_history.resource":                 "a resource kind",
	"capacity_pool_resources.*":                      "a resource kind",
	"capacity_pools.name":                            "a name of the Sovereign's hardware",
	"capacity_pools.classes":                         "fixed words",
	"capacity_regions.*":                             "names of regions",
	"capacity_resource_classes.resource_id":          "the id of a cloud resource",
	"capacity_resource_classes.class":                "a fixed word",
	"capacity_resource_kinds.*":                      "names of resource kinds",
	"capacity_zones.*":                               "names of zones",
	"collection_reminders.kind":                      "a fixed word",
	"commercial_outbox.doc_type":                     "a fixed word",
	"commercial_outbox.idempotency_key":              "a key made of ids",
	"commercial_outbox.document":                     "a purchase record, reported as kept",
	"commercial_outbox.external_ref":                 "a purchase record, reported as kept",
	"contract_items.kind":                            "a fixed word",
	"contract_items.sku":                             "a price key",
	"contract_items.unit":                            "a unit",
	"contracts.currency":                             "a currency code",
	"contracts.status":                               "a fixed word",
	"cost_centre_resources.resource_id":              "the id of a cloud resource",
	"cost_centre_rules.*":                            "tags of cloud resources",
	"cost_centres.code":                              "a code",
	"cost_sources.kind":                              "a fixed word",
	"cost_sources.region":                            "a region",
	"cost_sources.project_id":                        "the id of a cloud project",
	"cost_sources.domain_id":                         "the id of a cloud account",
	"cost_sources.status":                            "a fixed word",
	"cost_sources.scope_token":                       "a random token",
	"cost_sources.layer":                             "a fixed word",
	"cost_sources.overage_mode":                      "a fixed word",
	"cost_sources.link_mode":                         "a fixed word",
	"cost_usage_daily.*":                             "measured use of cloud resources",
	"credentials.*":                                  "a cloud key, not a person",
	"credit_notes.number":                            "a purchase record, reported as kept",
	"credit_notes.kind":                              "a fixed word",
	"credit_notes.currency":                          "a currency code",
	"credit_notes.reason":                            "a purchase record, reported as kept",
	"credit_notes.issued_by":                         "a purchase record, reported as kept",
	"credit_notes.lines":                             "a purchase record, reported as kept",
	"currency_rates.*":                               "exchange rates",
	"customer_payment_methods.gateway":               "the name of a gateway",
	"customer_payment_methods.status":                "a fixed word",
	"customer_payment_methods.token":                 "emptied with a closed customer",
	"customer_payment_methods.setup_id":              "emptied with a closed customer",
	"customer_payment_methods.setup_url":             "emptied with a closed customer",
	"customer_payment_methods.brand":                 "emptied with a closed customer",
	"customer_payment_methods.last4":                 "emptied with a closed customer",
	"customer_suspensions.action":                    "a fixed word",
	"customer_suspensions.source":                    "a fixed word",
	"customers.slug":                                 "the short name of the Organization",
	"customers.kind":                                 "a fixed word",
	"customers.org_slug":                             "the short name of the Organization",
	"customers.org_former_slug":                      "the short name of the Organization",
	"customers.org_tenant_id":                        "an id of the Organization",
	"customers.org_uid":                              "an id of the Organization",
	"customers.org_candidate_tenant_id":              "an id of the Organization",
	"customers.org_candidate_uid":                    "an id of the Organization",
	"customers.billing_mode":                         "a fixed word",
	"customers.status":                               "a fixed word",
	"customers.plan_slug":                            "a plan",
	"customers.charging":                             "a fixed word",
	"customers.payment_model":                        "a fixed word",
	"customers.payment_method":                       "a fixed word",
	"customers.gateway_name":                         "the name of a gateway",
	"customers.tax_registration_number":              "emptied with a closed customer, or kept with its invoices",
	"customers.suspension_source":                    "a fixed word",
	"customers.party_kind":                           "a fixed word",
	"customers.tax_country":                          "a country",
	"customers.tax_region":                           "a region",
	"customers.tax_exemption_number":                 "emptied with a closed customer, or kept with its invoices",
	"default_offer.*":                                "a state of the Sovereign",
	"discounts.*":                                    "a discount of the catalog",
	"einvoice_documents.*":                           "a purchase record, reported as kept",
	"entitlement_decisions.id":                       "an id",
	"entitlement_decisions.org_slug":                 "the short name of the Organization",
	"entitlement_decisions.decision":                 "a fixed word",
	"entitlement_decisions.superseded_by":            "an id",
	"estimates.price_book_name":                      "a price book",
	"estimates.currency":                             "a currency code",
	"estimates.region":                               "a region",
	"estimates.client_hash":                          "emptied with the contact address",
	"event_outbox.id":                                "an id",
	"event_outbox.subject":                           "the name of an event",
	"feature_group_settings.*":                       "the catalog",
	"features.*":                                     "the catalog",
	"finance_journal_lines.*":                        "a purchase record, reported as kept",
	"finance_periods.period":                         "a month",
	"finance_periods.status":                         "a fixed word",
	"finance_reconciliation_lines.bucket":            "a fixed word",
	"finance_reconciliation_lines.currency":          "a currency code",
	"finance_reconciliation_lines.customer_name":     "a purchase record, reported as kept",
	"finance_reconciliation_lines.gateway_reference": "a purchase record, reported as kept",
	"finance_reconciliations.gateway":                "the name of a gateway",
	"finance_reconciliations.source":                 "a fixed word",
	"finance_reconciliations.currency":               "a currency code",
	"group_role_mappings.*":                          "a group of the sign-in service",
	"icons.*":                                        "the catalog",
	"instance_statements.*":                          "a digest of figures",
	"invites.token":                                  "goes with its row",
	"notification_deliveries.event_key":              "the name of an event",
	"notification_deliveries.channel":                "a fixed word",
	"notification_deliveries.locale":                 "a language",
	"notification_deliveries.status":                 "a fixed word",
	"notification_preferences.event_key":             "goes with its row",
	"notification_preferences.channels":              "goes with its row",
	"notification_preferences.locale":                "goes with its row",
	"offer_versions.*":                               "the catalog",
	"package_entitlements.*":                         "the catalog",
	"package_settings.*":                             "the catalog",
	"partner_retail_rules.*":                         "a price rule",
	"partner_tiers.*":                                "the catalog",
	"partners.slug":                                  "the short name of the partner",
	"partners.bill_to":                               "a fixed word",
	"partners.status":                                "a fixed word",
	"payment_intents.purpose":                        "a fixed word",
	"payment_intents.currency":                       "a currency code",
	"payment_intents.gateway":                        "the name of a gateway",
	"payment_intents.status":                         "a fixed word",
	"payment_intents.reference":                      "the gateway's own number",
	"payment_intents.pay_url":                        "an address of the gateway",
	"payment_intents.wallet_state":                   "a fixed word",
	"payment_intents.wallet_ledger_row":              "an id",
	"payment_intents.wallet_order":                   "an id",
	"payments.method":                                "a fixed word",
	"payments.reference":                             "a purchase record, reported as kept",
	"payments.status":                                "a fixed word",
	"payments.gateway":                               "the name of a gateway",
	"payments.purpose":                               "a fixed word",
	"pins.code_hash":                                 "goes with its row",
	"price_books.*":                                  "the catalog",
	"price_items.*":                                  "the catalog",
	"rated_lines.*":                                  "the lines of an invoice: price keys and their names",
	"report_schedules.cadence":                       "a fixed word",
	"report_schedules.sections":                      "fixed words",
	"resource_inventory.*":                           "names and tags of cloud resources",
	"role_bindings.role":                             "a fixed word",
	"role_bindings.scope_kind":                       "a fixed word",
	"saved_views.page":                               "the name of a page",
	"sessions.token":                                 "goes with its row",
	"sessions.role":                                  "goes with its row",
	"sku_shapes.*":                                   "the catalog",
	"statement_disputes.currency":                    "a currency code",
	"statement_disputes.status":                      "a fixed word",
	"statements.currency":                            "a currency code",
	"statements.status":                              "a fixed word",
	"source_payments.order_id":                       "the id of an order",
	"statements.discount_detail":                     "a purchase record, reported as kept",
	"statements.discount_rule":                       "a fixed word",
	"statements.invoice_number":                      "a purchase record, reported as kept",
	"statements.po_reference":                        "a purchase record, reported as kept",
	"statements.external_invoice_ref":                "a purchase record, reported as kept",
	"statements.tax_snapshot":                        "a purchase record, reported as kept",
	"statements.statement_kind":                      "a fixed word",
	"statements.tax_lines":                           "a purchase record, reported as kept",
	"statements.tax_audit":                           "a purchase record, reported as kept",
	"statements.cost_centre_lines":                   "a purchase record, reported as kept",
	"tax_categories.*":                               "a tax rule",
	"tax_rules.*":                                    "a tax rule",
	"uplink.*":                                       "a setting of the Sovereign",
	"uplink_statements.*":                            "a digest of figures",
	"usage_events.source":                            "the name of a service",
	"usage_events.id":                                "an id",
	"usage_events.subject":                           "the name of an event",
	"usage_events.org_slug":                          "the short name of the Organization",
	"usage_events.resource_kind":                     "a resource kind",
	"usage_events.model":                             "the name of a model",
	"usage_events.lines":                             "measured use",
	"usage_events.data":                              "the digest or the figures of a use event",
	"usage_records.*":                                "measured use of cloud resources",
}

type eraseColumn struct{ table, name, dataType string }

func eraseSchema(t *testing.T, db *sql.DB) []eraseColumn {
	t.Helper()
	rows, err := db.Query(`SELECT c.table_name, c.column_name, c.data_type
		FROM information_schema.columns c JOIN information_schema.tables t USING (table_schema, table_name)
		WHERE table_schema = current_schema() AND t.table_type = 'BASE TABLE'
		AND c.data_type IN ('text', 'jsonb', 'ARRAY', 'character varying') ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []eraseColumn
	for rows.Next() {
		var c eraseColumn
		if err := rows.Scan(&c.table, &c.name, &c.dataType); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

// TestErasure_EveryTextColumnIsSettled turns red when a migration adds a
// column that can hold a person and nobody said what an erasure does to it.
func TestErasure_EveryTextColumnIsSettled(t *testing.T) {
	st := testdb.Open(t)
	erased := store.ErasureColumns()
	seen := map[string]bool{}
	for _, c := range eraseSchema(t, st.DB()) {
		key := c.table + "." + c.name
		seen[key], seen[c.table+".*"] = true, true
		_, goes := erased[key]
		_, stays := eraseKeptColumns[key]
		_, whole := eraseKeptColumns[c.table+".*"]
		if goes == (stays || whole) {
			t.Errorf("%s: erased %v, kept with a reason %v; name it in exactly one place", key, goes, stays || whole)
		}
	}
	for key := range erased {
		if !seen[key] {
			t.Errorf("%s is erased but does not exist", key)
		}
	}
	for key := range eraseKeptColumns {
		if !seen[key] {
			t.Errorf("%s is kept but does not exist", key)
		}
	}
}

// eraseSeedValues are the columns a CHECK or a key holds to a value.
var eraseSeedValues = map[string]string{
	"capacity_pools.name":            "pool #",
	"cost_sources.customer_id":       eraseClosed,
	"finance_periods.period":         "2026-0#",
	"invoice_allocations.payment_id": "90000#",
}

// eraseAllowedWords gives, for each column a CHECK holds to a list of words,
// the first of them.
func eraseAllowedWords(t *testing.T, db *sql.DB, table string) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT m[1], m[2] FROM pg_constraint c,
		regexp_match(pg_get_constraintdef(c.oid), '^CHECK \(\(\(?(\w+) = ANY \(\(?ARRAY\[''([\w-]+)''') m
		WHERE c.contype = 'c' AND c.conrelid = $1::regclass AND m IS NOT NULL`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var c, v string
		if err := rows.Scan(&c, &v); err != nil {
			t.Fatal(err)
		}
		out[c] = v
	}
	return out
}

// eraseSeedAll writes one row into every table with an erased column, with
// the person, a neighbour and a longer address in each of those columns.
func eraseSeedAll(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// The rows go in in any order.
	if _, err := conn.ExecContext(ctx, `SET session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SET session_replication_role = DEFAULT`) }()

	tables := map[string][]string{}
	for key := range store.ErasureColumns() {
		table, column, _ := strings.Cut(key, ".")
		tables[table] = append(tables[table], column)
	}
	// The rows those tables point at, so that every reference holds.
	parents, err := db.Query(`WITH RECURSIVE need(oid) AS (
		SELECT t::regclass::oid FROM unnest($1::text[]) t
		UNION SELECT c.confrelid FROM pg_constraint c JOIN need ON c.conrelid = need.oid WHERE c.contype = 'f')
		SELECT oid::regclass::text FROM need`, pq.Array(slices.Collect(maps.Keys(tables))))
	if err != nil {
		t.Fatal(err)
	}
	for parents.Next() {
		var table string
		if err := parents.Scan(&table); err != nil {
			t.Fatal(err)
		}
		tables[table] = append(tables[table], []string{}...)
	}
	_ = parents.Close()
	mention := "By " + strings.ToUpper(erasePerson) + ", not " + eraseNeighbour + " or " + eraseLonger + "."
	object, _ := json.Marshal(map[string]string{"by": erasePerson, "note": "line\n" + mention})
	list := "{" + erasePerson + "," + eraseNeighbour + "}"
	whole := map[string]bool{}
	for _, c := range []string{"sessions.email", "pins.email", "invites.email", "saved_views.owner_email", "notification_preferences.email",
		"notification_deliveries.recipient", "partners.contact_email", "estimates.contact_email", "role_bindings.subject_email"} {
		whole[c] = true
	}
	for table, columns := range tables {
		if table == "customers" {
			continue
		}
		for n, address := range []string{erasePerson, eraseNeighbour} {
			values := map[string]string{}
			rows, err := conn.QueryContext(ctx, `SELECT column_name, data_type FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = $1 AND (column_name = 'id' OR (is_nullable = 'NO' AND column_default IS NULL AND is_identity = 'NO'))`, table)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var name, typ string
				if err := rows.Scan(&name, &typ); err != nil {
					t.Fatal(err)
				}
				switch {
				case typ == "uuid":
					values[name] = fmt.Sprintf("00000000-0000-4000-8000-0000000000a%d", n)
				case typ == "jsonb":
					values[name] = "{}"
				case strings.HasPrefix(typ, "timestamp"), typ == "date":
					values[name] = fmt.Sprintf("2026-01-1%d", n+5)
				case typ == "boolean":
					values[name] = "false"
				case typ == "text":
					values[name] = fmt.Sprintf("k%d", n)
				case typ == "ARRAY":
					values[name] = "{}"
				case typ == "bytea":
					values[name] = "x"
				case name == "id" || strings.HasSuffix(name, "_id"):
					values[name] = fmt.Sprint(900001 + n)
				default:
					values[name] = fmt.Sprint(n + 1)
				}
			}
			_ = rows.Close()
			for _, c := range columns {
				key := table + "." + c
				switch {
				case whole[key]:
					values[c] = address
				case store.ErasureColumns()[key] == "jsonb":
					values[c] = string(object)
				case store.ErasureColumns()[key] == "list":
					values[c] = list
				default:
					values[c] = mention
				}
			}
			if _, ok := values["customer_id"]; ok {
				values["customer_id"] = eraseClosed
			}
			for c, v := range eraseAllowedWords(t, db, table) {
				if _, ok := values[c]; ok {
					values[c] = v
				}
			}
			for key, v := range eraseSeedValues {
				if tbl, c, _ := strings.Cut(key, "."); tbl == table {
					values[c] = strings.ReplaceAll(v, "#", fmt.Sprint(n+1))
				}
			}
			var names, marks []string
			var args []any
			for name := range values {
				names = append(names, name)
			}
			sort.Strings(names)
			for i, name := range names {
				marks = append(marks, fmt.Sprintf("$%d", i+1))
				args = append(args, values[name])
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO `+table+` (`+strings.Join(names, ", ")+`) VALUES (`+strings.Join(marks, ", ")+`)`, args...); err != nil { //nolint:gosec // G202: table and column names of the schema under test
				t.Errorf("seed %s: %v", table, err)
			}
		}
	}
}

func eraseExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

func eraseCustomer(t *testing.T, db *sql.DB, id, slug, kind, status string) {
	t.Helper()
	eraseExec(t, db, `INSERT INTO customers (id, slug, name, admin_email, kind, status, tax_registration_number, po_reference)
		VALUES ($1, $2, $3, $4, $5, $6, 'TAX-1', $7)`, id, slug, "Shop of "+erasePerson, erasePerson, kind, status, "order of "+erasePerson)
}

// eraseHits counts the rows of a table that name the address, whole.
func eraseHits(t *testing.T, db *sql.DB, address string) map[string]int {
	t.Helper()
	tables := map[string]bool{}
	for _, c := range eraseSchema(t, db) {
		tables[c.table] = true
	}
	quoted := strings.NewReplacer(".", `\.`, "+", `\+`).Replace(address)
	out := map[string]int{}
	for table := range tables {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM `+table+` t
			WHERE regexp_replace(t::text, '\\+[bfnrt]', ' ', 'g') ~* $1`, `(^|[^a-z0-9.+_%-])`+quoted+`($|[^a-z0-9.-]|\.($|[^a-z0-9]))`).Scan(&n); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if n > 0 {
			out[table] = n
		}
	}
	return out
}

func eraseAnswers(t *testing.T, st *store.Store) []store.ErasureAnswer {
	t.Helper()
	events, err := st.DueEvents(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.ErasureAnswer
	for _, e := range events {
		if e.Subject != store.ErasureAnsweredSubject {
			continue
		}
		if strings.Contains(string(e.Payload), "@") {
			t.Errorf("the answer carries an address: %s", e.Payload)
		}
		var a store.ErasureAnswer
		if err := json.Unmarshal(e.Payload, &a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func eraseKeptItem(a store.ErasureAnswer, what string) *store.KeptItem {
	for i := range a.Kept {
		if a.Kept[i].What == what {
			return &a.Kept[i]
		}
	}
	return nil
}

// TestErasure_RemovesThePersonEverywhere walks the whole schema.
func TestErasure_RemovesThePersonEverywhere(t *testing.T) {
	st := testdb.Open(t)
	db := st.DB()
	eraseCustomer(t, db, eraseClosed, "closed", "organization", "suspended")
	eraseCustomer(t, db, eraseEmpty, "empty", "organization", "suspended")
	eraseClose(t, st, eraseClosed)
	eraseClose(t, st, eraseEmpty)
	eraseSeedAll(t, db)
	eraseExec(t, db, `UPDATE partners SET status = 'suspended'`)
	eraseExec(t, db, `UPDATE statements SET customer_id = $1, status = 'issued', issued_at = '2026-03-31'`, eraseClosed)
	// The invoice is the last record of the purchase; what the seed left to a
	// default is dated today.
	for column, table := range map[string]string{"issued_at": "credit_notes", "paid_at": "payments", "entered_at": "account_entries"} {
		eraseExec(t, db, `UPDATE `+table+` SET `+column+` = '2026-03-30'`)
	}
	for _, table := range []string{"payment_intents", "commercial_outbox"} {
		eraseExec(t, db, `UPDATE `+table+` SET created_at = '2026-03-30'`)
	}
	if t.Failed() {
		return
	}
	neighbours, longer := eraseHits(t, db, eraseNeighbour), eraseHits(t, db, eraseLonger)
	if err := st.EraseCustomer(context.Background(), eraseRequest(eraseID)); err != nil {
		t.Fatal(err)
	}
	left := eraseHits(t, db, erasePerson)
	// The name of a customer with an invoice is part of the invoice; a right on
	// the whole Sovereign is a colleague's, not a customer's. Both are reported.
	if fmt.Sprint(left) != "map[customers:1 role_bindings:1]" {
		t.Errorf("the address is still in %v, want only the name on the invoices and the right on the Sovereign", left)
	}
	// The log rows and saved views of the person go whole, with every other
	// address they name.
	for _, gone := range []string{"notification_deliveries", "saved_views"} {
		neighbours[gone]--
		longer[gone]--
	}
	if got := eraseHits(t, db, eraseNeighbour); fmt.Sprint(got) != fmt.Sprint(neighbours) {
		t.Errorf("a neighbour's address: rows %v, before %v", got, neighbours)
	}
	if got := eraseHits(t, db, eraseLonger); fmt.Sprint(got) != fmt.Sprint(longer) {
		t.Errorf("a longer address: rows %v, want %v", got, longer)
	}
	var name, tax, mail string
	for id, want := range map[string]string{eraseClosed: "Shop of " + erasePerson + "|TAX-1|", eraseEmpty: "erased:" + eraseID + "||"} {
		if err := db.QueryRow(`SELECT name, tax_registration_number, admin_email FROM customers WHERE id = $1`, id).Scan(&name, &tax, &mail); err != nil {
			t.Fatal(err)
		}
		if got := name + "|" + tax + "|" + mail; got != want {
			t.Errorf("customer %s: %q, want %q", id, got, want)
		}
	}
	answers := eraseAnswers(t, st)
	if len(answers) != 1 {
		t.Fatalf("%d answers, want one", len(answers))
	}
	a := answers[0]
	if a.ErasureID != eraseID || a.Service != "chargeback" || len(a.Removed) == 0 {
		t.Errorf("answer %+v", a)
	}
	if k := eraseKeptItem(a, "issued invoices"); k == nil || k.Reason == "" || k.Until == nil || *k.Until != "2033-03-31" {
		t.Errorf("issued invoices kept as %+v, want until 2033-03-31", k)
	}
	if len(a.Kept) < 3 {
		t.Errorf("kept %+v, want the invoices, the name on them and the right on the Sovereign", a.Kept)
	}

	// The same request again sends the same answer and changes nothing.
	eraseExec(t, db, `INSERT INTO invites (token, email, customer_id, expires_at) SELECT 'later', $1, id, now() FROM customers LIMIT 1`, erasePerson)
	if err := st.EraseCustomer(context.Background(), eraseRequest(eraseID)); err != nil {
		t.Fatal(err)
	}
	answers = eraseAnswers(t, st)
	if len(answers) != 2 || fmt.Sprint(answers[0].Removed) != fmt.Sprint(answers[1].Removed) {
		t.Errorf("a repeated request answered %+v", answers)
	}
	if n := eraseHits(t, db, erasePerson)["invites"]; n != 1 {
		t.Errorf("a repeated request changed rows: %d invites", n)
	}
}

// TestErasure_RunningOrganizationIsNotErased: no change and no answer, so
// the report names the engine as missing.
func TestErasure_RunningOrganizationIsNotErased(t *testing.T) {
	st := testdb.Open(t)
	eraseCustomer(t, st.DB(), eraseServed, "served", "organization", "active")
	before := eraseHits(t, st.DB(), erasePerson)
	if err := st.EraseCustomer(context.Background(), eraseRequest(eraseID)); !errors.Is(err, store.ErrErasureStillActive) {
		t.Fatalf("error %v, want ErrErasureStillActive", err)
	}
	if got := eraseHits(t, st.DB(), erasePerson); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Errorf("rows %v, before %v", got, before)
	}
	if a := eraseAnswers(t, st); len(a) != 0 {
		t.Errorf("answered %+v", a)
	}
}

// TestErasure_ContactOfAServedCustomerStays: the address of an external
// customer and the right over the Sovereign stay, and the answer says so.
func TestErasure_ContactOfAServedCustomerStays(t *testing.T) {
	st := testdb.Open(t)
	eraseCustomer(t, st.DB(), eraseServed, "served", "external", "active")
	eraseExec(t, st.DB(), `INSERT INTO role_bindings (subject_email, role, scope_kind) VALUES ($1, 'sovereign-admin', 'sovereign')`, erasePerson)
	if err := st.EraseCustomer(context.Background(), eraseRequest(eraseID)); err != nil {
		t.Fatal(err)
	}
	a := eraseAnswers(t, st)
	if len(a) != 1 {
		t.Fatalf("%d answers", len(a))
	}
	for _, what := range []string{"contact address", "access rights over the whole Sovereign"} {
		if k := eraseKeptItem(a[0], what); k == nil || k.Count != 1 || k.Reason == "" || k.Until != nil {
			t.Errorf("%s kept as %+v", what, k)
		}
	}
	var mail string
	var bindings int
	if err := st.DB().QueryRow(`SELECT admin_email, (SELECT count(*) FROM role_bindings WHERE subject_email = admin_email) FROM customers`).Scan(&mail, &bindings); err != nil {
		t.Fatal(err)
	}
	if mail != erasePerson || bindings != 2 {
		t.Errorf("contact %q with %d rights, want both rights kept", mail, bindings)
	}
}

// TestErasure_UnknownPerson answers with nothing removed and nothing kept.
func TestErasure_UnknownPerson(t *testing.T) {
	st := testdb.Open(t)
	if err := st.EraseCustomer(context.Background(), eraseRequest(eraseID)); err != nil {
		t.Fatal(err)
	}
	a := eraseAnswers(t, st)
	if len(a) != 1 || a[0].Removed == nil || a[0].Kept == nil || len(a[0].Removed)+len(a[0].Kept) != 0 {
		t.Errorf("answers %+v, want one with two empty lists", a)
	}
}
