package store

// Billing's own part of a customer's erasure against a real PostgreSQL
// (BSS-622). Same gate as voucher_integration_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// What the erasure does with a column. Every column of billing's database has
// one of these, so a new one is judged before it can hold a person's data.
const (
	noPerson  = "holds nothing of a person"
	erased    = "goes"
	pseudonym = "a mention becomes the pseudonym"
	keptUser  = "stays: the user id, named in the report"
)

var erasureColumns = map[string]map[string]string{
	"customers": {"id": noPerson, "user_id": keptUser, "tenant_id": noPerson, "stripe_customer_id": erased, "email": erased, "created_at": noPerson},
	"orders": {"currency": noPerson, "id": noPerson, "customer_id": noPerson, "tenant_id": noPerson, "plan_id": noPerson, "apps": noPerson, "addons": noPerson,
		"amount_omr": noPerson, "amount_baisa": noPerson, "status": noPerson, "stripe_session_id": erased, "created_at": noPerson,
		"promo_code": noPerson, "topology": noPerson, "price_source": noPerson, "package_sku": noPerson, "addon_lines": noPerson,
		"offer_version": noPerson, "overage_mode": noPerson, "grow_ceiling": noPerson, "spend_limit_month": noPerson,
		"prepaid_baisa": noPerson, "same_purchase_judged": noPerson,
		// The catalog names of the applications a change of the order gives up.
		"org_change": noPerson,
		// One of billing's own words and two times of billing's clock
		// (awaiting_launch.go): nothing a person typed. They stay as long as their
		// order: launch_started_at decides whether a payment may go back.
		"launch_state": noPerson, "launch_tried_at": noPerson, "launch_started_at": noPerson,
		// What the installation said of a change that failed; no person is named.
		"launch_failure": noPerson},
	"settings": {"id": noPerson, "stripe_public_key": noPerson, "updated_at": noPerson, "purchase_records_keep_months": noPerson},
	"promo_codes": {"currency": noPerson, "code": noPerson, "credit_omr": noPerson, "description": pseudonym, "active": noPerson, "max_redemptions": noPerson,
		"times_redeemed": noPerson, "created_at": noPerson, "deleted_at": noPerson, "revoked_by": pseudonym, "plan_tier": noPerson},
	"credit_ledger": {"currency": noPerson, "id": noPerson, "customer_id": noPerson, "amount_omr": noPerson, "reason": pseudonym, "order_id": noPerson,
		"created_at": noPerson, "status": noPerson, "amount_micro_omr": noPerson, "external_ref": noPerson, "metadata": pseudonym},
	"promo_redemptions": {"customer_id": noPerson, "code": noPerson, "created_at": noPerson},
	// The former card checkout: only an older database has these (erasureOlderTables).
	"subscriptions": {"id": noPerson, "customer_id": noPerson, "tenant_id": noPerson, "stripe_subscription_id": erased, "plan_id": noPerson,
		"status": noPerson, "current_period_start": noPerson, "current_period_end": noPerson, "created_at": noPerson, "updated_at": noPerson},
	"invoices": {"id": noPerson, "customer_id": noPerson, "tenant_id": noPerson, "stripe_invoice_id": erased, "amount_omr": noPerson,
		"amount_baisa": noPerson, "currency": noPerson, "status": noPerson, "period_start": noPerson, "period_end": noPerson,
		"pdf_url": erased, "created_at": noPerson},
	"stripe_webhook_events": {"event_id": noPerson, "event_type": noPerson, "processed_at": noPerson, "status": noPerson},
	"event_outbox": {"id": noPerson, "subject": noPerson, "ce_subject": pseudonym, "payload": pseudonym, "created_at": noPerson,
		"published_at": noPerson, "attempts": noPerson, "last_error": pseudonym},
	"checkout_keys": {"customer_id": erased, "tenant_id": erased, "key": erased, "fingerprint": erased, "order_id": erased,
		"answer": erased, "created_at": erased, "expires_at": erased},
	"deleted_organizations": {"tenant_id": noPerson, "deleted_at": noPerson},
	"customer_erasures": {"id": noPerson, "user_id": keptUser, "address_digest": keptUser, "phone_digests": keptUser, "name_digests": keptUser, "keep_months": noPerson,
		"requested_by": pseudonym, "requested_at": noPerson, "completed_at": noPerson, "billing_answer": noPerson},
	"erased_addresses":          {"erasure_id": noPerson, "address_digest": keptUser},
	"customer_erasure_results":  {"erasure_id": noPerson, "service": noPerson, "removed": noPerson, "kept": noPerson, "answered_at": noPerson},
	"customer_erasure_ended":    {"erasure_id": noPerson, "what": noPerson, "deleted_on": noPerson, "count": noPerson},
	"customer_erasure_accounts": {"erasure_id": noPerson, "user_id": keptUser},
	// Who paid the order back and his words: text a person typed. The rest is of
	// the order and stays with it.
	"order_pay_backs": {"order_id": noPerson, "requested_by": pseudonym, "reason": pseudonym, "requested_at": noPerson, "attempts": noPerson,
		"paid_at": noPerson, "amount_micro_omr": noPerson, "voucher_code": noPerson, "voucher_micro_omr": noPerson},
}

