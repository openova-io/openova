package api

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// Not known is not "within budget": a month whose usage holds a SKU without
// a rate has a total that is only a lower bound. The customer's own status
// read says "unknown" with the reason — never "ok" — unless the known part
// already exceeds the amount, which stays "exceeded".
func TestIntegrationBudgetStatusIsUnknownWhenARateIsMissing(t *testing.T) {
	h, st, mail := setupBudgetAPI(t)
	s := seedBudgetLedger(t, st)
	ctx := context.Background()
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	bravo := customerClient(t, h, st, "viewer@bravo.example", store.RoleCustomerViewer, s.b.ID)

	roomy := op.mustJSON("POST", "/api/v1/budgets", map[string]any{"name": "Bravo cap", "customer_id": s.b.ID, "amount": "50"}, 201)["id"].(string)
	tight := op.mustJSON("POST", "/api/v1/budgets", map[string]any{"name": "Bravo tight", "customer_id": s.b.ID, "amount": "1"}, 201)["id"].(string)
	if got := bravo.must("GET", "/api/v1/budgets/"+roomy+"/status", 200); got["status"] != "ok" || got["status_reason"] != "" {
		t.Fatalf("a complete total under the amount = %v (%v), want ok", got["status"], got["status_reason"])
	}

	// One hour of a GPU the book has no rate for.
	srcB, _, err := st.UpsertSource(ctx, s.b.ID, "huawei-project", "me-east-1", "proj-b")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	if _, err := st.UpsertUsage(ctx, []store.UsageRecord{{CustomerID: s.b.ID, SourceID: srcB.ID, ResourceID: "gpu-1", ResourceKind: "ecs", SKU: "ecs.p2s.2xlarge", Quantity: "1", Unit: "instance-hour", WindowStart: at, WindowEnd: at.Add(time.Hour), Region: "me-east-1"}}); err != nil {
		t.Fatal(err)
	}
	got := bravo.must("GET", "/api/v1/budgets/"+roomy+"/status", 200)
	if got["status"] != "unknown" || got["status_reason"] != "no rate for ecs.p2s.2xlarge" {
		t.Fatalf("3.36 of 50 with an hour left unpriced = %v (%v), want unknown with its reason", got["status"], got["status_reason"])
	}
	got = bravo.must("GET", "/api/v1/budgets/"+tight+"/status", 200)
	if got["status"] != "exceeded" || got["status_reason"] != "no rate for ecs.p2s.2xlarge" {
		t.Fatalf("3.36 of 1 with an hour left unpriced = %v (%v), want exceeded on the lower bound", got["status"], got["status_reason"])
	}
}
