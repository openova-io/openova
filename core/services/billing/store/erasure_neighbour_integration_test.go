package store

// What an erasure remembers does not depend on the outbox, and it rewrites no
// other account (BSS-641). Against a real PostgreSQL, same gate as
// voucher_integration_test.go.

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// retiredBy retires a new voucher as person and returns who it says did it.
func retiredBy(t *testing.T, s *Store, db *sql.DB, code, person string) (by string) {
	t.Helper()
	mkPromo(t, s, code, 5, 0)
	if err := s.DeletePromoCode(context.Background(), code, person); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT revoked_by FROM promo_codes WHERE code = $1`, code).Scan(&by); err != nil {
		t.Fatal(err)
	}
	return by
}

// A sent event may be deleted: the requests of the erasures go too.
func TestEraseCustomer_IsRememberedWithoutTheOutbox(t *testing.T) {
	const address = "p1@example.com"
	for name, prepare := range map[string]func(t *testing.T, s *Store, db *sql.DB, id string){
		"erased by this release": func(t *testing.T, s *Store, _ *sql.DB, id string) {
			if err := s.EraseCustomer(context.Background(), id); err != nil {
				t.Fatal(err)
			}
		},
		// The release before had no table and no trigger; its erasure is over.
		"erased before this release": func(t *testing.T, s *Store, db *sql.DB, id string) {
			mustExec(t, db, `DROP TRIGGER customer_erasures_remember ON customer_erasures`)
			mustExec(t, db, `UPDATE customers SET email = ''`)
			mustExec(t, db, `UPDATE customer_erasures SET billing_answer = '{}', address_digest = '', completed_at = now()`)
			mustExec(t, db, `DROP TABLE erased_addresses`)
			for range 2 { // each start fills it again
				if err := s.Migrate(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM erased_addresses WHERE erasure_id = $1`, id).Scan(&n); err != nil || n != 1 {
				t.Fatalf("%d digests (%v), want 1", n, err)
			}
		},
		// A replica of the release before erases while this one already runs.
		"erased by an older replica": func(t *testing.T, _ *Store, db *sql.DB, _ string) {
			mustExec(t, db, `UPDATE customers SET email = ''`)
			mustExec(t, db, `UPDATE customer_erasures SET billing_answer = '{}'`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, db, cleanup := freshSchema(t)
			defer cleanup()
			id, _ := erase(t, s, "user-1", address)
			prepare(t, s, db, id)
			mustExec(t, db, `UPDATE event_outbox SET published_at = now() - interval '8 days'`)
			mustExec(t, db, `DELETE FROM event_outbox WHERE published_at < now() - interval '7 days'`)
			var left int
			if err := db.QueryRow(`SELECT count(*) FROM event_outbox`).Scan(&left); err != nil || left != 0 {
				t.Fatalf("%d rows left in the outbox (%v)", left, err)
			}
			if by := retiredBy(t, s, db, "LATE", address); by != "erased:"+id {
				t.Errorf("a late voucher was retired by %q, want the pseudonym", by)
			}
			for table, text := range contents(t, db) {
				if strings.Contains(text, address) {
					t.Errorf("%s holds the address:\n%s", table, text)
				}
			}
		})
	}
}

// The customer changed the address after the request: the one that is erased is
// remembered.
func TestEraseCustomer_RemembersTheAddressItErased(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	id, run := erase(t, s, "user-1", "p1@example.com")
	mustExec(t, db, `UPDATE customers SET email = 'new@example.com'`)
	run()
	if by := retiredBy(t, s, db, "LATE", "new@example.com"); by != "erased:"+id {
		t.Errorf("a late voucher was retired by %q, want the pseudonym", by)
	}
}