func TestEraseCustomer_EveryColumnOfTheDatabaseIsJudged(t *testing.T) {
	_, db, cleanup := freshSchema(t)
	defer cleanup()
	for _, table := range erasureOlderTables {
		mustExec(t, db, table)
	}
	rows, err := db.Query(`SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	left := map[string]bool{}
	for table, columns := range erasureColumns {
		for column := range columns {
			left[table+"."+column] = true
		}
	}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		if erasureColumns[table][column] == "" {
			t.Errorf("%s.%s is new: can it hold data of a person? Say it in erasureColumns; if it can, erase it in erasure_own_rows.go", table, column)
		}
		delete(left, table+"."+column)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(left) > 0 {
		t.Errorf("erasureColumns names columns that do not exist: %v", left)
	}

	mentioned := map[string]bool{}
	for _, m := range erasureMentions {
		mentioned[m.table+"."+m.column] = true
	}
	for table, columns := range erasureColumns {
		for column, verdict := range columns {
			if (verdict == pseudonym) != mentioned[table+"."+column] {
				t.Errorf("%s.%s: the verdict %q and erasureMentions do not agree", table, column, verdict)
			}
		}
	}
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// contents returns every table's rows as text.
func contents(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	var tables []string
	rows, err := db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, name := range tables {
		var text string
		if err := db.QueryRow(`SELECT COALESCE(string_agg(x::text, E'\n' ORDER BY x::text), '') FROM ` + name + ` x`).Scan(&text); err != nil {
			t.Fatal(err)
		}
		out[name] = text
	}
	return out
}

func answersSent(t *testing.T, db *sql.DB) (out []string) {
	t.Helper()
	rows, err := db.Query(`SELECT payload::text FROM event_outbox WHERE subject = $1 ORDER BY id`, ErasureAnsweredSubject)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// seedPerson gives c1 a row in every table that can hold a person's data,
// also those of an older database, writes the address into every column that
// can mention it, and requests the erasure. c2 is a neighbour.
func seedPerson(t *testing.T, s *Store, db *sql.DB) *ErasureReport {
	t.Helper()
	ctx := context.Background()
	c1, c2 := mkCustomer(t, s, "c1"), mkCustomer(t, s, "c2")
	for _, table := range erasureOlderTables {
		mustExec(t, db, table)
	}
	mustExec(t, db, `UPDATE customers SET stripe_customer_id = 'cus_' || user_id`)
	mustExec(t, db, `INSERT INTO promo_codes (code, credit_omr, description, revoked_by) VALUES
		('A', 5, 'for C1@Example.com, thanks', 'c1@example.com'), ('B', 5, 'for xc1@example.com', 'user-c1'),
		('C', 5, 'for c1@example.com.example', 'user-c2')`)
	for _, c := range []*Customer{c1, c2} {
		var order string
		if err := db.QueryRow(`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, amount_baisa, status, stripe_session_id, created_at)
			VALUES ($1, 'org-' || $2, 'm', 7, 7000, 'completed', 'cs_' || $2, '2026-01-31T10:00:00Z') RETURNING id`, c.ID, c.UserID).Scan(&order); err != nil {
			t.Fatal(err)
		}
		// Both pay-backs are c1's, once as the address and once as the user id.
		mustExec(t, db, `INSERT INTO order_pay_backs (order_id, requested_by, reason, paid_at) VALUES ($1, 'user-c1', 'as asked', now())`, order)
		mustExec(t, db, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at)
			VALUES ($1, 'org-' || $2, 'm', 7, 'pending', '2026-03-01T10:00:00Z')`, c.ID, c.UserID)
		mustExec(t, db, `INSERT INTO checkout_keys (customer_id, tenant_id, key, fingerprint, order_id, answer, expires_at)
			VALUES ($1, 'org-1', 'k1', 'f', $2, '{}', now() + interval '1 day'), ($1, 'org-1', 'k2', 'f', NULL, '', now() + interval '1 day')`, c.ID, order)
		mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason, metadata, created_at) VALUES
			($1, 10, 'grant', '{"n": 1}', '2026-02-10T10:00:00Z'), ($1, -7, 'order', NULL, '2026-02-01T10:00:00Z')`, c.ID)
		mustExec(t, db, `INSERT INTO promo_redemptions (customer_id, code, created_at) VALUES ($1, 'A', '2026-02-10T10:00:00Z')`, c.ID)
		mustExec(t, db, `INSERT INTO subscriptions (customer_id, tenant_id, plan_id, stripe_subscription_id, updated_at)
			VALUES ($1, 'org-1', 'm', 'sub_' || $2, '2025-06-30T10:00:00Z')`, c.ID, c.UserID)
		mustExec(t, db, `INSERT INTO invoices (customer_id, tenant_id, amount_omr, stripe_invoice_id, pdf_url, created_at)
			VALUES ($1, 'org-1', 7, 'in_' || $2, 'https://pay.example.com/i/' || $2 || '/pdf', '2025-06-30T10:00:00Z')`, c.ID, c.UserID)
	}
	// Earlier erasures of others, requested by c1 (as the address and as the user id) and by c2.
	mustExec(t, db, `INSERT INTO customer_erasures (id, user_id, address_digest, keep_months, requested_by) VALUES
		('e1', 'gone-1', 'd', 84, 'c1@example.com'), ('e2', 'gone-2', 'd', 84, 'user-c1'), ('e3', 'gone-3', 'd', 84, 'c2@example.com')`)
	mustExec(t, db, `INSERT INTO event_outbox (id, subject, payload) VALUES ('older', 'catalyst.test.v1', '{}')`)
	for _, m := range erasureMentions {
		value := "'by c1@example.com'"
		if m.json {
			value = `'{"who": "c1@example.com", "line": "a\nc1@example.com", "n": 3}'::jsonb`
		}
		where := ""
		switch m.table {
		case "promo_codes", "customer_erasures":
			continue // its rows hold the address already
		case "credit_ledger":
			where = fmt.Sprintf(" WHERE customer_id = '%s' AND amount_omr > 0", c1.ID)
		}
		if m.table == "order_pay_backs" {
			where = fmt.Sprintf(" WHERE order_id IN (SELECT id FROM orders WHERE customer_id = '%s')", c1.ID)
		}
		mustExec(t, db, `UPDATE `+m.table+` SET `+m.column+` = `+value+where)
	}
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 84); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func TestEraseCustomer_LeavesNoAddressAndSaysWhatItKept(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	rep := seedPerson(t, s, db)
	balance := func(id string) int64 {
		t.Helper()
		c, err := s.GetCustomerByUserID(ctx, id)
		if err != nil || c == nil {
			t.Fatalf("customer %s: %v, %v", id, c, err)
		}
		micro, err := s.GetCreditBalanceMicroOMR(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return micro
	}
	// One of the two Organizations runs on; c1's is reported deleted.
	if err := s.MarkOrganizationDeleted(ctx, "org-user-c1"); err != nil {
		t.Fatal(err)
	}
	before := balance("user-c1")
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}

	for table, text := range contents(t, db) {
		low := strings.NewReplacer("xc1@example.com", "", "c1@example.com.example", "").Replace(strings.ToLower(text))
		for _, gone := range []string{"c1@example.com", "cus_user-c1", "cs_user-c1", "sub_user-c1", "in_user-c1", "/i/user-c1/pdf"} {
			if strings.Contains(low, gone) {
				t.Errorf("%s still holds %s:\n%s", table, gone, text)
			}
		}
		if strings.Contains(low, "user-c1") && !slices.Contains([]string{"customers", "customer_erasures", "customer_erasure_accounts", "event_outbox", "orders", "deleted_organizations"}, table) {
			t.Errorf("%s holds the user id, which the report does not say:\n%s", table, text)
		}
		for _, stays := range map[string][]string{
			"customers":         {"c2@example.com", "cus_user-c2", "user-c1"},
			"orders":            {"cs_user-c2"},
			"subscriptions":     {"sub_user-c2"},
			"invoices":          {"in_user-c2", "/i/user-c2/pdf"},
			"customer_erasures": {"c2@example.com"},
			"promo_codes":       {"for xc1@example.com", "for c1@example.com.example", "user-c2", "for erased:" + rep.ID + ", thanks"},
			"credit_ledger":     {`""n"": 3`, "erased:" + rep.ID},
		}[table] {
			if !strings.Contains(text, stays) {
				t.Errorf("%s lost %q:\n%s", table, stays, text)
			}
		}
	}
	var requested string
	if err := db.QueryRow(`SELECT string_agg(requested_by, ',' ORDER BY id) FROM customer_erasures WHERE id IN ('e1', 'e2')`).Scan(&requested); err != nil ||
		requested != "erased:"+rep.ID+",erased:"+rep.ID {
		t.Errorf("earlier erasures were requested by %q (%v), want the pseudonym", requested, err)
	}
	if after := balance("user-c1"); after != before || after != 3*MicroPerOMR {
		t.Errorf("credit = %d, before %d; an erasure moves no money", after, before)
	}
	var keys int
	if err := db.QueryRow(`SELECT count(*) FROM checkout_keys k JOIN customers c ON c.id = k.customer_id WHERE c.user_id = 'user-c2'`).Scan(&keys); err != nil || keys != 2 {
		t.Errorf("the neighbour has %d keys (%v), want 2", keys, err)
	}

	sent := answersSent(t, db)
	if len(sent) != 1 {
		t.Fatalf("%d answers in the outbox, want 1", len(sent))
	}
	var a ErasureAnswer
	if err := json.Unmarshal([]byte(sent[0]), &a); err != nil {
		t.Fatal(err)
	}
	got := []string{a.ErasureID, a.Service}
	for _, r := range a.Removed {
		got = append(got, fmt.Sprintf("- %s: %d", r.What, r.Count))
	}
	for _, k := range a.Kept {
		until := "no end"
		if k.Until != nil {
			until = *k.Until
		}
		if k.Reason == "" {
			t.Errorf("%s is kept without a reason", k.What)
		}
		got = append(got, fmt.Sprintf("+ %s: %d, %s", k.What, k.Count, until))
	}
	want := []string{rep.ID, "billing",
		"- mail address: 1",
		"- stored keys of purchases: 2",
		"- identifiers and invoice links at the former card processor: 4",
		// two vouchers by who retired them, one by its text, the ledger's two
		// columns, two erasures and two pay-backs by who requested them, one
		// pay-back by its reason, and the outbox's three
		"- mentions in the history, now a pseudonym: 13",
		"+ paid orders: 1, 2033-01-31",
		"+ entries of the credit account: 2, 2033-02-10",
		"+ redeemed vouchers: 1, 2033-02-10",
		"+ invoices of the former card checkout: 1, 2032-06-30",
		"+ subscriptions of the former card checkout: 1, 2032-06-30",
		"+ orders without a payment: 1, 2033-03-01",
		"+ user id on the customer's row, with the digest of the erased address: 1, no end",
	}
	if !slices.Equal(got, want) {
		t.Errorf("answer:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestEraseCustomer_CutInTheMiddleOrRepeatedEndsTheSame(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	rep := seedPerson(t, s, db)
	before := contents(t, db)

	// The last write of the transaction fails, after every row was changed.
	mustExec(t, db, `ALTER TABLE event_outbox ADD CONSTRAINT cut CHECK (subject <> '`+ErasureAnsweredSubject+`')`)
	if err := s.EraseCustomer(ctx, rep.ID); err == nil {
		t.Fatal("an erasure whose answer was not written reports success")
	}
	if !maps.Equal(contents(t, db), before) {
		t.Fatal("an erasure cut in the middle left some rows erased")
	}
	mustExec(t, db, `ALTER TABLE event_outbox DROP CONSTRAINT cut`)

	// The commit itself fails, after the event was written: no answer may leave.
	mustExec(t, db, `CREATE FUNCTION cut() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'cut'; END $$`)
	mustExec(t, db, `CREATE CONSTRAINT TRIGGER cut AFTER UPDATE ON customer_erasures DEFERRABLE INITIALLY DEFERRED
		FOR EACH ROW EXECUTE FUNCTION cut()`)
	if err := s.EraseCustomer(ctx, rep.ID); err == nil {
		t.Fatal("an erasure that was not committed reports success")
	}
	if !maps.Equal(contents(t, db), before) {
		t.Fatal("an erasure that was not committed left rows or an answer behind")
	}
	mustExec(t, db, `DROP TRIGGER cut ON customer_erasures`)

	// Two deliveries at once, and one more later: one erasure, one answer.
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- s.EraseCustomer(ctx, rep.ID) }()
	}
	if err := errors.Join(<-errs, <-errs); err != nil {
		t.Fatal(err)
	}
	done := contents(t, db)
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	again := contents(t, db)
	delete(done, "event_outbox")
	delete(again, "event_outbox")
	if !maps.Equal(done, again) {
		t.Fatal("a repeated erasure changed rows")
	}
	sent := answersSent(t, db)
	if len(sent) != 3 || sent[0] != sent[1] || sent[1] != sent[2] || !strings.Contains(sent[0], "mail address") {
		t.Fatalf("answers = %v; want the first one three times", sent)
	}
	if err := s.EraseCustomer(ctx, "none"); !errors.Is(err, ErrErasureUnknown) {
		t.Fatalf("unknown erasure: %v, want ErrErasureUnknown", err)
	}
}

// The person signed up twice: the request names one account, so the other one
// keeps its address and the answer says so.
func TestEraseCustomer_AnotherAccountWithTheAddressIsReported(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	mkCustomer(t, s, "c1")
	mustExec(t, db, `INSERT INTO customers (user_id, tenant_id, email) VALUES ('second', 'org-2', 'C1@example.com')`)
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	var email string
	if err := db.QueryRow(`SELECT email FROM customers WHERE user_id = 'second'`).Scan(&email); err != nil || email != "C1@example.com" {
		t.Fatalf("the other account's address = %q, %v; the request did not name it", email, err)
	}
	if sent := answersSent(t, db); len(sent) != 1 || !strings.Contains(sent[0], "mail address of another account") {
		t.Fatalf("answers = %v; want the other account named", sent)
	}
}

// An open checkout holds the customer's row: the erasure waits for it, so the
// key that the checkout writes goes too.
func TestEraseCustomer_WaitsForACheckoutUnderWay(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	c := mkCustomer(t, s, "c1")
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT 1 FROM customers WHERE id = $1 FOR UPDATE`, c.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.EraseCustomer(ctx, rep.ID) }()
	select {
	case err := <-done:
		t.Fatalf("the erasure did not wait for the checkout: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := tx.Exec(`INSERT INTO checkout_keys (customer_id, tenant_id, key, fingerprint, answer, expires_at)
		VALUES ($1, 'o', 'k', 'f', '', now())`, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if left := contents(t, db)["checkout_keys"]; left != "" {
		t.Fatalf("the key of the checkout under way stays: %s", left)
	}
}

// A console session's user id can be the mail address. It stays, and the
// report must not call it nameless.
func TestEraseCustomer_AUserIDThatIsAnAddressIsReported(t *testing.T) {
	const address = "p1@example.com"
	for user, want := range map[string]string{address: "it names the person", "user-p1": "names no person by itself"} {
		s, db, cleanup := freshSchema(t)
		defer cleanup()
		ctx := context.Background()
		if err := s.CreateCustomer(ctx, &Customer{UserID: user, TenantID: "o", Email: address}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
			t.Fatal(err)
		}
		rep, err := s.RequestErasure(ctx, user, user, ErasureDetails{})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.EraseCustomer(ctx, rep.ID); err != nil {
			t.Fatal(err)
		}
		if sent := answersSent(t, db); len(sent) != 1 || !strings.Contains(sent[0], want) {
			t.Errorf("user id %s: answers = %v; want %q", user, sent, want)
		}
		for table, text := range contents(t, db) {
			if strings.Contains(text, address) && (user != address || !slices.Contains([]string{"customers", "customer_erasures", "customer_erasure_accounts"}, table)) {
				t.Errorf("user id %s: %s still holds the address:\n%s", user, table, text)
			}
		}
		var by string
		if err := db.QueryRow(`SELECT requested_by FROM customer_erasures WHERE id = $1`, rep.ID).Scan(&by); err != nil || by != "erased:"+rep.ID {
			t.Errorf("user id %s: requested by %q (%v), want the pseudonym", user, by, err)
		}
	}
}

// An erasure moves no money, touches no neighbour, and billing goes on: a late
// debit finds its order and an open session does not bring the address back.
func TestEraseCustomer_MoneyStaysAndALateDebitFindsItsOrder(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	rep := seedPerson(t, s, db)
	mustExec(t, db, `INSERT INTO customers (user_id, tenant_id, email) VALUES ('twin', 'org-9', 'C1@example.com')`)
	money := func() (out string) {
		t.Helper()
		for _, query := range []string{
			`SELECT customer_id, sum(amount_omr), sum(amount_micro_omr), count(*) FROM credit_ledger GROUP BY 1`,
			`SELECT id, customer_id, tenant_id, amount_omr, amount_baisa, status, created_at FROM orders`,
			`SELECT id, customer_id, tenant_id, amount_omr, amount_baisa, currency, status, period_start, period_end, created_at FROM invoices`,
			`SELECT code, credit_omr, times_redeemed, active FROM promo_codes`,
			`SELECT * FROM promo_redemptions`,
			`SELECT * FROM customers WHERE user_id IN ('twin', 'user-c2')`,
		} {
			var part string
			if err := db.QueryRow(`SELECT string_agg(x::text, ';' ORDER BY x::text) FROM (` + query + `) x`).Scan(&part); err != nil {
				t.Fatal(err)
			}
			out += part + "\n"
		}
		return out
	}
	before := money()
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	if after := money(); after != before {
		t.Fatalf("the erasure changed money or a neighbour:\n%s\nbefore:\n%s", after, before)
	}
	o, err := s.PaidOrderOfTenant(ctx, "org-user-c1")
	if err != nil || o == nil {
		t.Fatalf("the paid order after the erasure: %+v, %v", o, err)
	}
	if _, left, dup, err := s.DebitWallet(ctx, o.ID, -MicroPerOMR, "usage:chargeback:2026-12", "st-1"); err != nil || dup || left != 2*MicroPerOMR {
		t.Fatalf("a debit after the erasure: left %d, duplicate %v, %v", left, dup, err)
	}
	if err := s.CreateCustomer(ctx, &Customer{UserID: "user-c1", TenantID: "x", Email: "c1@example.com"}); err != nil {
		t.Fatal(err)
	}
	if c, err := s.GetCustomerByUserID(ctx, "user-c1"); err != nil || c == nil || c.Email != "" {
		t.Fatalf("the open session brought the address back: %+v, %v", c, err)
	}
}

// What billing knows of a launch names no person and stays with its order, so an
// Organization that is deleted after the erasure is judged as before it: paid
// back when no launch was taken, and never when one was. An order that was paid
// back is the record of a purchase and is kept until the same day.
func TestEraseCustomer_WhatIsKnownOfALaunchStaysWithItsOrder(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	c := mkCustomer(t, s, "c1")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason) VALUES ($1, 100, 'grant')`, c.ID)
	paid := func(org string) (id string) {
		t.Helper()
		must(db.QueryRow(`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, amount_baisa, status, launch_state, created_at)
			VALUES ($1, $2, 'm', 7, 7000, 'completed', 'waits', '2026-01-31T10:00:00Z') RETURNING id`, c.ID, org).Scan(&id))
		mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id)
			VALUES ($1, 0, -7000000, 'order-payment', $2)`, c.ID, id)
		return id
	}
	taken, waiting, back := paid("org-taken"), paid("org-waiting"), paid("org-back")
	must(s.NoteLaunch(ctx, taken, LaunchStarts, true))
	must(s.NoteLaunch(ctx, waiting, LaunchWaits, false))
	if ok, err := s.CloseDeletedOrder(ctx, back, false); err != nil || !ok {
		t.Fatalf("before the erasure: paid back %v, %v", ok, err)
	}
	balance := func(when string, want int64) {
		t.Helper()
		if got, err := s.GetCreditBalanceMicroOMR(ctx, c.ID); err != nil || got != want*MicroPerOMR {
			t.Errorf("%s: credit %d (%v), want %d", when, got, err, want*MicroPerOMR)
		}
	}
	balance("before the erasure", 86)

	columns := []string{"launch_state", "launch_tried_at", "launch_started_at"}
	read := func(column string) (value string) {
		t.Helper()
		must(db.QueryRow(`SELECT string_agg(COALESCE(` + column + `::text, 'none'), ',' ORDER BY tenant_id) FROM orders`).Scan(&value))
		return value
	}
	before := map[string]string{}
	for _, column := range columns {
		if before[column] = read(column); before[column] == "none,none,none" || before[column] == ",," {
			t.Fatalf("%s is not filled", column)
		}
	}
	must(s.SetPurchaseRecordsKeepMonths(ctx, 84))
	rep, err := s.RequestErasure(ctx, "user-c1", "admin", ErasureDetails{})
	must(err)
	must(s.EraseCustomer(ctx, rep.ID))
	for _, column := range columns {
		t.Run(column, func(t *testing.T) {
			if after := read(column); after != before[column] {
				t.Errorf("after the erasure %q, before %q", after, before[column])
			}
		})
	}

	sent := answersSent(t, db)
	if len(sent) != 1 {
		t.Fatalf("%d answers in the outbox, want 1", len(sent))
	}
	var a ErasureAnswer
	must(json.Unmarshal([]byte(sent[0]), &a))
	orders := map[string]string{}
	for _, k := range a.Kept {
		if strings.Contains(k.What, "orders") && k.Until != nil {
			orders[k.What] = fmt.Sprintf("%d until %s", k.Count, *k.Until)
		} else if strings.Contains(k.What, "orders") {
			orders[k.What] = fmt.Sprintf("%d without an end", k.Count)
		}
	}
	// The one that was paid back counts with the others, and none has an end day:
	// nobody reported an Organization deleted.
	if want := map[string]string{"paid orders" + erasureRunsSuffix: "3 without an end"}; !maps.Equal(orders, want) {
		t.Errorf("the report says %v of the orders, want %v", orders, want)
	}

	if ok, err := s.CloseDeletedOrder(ctx, taken, false); err != nil || ok {
		t.Errorf("deleted after its launch was taken: paid back %v, %v", ok, err)
	}
	balance("deleted after its launch was taken", 86)
	if ok, err := s.CloseDeletedOrder(ctx, waiting, false); err != nil || !ok {
		t.Errorf("deleted before any launch: paid back %v, %v", ok, err)
	}
	balance("deleted before any launch", 93)
}
