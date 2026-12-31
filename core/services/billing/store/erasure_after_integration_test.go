package store

// An erasure finds the address in every form, and nothing writes it again
// (BSS-641). Against a real PostgreSQL, same gate as
// voucher_integration_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// erasureOlderTables are the tables of the former card checkout as it created
// them. Migrate makes them no more, and an older database still has them.
var erasureOlderTables = []string{
	`CREATE TABLE subscriptions (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(), customer_id UUID NOT NULL REFERENCES customers(id), tenant_id TEXT NOT NULL,
		stripe_subscription_id TEXT UNIQUE, plan_id TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'active',
		current_period_start TIMESTAMPTZ, current_period_end TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
	`CREATE TABLE invoices (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(), customer_id UUID NOT NULL REFERENCES customers(id), tenant_id TEXT NOT NULL,
		stripe_invoice_id TEXT UNIQUE, amount_omr INT NOT NULL, amount_baisa BIGINT NOT NULL DEFAULT 0,
		currency TEXT NOT NULL DEFAULT 'omr', status TEXT NOT NULL DEFAULT 'draft',
		period_start TIMESTAMPTZ, period_end TIMESTAMPTZ, pdf_url TEXT, created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
	`CREATE TABLE stripe_webhook_events (
		event_id TEXT PRIMARY KEY, event_type TEXT NOT NULL DEFAULT '',
		processed_at TIMESTAMPTZ NOT NULL DEFAULT now(), status TEXT NOT NULL DEFAULT 'processed')`,
}

// Migrate is not the only place that can add a column when billing starts: any
// statement in billing's code that makes a table or a column is judged too.
func TestEraseCustomer_EveryColumnThatTheCodeAddsIsJudged(t *testing.T) {
	table := regexp.MustCompile(`(?i)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?"?(\w+)`)
	alter := regexp.MustCompile("(?is)ALTER\\s+TABLE\\s+(?:IF\\s+EXISTS\\s+)?(?:ONLY\\s+)?\"?(\\w+)[^`]*")
	column := regexp.MustCompile(`(?i)ADD\s+(?:COLUMN\s+)(?:IF\s+NOT\s+EXISTS\s+)?"?(\w+)`)
	seen := 0
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path) //nolint:gosec // G304: a source file of this module
		if err != nil {
			return err
		}
		for _, m := range table.FindAllStringSubmatch(string(src), -1) {
			if seen++; erasureColumns[m[1]] == nil {
				t.Errorf("%s makes the table %s, which erasureColumns does not judge", path, m[1])
			}
		}
		for _, m := range alter.FindAllStringSubmatch(string(src), -1) {
			for _, c := range column.FindAllStringSubmatch(m[0], -1) {
				if seen++; erasureColumns[m[1]][c[1]] == "" {
					t.Errorf("%s adds the column %s.%s, which erasureColumns does not judge", path, m[1], c[1])
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 20 {
		t.Fatalf("only %d tables and columns read from the code", seen)
	}
}

// erase makes a customer with this user id and address, and requests the
// erasure. run erases.
func erase(t *testing.T, s *Store, user, address string) (id string, run func()) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateCustomer(ctx, &Customer{UserID: user, TenantID: "org-1", Email: address}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPurchaseRecordsKeepMonths(ctx, 12); err != nil {
		t.Fatal(err)
	}
	rep, err := s.RequestErasure(ctx, user, "admin", ErasureDetails{})
	if err != nil {
		t.Fatal(err)
	}
	return rep.ID, func() {
		t.Helper()
		if err := s.EraseCustomer(ctx, rep.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// Every form is judged twice: in a row that stood there at the erasure, and
// in one that is written afterwards. # is the pseudonym.
func TestEraseCustomer_FindsTheAddressInEveryFormBeforeAndAfter(t *testing.T) {
	const person = "p1@example.com"
	for name, c := range map[string]struct {
		address string
		texts   map[string]string
		// documents are compared as the JSON the database gives back.
		documents map[string]string
	}{
		"plain": {person, map[string]string{
			// upper and lower case, spaces, a plus part
			"P1@EXAMPLE.COM":                      "#",
			"for P1@Example.Com, thanks":          "for #, thanks",
			"  p1@example.com  ":                  "  #  ",
			"\tp1@example.com\n":                  "\t#\n",
			"p1+news@example.com, p1@example.com": "#, #",
			"P1+a.b-c_d@Example.com":              "#",
			// beside an apostrophe, a full stop, a dash
			"by 'p1@example.com'":                      "by '#'",
			"p1@example.com's voucher":                 "#'s voucher",
			"Sent to p1@example.com.":                  "Sent to #.",
			"Sent to p1@example.com.Thanks":            "Sent to #.Thanks",
			"see p1@example.com.2026":                  "see #.2026",
			"p1@example.com.A":                         "#.A",
			"and so on...p1@example.com...":            "and so on...#...",
			".p1@example.com, -p1@example.com-":        ".#, -#-",
			"p1@example.com-thanks":                    "#-thanks",
			"_p1@example.com_":                         "_#_",
			"<p1@example.com>;(p1@example.com)":        "<#>;(#)",
			"mailto:p1@example.com?subject=x":          "mailto:#?subject=x",
			"/i?to=p1%40example.com&n=1":               "/i?to=#&n=1",
			"/i?to=P1%2Bnews%40example.com":            "/i?to=#",
			"%3Cp1%40example.com%3E":                   "%3C#%3E",
			`{"to":"\u003cp1@example.com\u003e"}`:      `{"to":"\u003c#\u003e"}`,
			`{"a":"x\np1@example.com"}`:                `{"a":"x\n#"}`,
			"p1@example.com/p1@example.com":            "#/#",
			"a@b@p1@example.com":                       "a@b@#",
			"p1@example.com" + strings.Repeat("x ", 9): "p1@example.com" + strings.Repeat("x ", 9),
			// another person's address
			"o'p1@example.com":            "o'p1@example.com",
			"xp1@example.com":             "xp1@example.com",
			"a.p1@example.com":            "a.p1@example.com",
			"news+p1@example.com":         "news+p1@example.com",
			"a-p1@example.com":            "a-p1@example.com",
			"p1@example.com.om":           "p1@example.com.om",
			"P1@EXAMPLE.COM.OM":           "P1@EXAMPLE.COM.OM",
			"p1@example.com-shop.example": "p1@example.com-shop.example",
			"p1@example.org":              "p1@example.org",
			"p1.x@example.com":            "p1.x@example.com",
		}, map[string]string{
			`{"who": "P1@Example.com", "n": 3}`:                       `{"n": 3, "who": "#"}`,
			`{"a": ["x\np1@example.com", {"b": "'p1@example.com'"}]}`: `{"a": ["x\n#", {"b": "'#'"}]}`,
			`{"a": "\u0001p1@example.com"}`:                           `{"a": "\u0001#"}`,
			`{"a": "\\p1@example.com"}`:                               `{"a": "\\#"}`,
			`{"p1@example.com": null}`:                                `{"#": null}`,
			`{"a": "o'p1@example.com"}`:                               `{"a": "o'p1@example.com"}`,
			`"p1@example.com"`:                                        `"#"`,
		}},
		"spaces and capitals": {" P1@Example.COM ", map[string]string{
			"p1@example.com": "#", " P1@Example.COM ": " # ",
		}, nil},
		"plus part": {"p1+shop@example.com", map[string]string{
			"P1+Shop@example.com": "#", "/i?to=p1%2bshop%40example.com": "/i?to=#",
			"p1@example.com": "p1@example.com", "p1+other@example.com": "p1+other@example.com",
		}, nil},
		"apostrophe": {"o'neil@example.com", map[string]string{
			"O'Neil@example.com": "#", "'o'neil@example.com'": "'#'", "neil@example.com": "neil@example.com",
		}, nil},
		// After an escape its letter is not the address's: \nc1@ is a new line
		// and another person.
		"first letter of an escape": {"nc1@example.com", map[string]string{"nc1@example.com": "#", `DOMAIN\nc1@example.com`: `DOMAIN\#`},
			map[string]string{
				`{"a": "x\nc1@example.com"}`:  `{"a": "x\nc1@example.com"}`,
				`{"a": "x\\nc1@example.com"}`: `{"a": "x\\#"}`,
			}},
		"signs of a pattern": {"a.*b$@example.com", map[string]string{"a.*b$@example.com": "#", "axxb@example.com": "axxb@example.com"}, nil},
		"other letters":      {"josé@example.com", map[string]string{"'josé@example.com'": "'#'", "jose@example.com": "jose@example.com"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s, db, cleanup := freshSchema(t)
			defer cleanup()
			id, run := erase(t, s, "user-1", c.address)
			write := func() {
				for text := range c.texts {
					mustExec(t, db, `INSERT INTO promo_codes (code, credit_omr, description) VALUES (gen_random_uuid()::text, 1, $1)`, text)
				}
				for doc := range c.documents {
					mustExec(t, db, `INSERT INTO event_outbox (id, subject, payload) VALUES (gen_random_uuid()::text, 'test', $1)`, doc)
				}
			}
			check := func(when, query string, wants map[string]string) {
				t.Helper()
				for from, want := range wants {
					want = strings.ReplaceAll(want, "#", "erased:"+id)
					var n int
					if err := db.QueryRow(query, want).Scan(&n); err != nil || n != 1 {
						t.Errorf("%s: %q became something else than %q (%d rows, %v)", when, from, want, n, err)
					}
				}
			}
			for _, when := range []string{"at the erasure", "written afterwards"} {
				if when == "at the erasure" {
					write()
					run()
				} else {
					mustExec(t, db, `DELETE FROM promo_codes`)
					mustExec(t, db, `DELETE FROM event_outbox WHERE subject = 'test'`)
					write()
				}
				wantTexts, wantDocs := map[string]string{}, map[string]string{}
				for from, want := range c.texts {
					wantTexts[from] = want
				}
				maps.Copy(wantDocs, c.documents)
				check(when, `SELECT least(count(*), 1) FROM promo_codes WHERE description = $1`, wantTexts)
				check(when, `SELECT least(count(*), 1) FROM event_outbox WHERE subject = 'test' AND payload::text = $1`, wantDocs)
			}
		})
	}
}

// Whatever comes after the erasure, in each column that can name a person and
// by the statement of any release: the address and the user id stay out.
func TestEraseCustomer_NothingWritesTheAddressAgain(t *testing.T) {
	const address = "late@example.com"
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	id, run := erase(t, s, "user-late", address)
	cust, err := s.GetCustomerByUserID(ctx, "user-late")
	if err != nil {
		t.Fatal(err)
	}
	order := &Order{CustomerID: cust.ID, TenantID: "org-1", PlanID: "m", AmountBaisa: 1000, Status: "completed", PriceSource: "catalog"}
	mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason) VALUES ($1, 9, 0, 'grant')`, cust.ID)
	if _, err := s.CreditOnlyCheckout(ctx, order, nil); err != nil {
		t.Fatal(err)
	}
	run()
	alias := "erased:" + id

	// billing's own ways
	mkPromo(t, s, "BYMAIL", 5, 0)
	mkPromo(t, s, "BYID", 5, 0)
	if err := s.UpsertPromoCode(ctx, &PromoCode{Code: "TEXT", CreditOMR: 5, Description: "for " + strings.ToUpper(address) + ".", Active: true}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.DeletePromoCode(ctx, "BYMAIL", address), s.DeletePromoCode(ctx, "BYID", "user-late")); err != nil {
		t.Fatal(err)
	}
	for range 2 { // a debit that is delivered twice is one debit
		if _, _, _, err := s.DebitWallet(ctx, order.ID, -MicroPerOMR, "usage of "+address, "st-1"); err != nil {
			t.Fatalf("a late debit of a paid order: %v", err)
		}
	}
	mustExec(t, db, `INSERT INTO event_outbox (id, subject, payload) VALUES ('ev', 'test', '{}')`)
	if err := s.RecordOutboxFailure(ctx, "ev", "550 <"+address+"> refused"); err != nil {
		t.Fatal(err)
	}
	mkCustomer(t, s, "c2")
	if _, err := s.RequestErasure(ctx, "user-c2", address, ErasureDetails{}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateCustomer(ctx, &Customer{UserID: "user-late", TenantID: "x", Email: address}); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		`SELECT revoked_by FROM promo_codes WHERE code = 'BYMAIL'`:                   alias,
		`SELECT revoked_by FROM promo_codes WHERE code = 'BYID'`:                     alias,
		`SELECT description FROM promo_codes WHERE code = 'TEXT'`:                    "for " + alias + ".",
		`SELECT string_agg(reason, ';') FROM credit_ledger WHERE reason ~ 'usage'`:   "usage of " + alias,
		`SELECT last_error FROM event_outbox WHERE id = 'ev'`:                        "550 <" + alias + "> refused",
		`SELECT requested_by FROM customer_erasures WHERE user_id = 'user-c2'`:       alias,
		`SELECT count(*)::text FROM customers WHERE email = '' AND user_id ~ 'late'`: "1",
	} {
		var got string
		if err := db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q (%v), want %q", query, got, err, want)
		}
	}

	// every column that may name a person, by a statement of its own. The
	// request that waits in the outbox keeps its payload: the services need it.
	mustExec(t, db, `INSERT INTO promo_codes (code, credit_omr) VALUES ('RAW', 1)`)
	mustExec(t, db, `INSERT INTO order_pay_backs (order_id, requested_by, reason) VALUES ($1, 'user-late', 'his setup failed')`, order.ID)
	for _, m := range erasureMentions {
		value, where := "'x "+address+"'", ""
		if m.json {
			value = `'{"x": "` + address + `"}'`
		}
		if m.table == "event_outbox" {
			where = ` WHERE subject <> '` + ErasureRequestedSubject + `'`
		}
		mustExec(t, db, `UPDATE `+m.table+` SET `+m.column+` = `+value+where)
		var clean int
		if err := db.QueryRow(`SELECT count(*) FROM ` + m.table + ` WHERE ` + m.column + `::text LIKE '%` + alias + `%'`).Scan(&clean); err != nil || clean == 0 {
			t.Errorf("%s.%s: %d rows with the pseudonym (%v)", m.table, m.column, clean, err)
		}
	}
	for table, text := range contents(t, db) {
		if strings.Contains(strings.ToLower(text), address) {
			t.Errorf("%s holds the address again:\n%s", table, text)
		}
	}
}

// A checkout that comes late, a question about its key and the statements of
// an older replica leave no row behind; the neighbour buys as before.
func TestEraseCustomer_ALateCheckoutWritesNothing(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	_, run := erase(t, s, "user-1", "p1@example.com")
	mkPromo(t, s, "TWENTY", 20, 0)
	cust, err := s.GetCustomerByUserID(ctx, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	key := func(k string) *CheckoutKey {
		return &CheckoutKey{Key: k, Fingerprint: "f", Answer: func(string, int64) ([]byte, error) { return []byte(`{}`), nil }}
	}
	order := func(c *Customer) *Order {
		return &Order{CustomerID: c.ID, TenantID: "org-of-" + c.UserID, PlanID: "m", AmountBaisa: 1000, Status: "completed", PriceSource: "catalog", PromoCode: "TWENTY"}
	}
	run()
	before := contents(t, db)
	if _, err := s.CreditOnlyCheckout(ctx, order(cust), key("k1")); !IsCustomerErased(err) {
		t.Errorf("a late checkout: %v, want the refusal", err)
	}
	if err := s.CloseCheckout(ctx, cust.ID, "org-1", key("k2")); !IsCustomerErased(err) {
		t.Errorf("a late question: %v, want the refusal", err)
	}
	if _, err := db.Exec(`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr) VALUES ($1, 'o', 'm', 1)`, cust.ID); !IsCustomerErased(err) {
		t.Errorf("an order of an older replica: %v, want the refusal", err)
	}
	if !maps.Equal(before, contents(t, db)) {
		t.Error("a refused checkout left rows behind")
	}
	if IsCustomerErased(nil) || IsCustomerErased(sql.ErrNoRows) {
		t.Error("another error counts as the refusal")
	}
	if _, err := s.CreditOnlyCheckout(ctx, order(mkCustomer(t, s, "c2")), key("k1")); err != nil {
		t.Errorf("the neighbour's checkout: %v", err)
	}
}

// Who comes back signs up as a new account. Its address is in use then, and a
// record that names it is right.
func TestEraseCustomer_ANewAccountWithTheAddressIsNotErased(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	_, run := erase(t, s, "user-1", "p1@example.com")
	run()
	if err := s.CreateCustomer(ctx, &Customer{UserID: "user-new", TenantID: "o", Email: "P1@example.com"}); err != nil {
		t.Fatal(err)
	}
	mkPromo(t, s, "MINE", 5, 0)
	if err := s.DeletePromoCode(ctx, "MINE", "p1@example.com"); err != nil {
		t.Fatal(err)
	}
	var by, email string
	if err := db.QueryRow(`SELECT revoked_by, (SELECT email FROM customers WHERE user_id = 'user-new') FROM promo_codes`).Scan(&by, &email); err != nil ||
		by != "p1@example.com" || email != "P1@example.com" {
		t.Errorf("revoked by %q, address %q, %v; want the new account's", by, email, err)
	}
}

// The other services find the person by the user id of the request, also where
// it is an address and billing has erased already. It goes when the request has
// been sent.
func TestEraseCustomer_ARepeatedRequestKeepsItsUserIDUntilItIsSent(t *testing.T) {
	const address = "p1@example.com"
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	_, run := erase(t, s, address, address)
	run()
	mustExec(t, db, `UPDATE event_outbox SET published_at = now()`)
	if _, err := s.RequestErasure(ctx, address, "admin", ErasureDetails{}); err != nil {
		t.Fatal(err)
	}
	due, err := s.ListDueOutbox(ctx, 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("%d rows due, %v; want the repeated request", len(due), err)
	}
	var req ErasureRequested
	if err := json.Unmarshal(due[0].Payload, &req); err != nil || req.UserID != address {
		t.Errorf("the repeated request names %q (%v), want the user id", req.UserID, err)
	}
	if err := s.MarkOutboxPublished(ctx, due[0].ID); err != nil {
		t.Fatal(err)
	}
	if left := contents(t, db)["event_outbox"]; strings.Contains(left, address) {
		t.Errorf("the request holds the address after it was sent:\n%s", left)
	}
}

// A replica writes the address while the erasure runs. The erasure waits for
// it and finds the row; where that takes too long it gives way whole, and the
// next delivery of the request finds it.
func TestEraseCustomer_SeesAWriterThatWasUnderWay(t *testing.T) {
	const address = "p1@example.com"
	for name, hold := range map[string]time.Duration{"short": 100 * time.Millisecond, "long": 900 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			s, db, cleanup := freshSchema(t)
			defer cleanup()
			ctx := context.Background()
			id, run := erase(t, s, "user-1", address)
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.Exec(`INSERT INTO promo_codes (code, credit_omr, description) VALUES ('W', 1, $1)`, address); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- s.EraseCustomer(ctx, id) }()
			time.Sleep(hold)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; (err != nil) != (name == "long") {
				t.Errorf("the erasure beside a %s writer: %v", name, err)
			}
			if name == "long" {
				if email := contents(t, db)["customers"]; !strings.Contains(email, address) || len(answersSent(t, db)) != 0 {
					t.Errorf("an erasure that gave way left something done: %s", email)
				}
				run()
			}
			for table, text := range contents(t, db) {
				if strings.Contains(text, address) {
					t.Errorf("%s holds the address:\n%s", table, text)
				}
			}
		})
	}
}

// The same for a pay-back that is being written: its reason may name the person.
func TestEraseCustomer_SeesAPayBackThatWasUnderWay(t *testing.T) {
	const address = "p1@example.com"
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	id, _ := erase(t, s, "user-1", address)
	cust, err := s.GetCustomerByUserID(ctx, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	var order string
	if err := db.QueryRow(`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr) VALUES ($1, 'o', 'm', 1) RETURNING id`, cust.ID).Scan(&order); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO order_pay_backs (order_id, requested_by, reason) VALUES ($1, 'admin-1', $2)`, order, "asked by "+address); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.EraseCustomer(ctx, id) }()
	time.Sleep(100 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if text := contents(t, db)["order_pay_backs"]; text == "" || strings.Contains(text, address) {
		t.Errorf("the pay-backs after the erasure: %q, want a row without the address", text)
	}
}

const erasureChild = "BILLING_TEST_ERASE_IN_CHILD"

// TestErasureChild is no test: it is the program that the next test kills.
func TestErasureChild(t *testing.T) {
	schema, id, ok := strings.Cut(os.Getenv(erasureChild), "/")
	if !ok {
		t.Skip("runs only as the child of the next test")
	}
	db, err := sql.Open("postgres", integrationPGURL(t))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	mustExec(t, db, `SET search_path = `+schema)
	mustExec(t, db, `SET application_name = '`+schema+`'`)
	t.Fatalf("the erasure ended before the program was killed: %v", New(db).EraseCustomer(context.Background(), id))
}

// The program ends between the change of the rows and the answer: nothing is
// erased and no answer leaves; the next delivery does both.
func TestEraseCustomer_TheProgramEndsBetweenTheRowsAndTheAnswer(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	rep := seedPerson(t, s, db)
	before := contents(t, db)
	var schema string
	if err := db.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	// The answer's event waits for a lock of this test, every row before it is changed.
	mustExec(t, db, fmt.Sprintf(`CREATE FUNCTION stop_here() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		SET LOCAL lock_timeout = 0; PERFORM pg_advisory_xact_lock(hashtext('stop %s')); RETURN NEW; END $$`, schema))
	mustExec(t, db, `CREATE TRIGGER a_stop BEFORE INSERT ON event_outbox FOR EACH ROW WHEN (NEW.subject = '`+ErasureAnsweredSubject+`') EXECUTE FUNCTION stop_here()`)
	hold, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback() }()
	if _, err := hold.Exec(`SELECT pg_advisory_xact_lock(hashtext('stop ' || current_schema()))`); err != nil {
		t.Fatal(err)
	}

	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestErasureChild$") //nolint:gosec // G204: this test program itself
	child.Env = append(os.Environ(), erasureChild+"="+schema+"/"+rep.ID)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	sessions := func(where string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name = $1`+where, schema).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for sessions(` AND wait_event_type = 'Lock' AND query LIKE 'INSERT INTO event_outbox%'`) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("the program was not killed")
	}
	if err := hold.Commit(); err != nil {
		t.Fatal(err)
	}
	for sessions(``) > 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if !maps.Equal(before, contents(t, db)) {
		t.Fatal("the program that ended left rows erased or an answer behind")
	}
	if err := s.EraseCustomer(ctx, rep.ID); err != nil {
		t.Fatal(err)
	}
	if sent := answersSent(t, db); len(sent) != 1 || !strings.Contains(sent[0], "mail address") {
		t.Fatalf("answers = %v, want one that names the address", sent)
	}
}
