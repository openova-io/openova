package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// modelUsage is one decoded call of the model gateway's meter.
func modelUsage(id, org string, at time.Time, measures ...store.ModelMeasure) store.ModelUsage {
	return store.ModelUsage{Source: "model-gateway/t99.omani.works/r1", ID: id, Subject: org, Data: json.RawMessage(`{}`),
		Organization: org, Kind: store.ResourceKindModel, Model: "agent-default", OccurredAt: at, Measures: measures, Mapping: 1}
}

func TestIntegrationUsageEventsOverHTTP(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)
	h, st, _ := setupAPIAt(t, now)
	st.SetClock(func() time.Time { return now })
	ctx := context.Background()
	acme, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "admin@acme.example"})
	if err != nil {
		t.Fatal(err)
	}
	src, _, err := st.UpsertSource(ctx, acme.ID, store.SourceKindOrg, "", "acme")
	if err != nil {
		t.Fatal(err)
	}
	book, err := st.CreatePriceBook(ctx, store.PriceBookInput{Name: "models", Scope: "platform", Currency: "OMR", AnnualDivisor: 8760, BillStopped: "none"})
	if err != nil {
		t.Fatal(err)
	}
	// The book prices input tokens only: the output SKU is booked and shown
	// as unpriced, never as zero.
	if _, err := st.PutPriceItems(ctx, book.ID, []store.PriceItem{{SKU: "llm.agent-default.input", Unit: store.UnitKiloToken, UnitPrice: "0.002"}}, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSourcePriceBook(ctx, src.ID, book.ID); err != nil {
		t.Fatal(err)
	}
	at := now.Add(-time.Hour)
	if _, err := st.BookModelUsage(ctx, []store.ModelUsage{
		modelUsage("01JAPI0000000000000000000A", "acme", at,
			store.ModelMeasure{Meter: "llm.tokens.input", Quantity: 1500, SKU: "llm.agent-default.input", Unit: store.UnitKiloToken, Milli: 1500},
			store.ModelMeasure{Meter: "llm.tokens.output", Quantity: 20, SKU: "llm.agent-default.output", Unit: store.UnitKiloToken, Milli: 20},
			store.ModelMeasure{Meter: "llm.requests", Quantity: 1}),
		modelUsage("01JAPI0000000000000000000B", "newco", at,
			store.ModelMeasure{Meter: "llm.tokens.input", Quantity: 10, SKU: "llm.agent-default.input", Unit: store.UnitKiloToken, Milli: 10}),
	}); err != nil {
		t.Fatal(err)
	}
	// One id two gateways used: the source tells them apart.
	twice := modelUsage("01JAPI0000000000000000000C", "acme", at,
		store.ModelMeasure{Meter: "llm.tokens.input", Quantity: 1, SKU: "llm.agent-default.input", Unit: store.UnitKiloToken, Milli: 1})
	twiceR2 := twice
	twiceR2.Source = "model-gateway/t99.omani.works/r2"
	if _, err := st.BookModelUsage(ctx, []store.ModelUsage{twice, twiceR2}); err != nil {
		t.Fatal(err)
	}
	op := operatorSession()

	r := do(t, h, op, http.MethodGet, "/api/v1/usage-events/01JAPI0000000000000000000A", "")
	if r.Code != http.StatusOK {
		t.Fatalf("GET event: %d %s", r.Code, r.Body)
	}
	var ev usageEventDoc
	if err := json.Unmarshal(r.Body.Bytes(), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.State != store.UsageEventPartlyHeld || ev.Reason != store.HoldUnknownMeter || ev.ReasonText != store.HoldSentence[store.HoldUnknownMeter] ||
		ev.SourceID != src.ID || ev.CustomerID != acme.ID || len(ev.Lines) != 3 {
		t.Fatalf("event %s", r.Body)
	}
	if ev.Unpriced == nil || !reflect.DeepEqual(*ev.Unpriced, []string{"llm.agent-default.output"}) {
		t.Fatalf("unpriced %s, want the output SKU the book has no item for", r.Body)
	}
	if l := ev.Lines[0]; l.State != store.UsageEventBooked || l.Booked != "1.500" || l.Hour == nil || !l.Hour.Equal(at.Truncate(time.Hour)) {
		t.Fatalf("booked line %+v", l)
	}
	if l := ev.Lines[2]; l.State != store.UsageEventHeld || l.Reason != store.HoldUnknownMeter || l.Booked != "" {
		t.Fatalf("held line %+v", l)
	}

	// The held events, with the sentence of every reason.
	r = do(t, h, op, http.MethodGet, "/api/v1/usage-events?reason=unknown-organization", "")
	var list struct {
		Events  []usageEventDoc   `json:"events"`
		Reasons map[string]string `json:"reasons"`
	}
	if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &list) != nil {
		t.Fatalf("GET held: %d %s", r.Code, r.Body)
	}
	if len(list.Events) != 1 || list.Events[0].ID != "01JAPI0000000000000000000B" || list.Events[0].ReasonText != store.HoldSentence[store.HoldUnknownOrganization] ||
		len(list.Reasons) != len(store.HoldSentence) || list.Events[0].Unpriced != nil {
		t.Fatalf("held list %s", r.Body)
	}
	r = do(t, h, op, http.MethodGet, "/api/v1/usage-events", "")
	if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &list) != nil || len(list.Events) != 2 {
		t.Fatalf("GET all held: %d %s", r.Code, r.Body)
	}
	// An event of an unknown Organization has no source: nothing to price.
	r = do(t, h, op, http.MethodGet, "/api/v1/usage-events/01JAPI0000000000000000000B", "")
	if r.Code != http.StatusOK || strings.Contains(r.Body.String(), "unpriced_skus") {
		t.Fatalf("held event: %d %s", r.Code, r.Body)
	}

	// The failures, each with its sentence.
	for _, c := range []struct {
		sess       *store.Session
		path, want string
		code       int
	}{
		{op, "/api/v1/usage-events?reason=bogus", "reason must be one of the hold reasons", http.StatusBadRequest},
		{op, "/api/v1/usage-events?limit=0", "limit must be a whole number from 1 to 500", http.StatusBadRequest},
		{op, "/api/v1/usage-events?limit=501", "limit must be a whole number from 1 to 500", http.StatusBadRequest},
		{op, "/api/v1/usage-events/01JAPI00000000000000000000", "not found", http.StatusNotFound},
		{op, "/api/v1/usage-events/01JAPI0000000000000000000C", "is used by more than one source; name the source", http.StatusConflict},
		{&store.Session{Email: "admin@acme.example", Role: store.RoleCustomerAdmin, CustomerID: &acme.ID, ExpiresAt: time.Now().Add(time.Hour)},
			"/api/v1/usage-events/01JAPI0000000000000000000A", "permission metering.read required at the Sovereign", http.StatusForbidden},
		{nil, "/api/v1/usage-events", "", http.StatusUnauthorized},
	} {
		r := do(t, h, c.sess, http.MethodGet, c.path, "")
		if r.Code != c.code || !strings.Contains(r.Body.String(), c.want) {
			t.Fatalf("GET %s: %d %s, want %d with %q", c.path, r.Code, r.Body, c.code, c.want)
		}
	}
	r = do(t, h, op, http.MethodGet, "/api/v1/usage-events/01JAPI0000000000000000000C?source=model-gateway/t99.omani.works/r2", "")
	var named usageEventDoc
	// Every booked SKU is priced: the list is there, and empty.
	if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &named) != nil || named.Source != "model-gateway/t99.omani.works/r2" || named.State != store.UsageEventBooked ||
		!strings.Contains(r.Body.String(), `"unpriced_skus":[]`) {
		t.Fatalf("GET event of a named source: %d %s", r.Code, r.Body)
	}
	r = do(t, h, op, http.MethodGet, "/api/v1/usage-events?limit=1", "")
	if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &list) != nil || len(list.Events) != 1 {
		t.Fatalf("GET held limit 1: %d %s", r.Code, r.Body)
	}
}
