package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
)

// A setting the customer typed for an application never ends his payment: what
// the event cannot carry is left out, everything else stays, and the order is
// paid once.
func TestCheckout_ASettingThatCannotBeStoredIsLeftOut(t *testing.T) {
	nested := strings.Repeat("[", 9000) + strings.Repeat("]", 9000)
	long := func(n int) string { return `"` + strings.Repeat("x", n) + `"` }
	cases := map[string]struct{ configs, want string }{
		"a character the database does not take": {
			`{"shop":{"title":"Paid","motto":"a\u0000b"}}`, `{"shop":{"title":"Paid"}}`},
		"the character inside a list, a name and an application": {
			`{"shop":{"title":"Paid","list":[{"k":"\u0000"}],"a\u0000":1},"b\u0000":{"x":1}}`, `{"shop":{"title":"Paid"}}`},
		"a value that is too long": {
			`{"shop":{"title":"Paid","motto":` + long(200_000) + `}}`, `{"shop":{"title":"Paid"}}`},
		"two values that are too long together: the longest goes": {
			`{"shop":{"title":"Paid","one":` + long(80_000) + `,"two":` + long(70_000) + `}}`,
			`{"shop":{"title":"Paid","two":` + long(70_000) + `}}`},
		"a value that is longer once it is written as JSON": {
			`{"shop":{"title":"Paid","motto":"` + strings.Repeat("<", 40_000) + `"}}`, `{"shop":{"title":"Paid"}}`},
		"a value that nests too deep": {
			`{"shop":{"title":"Paid","tree":` + nested + `}}`, `{"shop":{"title":"Paid"}}`},
		"every setting": {
			`{"shop":{"motto":"\u0000"}}`, `{"shop":{}}`},
		"nothing to leave out": {
			`{"shop":{"title":"Paid","n":1.5,"on":true,"none":null,"list":[1,"a"]}}`,
			`{"shop":{"title":"Paid","n":1.5,"on":true,"none":null,"list":[1,"a"]}}`},
		"no settings": {`{}`, `{}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			user := "user-" + strings.ReplaceAll(t.Name(), " ", "-")
			db := outboxBytesSchema(t)
			ctx := context.Background()
			st := store.New(db)
			if err := st.Migrate(ctx); err != nil {
				t.Fatalf("migrate: %v", err)
			}
			if err := st.CreateCustomer(ctx, &store.Customer{UserID: user, TenantID: "tenant-paid", Email: "paid@example.com"}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertPromoCode(ctx, &store.PromoCode{Code: "PAID", CreditOMR: 14, Active: true, MaxRedemptions: 1}); err != nil {
				t.Fatal(err)
			}
			tenant := httptest.NewServer(ownedBy(user, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/subdomain"):
					_, _ = w.Write([]byte(`{"subdomain":"paid"}`))
				case strings.HasSuffix(r.URL.Path, "/app-configs"):
					_, _ = fmt.Fprintf(w, `{"app_configs":%s}`, c.configs)
				default:
					_, _ = w.Write([]byte(`{"launched":true}`))
				}
			}))
			defer tenant.Close()
			h := &Handler{Store: st, Packages: offerClient(t, readOfferTree(t)), TenantURL: tenant.URL}

			rec := postCheckout(t, h, checkoutRequest{PlanID: "xl", TenantID: "tenant-paid", PromoCode: "PAID"}, user)
			if rec.Code != http.StatusOK {
				t.Fatalf("checkout = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			var orders, charges int
			if err := db.QueryRow(`SELECT (SELECT count(*) FROM orders WHERE status = 'completed'),
				(SELECT count(*) FROM credit_ledger WHERE reason = 'order-payment')`).Scan(&orders, &charges); err != nil {
				t.Fatal(err)
			}
			if orders != 1 || charges != 1 {
				t.Errorf("%d orders and %d charges, want one of each", orders, charges)
			}
			var raw []byte
			if err := db.QueryRow(`SELECT payload->'app_configs' FROM event_outbox WHERE subject = $1`, store.OrderPlacedSubject).Scan(&raw); err != nil {
				t.Fatalf("the event of the order: %v", err)
			}
			var got, want any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(c.want), &want); err != nil {
				t.Fatal(err)
			}
			if g, w := fmt.Sprint(got), fmt.Sprint(want); g != w {
				t.Errorf("settings of the order = %.200s, want %.200s", g, w)
			}
		})
	}
}