// Another account keeps its address in every record, at the erasure and when
// it is written afterwards, however much of it is the erased address.
func TestEraseCustomer_NeverRewritesAnotherAccount(t *testing.T) {
	for name, c := range map[string]struct {
		erased, living, text string
		// want is the text afterwards, # the pseudonym; "" is the text itself.
		want string
	}{
		"plus part":           {"ann@example.com", "ann+shop@example.com", "ann+shop@example.com", ""},
		"longer domain":       {"ann@example.com", "Ann@example.com.Au", "Ann@example.com.Au", ""},
		"other letters":       {"ann@example.com", "joséann@example.com", "joséann@example.com", ""},
		"no account, letters": {"ann@example.com", "else@example.com", "joséann@example.com, ann@example.comé", ""},
		"the erased one has the plus part": {"ann+shop@example.com", "ann@example.com",
			"ann@example.com, ann+shop@example.com, ann+other@example.com", "ann@example.com, #, ann+other@example.com"},
		"the same address": {"ann@example.com", "ANN@example.com", "ann@example.com", ""},
		"in a sentence": {"ann@example.com", "ann+shop@example.com",
			"to 'Ann+Shop@example.com'. ann@example.com, ann+x@example.com", "to 'Ann+Shop@example.com'. #, #"},
		"percent-encoded": {"ann@example.com", "ann+shop@example.com",
			"?to=ann%2Bshop%40example.com&cc=ann%40example.com", "?to=ann%2Bshop%40example.com&cc=#"},
		"escaped letters": {"ann@example.com", "joséann@example.com",
			`jos%C3%A9ann%40example.com jos\u00e9ann@example.com`, ""},
		"dash":              {"ann@example.com", "ann@example.com-shop.example", "ann@example.com-shop.example", ""},
		"a longer word":     {"ann@example.com", "ann@example.com.A", "ann@example.com.Austria", "#.Austria"},
		"signs beside it":   {"ann@example.com", "else@example.com", "“ann@example.com”، ann@example.com، «ann@example.com»", "“#”، #، «#»"},
		"an escape in JSON": {"ann@example.com", "nann@example.com", `{"a": "x\nann@example.com, nann@example.com"}`, `{"a": "x\n#, nann@example.com"}`},
	} {
		t.Run(name, func(t *testing.T) {
			s, db, cleanup := freshSchema(t)
			defer cleanup()
			id, run := erase(t, s, "user-1", c.erased)
			if err := s.CreateCustomer(context.Background(), &Customer{UserID: "user-2", TenantID: "o", Email: c.living}); err != nil {
				t.Fatal(err)
			}
			column, insert := "revoked_by", `INSERT INTO promo_codes (code, credit_omr, revoked_by) VALUES ($1, 1, $2)`
			table, key := "promo_codes", "code"
			if strings.HasPrefix(c.text, "{") {
				table, column, key, insert = "event_outbox", "payload", "id", `INSERT INTO event_outbox (id, subject, payload) VALUES ($1, 'test', $2)`
			}
			want := c.text
			if c.want != "" {
				want = strings.ReplaceAll(c.want, "#", "erased:"+id)
			}
			mustExec(t, db, insert, "BEFORE", c.text)
			run()
			mustExec(t, db, insert, "AFTER", c.text)
			for _, when := range []string{"BEFORE", "AFTER"} {
				var got string
				if err := db.QueryRow(`SELECT `+column+`::text FROM `+table+` WHERE `+key+` = $1`, when).Scan(&got); err != nil || got != want {
					t.Errorf("written %s the erasure: %q (%v), want %q", when, got, err, want)
				}
			}
			var email string
			if err := db.QueryRow(`SELECT email FROM customers WHERE user_id = 'user-2'`).Scan(&email); err != nil || email != c.living {
				t.Errorf("the other account's address is %q (%v), want %q", email, err, c.living)
			}
		})
	}
}

// The erased person's user id is a mail address that another account has now.
func TestEraseCustomer_AUserIDThatIsAnotherAccountsAddressStays(t *testing.T) {
	const address = "ann@example.com"
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	_, run := erase(t, s, address, "old@example.com")
	if err := s.CreateCustomer(context.Background(), &Customer{UserID: "user-2", TenantID: "o", Email: address}); err != nil {
		t.Fatal(err)
	}
	retiredBy(t, s, db, "BEFORE", address)
	mustExec(t, db, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr) SELECT id, 'o', 'm', 1 FROM customers WHERE user_id = 'user-2'`)
	mustExec(t, db, `INSERT INTO order_pay_backs (order_id, requested_by, reason) SELECT id, $1, 'the setup failed' FROM orders`, address)
	run()
	var by string
	if err := db.QueryRow(`SELECT revoked_by FROM promo_codes WHERE code = 'BEFORE'`).Scan(&by); err != nil || by != address {
		t.Errorf("before the erasure retired by %q (%v), want the other account", by, err)
	}
	if err := db.QueryRow(`SELECT requested_by FROM order_pay_backs`).Scan(&by); err != nil || by != address {
		t.Errorf("before the erasure paid back by %q (%v), want the other account", by, err)
	}
	if by := retiredBy(t, s, db, "AFTER", address); by != address {
		t.Errorf("after the erasure retired by %q, want the other account", by)
	}
}

// Both a mailbox and its plus part were erased: each has its own pseudonym.
func TestEraseCustomer_ThePlusPartIsJudgedFirst(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ann, eraseAnn := erase(t, s, "user-1", "ann@example.com")
	shop, eraseShop := erase(t, s, "user-2", "ann+shop@example.com")
	eraseAnn()
	eraseShop()
	if by := retiredBy(t, s, db, "S", "ann+shop@example.com"); by != "erased:"+shop {
		t.Errorf("retired by %q, want %s", by, shop)
	}
	if by := retiredBy(t, s, db, "A", "ann@example.com"); by != "erased:"+ann {
		t.Errorf("retired by %q, want %s", by, ann)
	}
}
