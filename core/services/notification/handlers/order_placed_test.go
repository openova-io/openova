package handlers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

// placedOrder is catalyst.billing.order.placed in the stored form that billing's
// TestOrderPlacedExampleHasTheFieldsSent holds to what billing sends, with the
// fields of change in place of its own; nil takes a field out.
func placedOrder(t *testing.T, change map[string]any) outboxtest.Wire {
	t.Helper()
	var e events.Event
	if err := json.Unmarshal(outboxtest.Example(t, "catalyst.billing.order.placed"), &e); err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal(e.Data, &data); err != nil {
		t.Fatal(err)
	}
	for field, value := range change {
		if _, sent := data[field]; !sent {
			t.Fatalf("billing sends no field %q", field)
		}
		if data[field] = value; value == nil {
			delete(data, field)
		}
	}
	var err error
	if e.Data, err = json.Marshal(data); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(&e)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The receipt of a paid order states the amount that was paid, in the currency
// it was paid in, and goes to the owner once.
func TestTheReceiptStatesWhatWasPaid(t *testing.T) {
	for name, c := range map[string]struct {
		change map[string]any
		want   string
	}{
		"as stored":                      {nil, "OMR 10.500"},
		"another amount":                 {map[string]any{"amount_baisa": 13990}, "OMR 13.990"},
		"another currency":               {map[string]any{"amount_baisa": 13990, "currency": "USD"}, "USD 13.99"},
		"an older billing, no currency":  {map[string]any{"amount_baisa": 13990, "currency": nil}, "OMR 13.990"},
		"an offer that costs nothing":    {map[string]any{"amount_baisa": 0, "currency": "USD"}, "USD 0.00"},
		"a currency that is no currency": {map[string]any{"amount_baisa": 1000, "currency": "<b>"}, "&lt;b&gt; 1.00"},
	} {
		t.Run(name, func(t *testing.T) {
			h, mailer, tenantSvc, authSvc := handlerWithMocks(t)
			defer tenantSvc.Close()
			defer authSvc.Close()
			event := placedOrder(t, c.change)
			for range 2 {
				if err := h.StartConsumer(context.Background(), event); err != nil {
					t.Fatalf("delivery: %v", err)
				}
			}
			if len(mailer.sent) != 1 || mailer.sent[0].To != "owner@acme.example" || mailer.sent[0].Subject != "Order confirmation" {
				t.Fatalf("sent %+v, want one receipt to the owner", mailer.sent)
			}
			body := mailer.sent[0].Body
			if !strings.Contains(body, ">"+c.want+"</td>") || strings.Contains(body, "$") {
				t.Errorf("the receipt does not say %q:\n%s", c.want, body)
			}
		})
	}
}
