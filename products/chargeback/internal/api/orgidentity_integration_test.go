package api

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// TestIntegrationSovereignAdminDecidesWhoseRecordItIs walks the one route:
// the undecided Organization is shown, only a sovereign-admin answers, and
// the answer names the Organization it is about.
func TestIntegrationSovereignAdminDecidesWhoseRecordItIs(t *testing.T) {
	h, st, mail, _, _ := setupAPI(t)
	ctx := context.Background()
	op := &client{t: t, h: h}
	op.signIn(opEmail, mail)
	c, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "acme", Name: "Acme", AdminEmail: "owner@acme.example", Kind: "organization", OrgSlug: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/customers/" + c.ID
	if err := st.MarkOrganizationUndecided(ctx, c, store.OrganizationIdentity{UID: "uid-2", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if got := op.must("GET", path, 200); got["org_candidate_uid"] != "uid-2" || got["org_candidate_since"] == nil {
		t.Fatalf("the undecided Organization is not shown: %v", got)
	}
	answer := func(decision, candidate string) map[string]any {
		return map[string]any{"decision": decision, "candidate": candidate}
	}
	(&client{t: t, h: h}).mustJSON("POST", path+"/organization-identity", answer("close", "uid-2"), 401)
	owner := &client{t: t, h: h}
	owner.signIn("owner@acme.example", mail)
	if rec, _ := owner.json("POST", path+"/organization-identity", answer("continue", "uid-2")); rec.Code != 403 && rec.Code != 404 {
		t.Fatalf("the customer's own owner got %d", rec.Code)
	}
	op.mustJSON("POST", path+"/organization-identity", answer("merge", "uid-2"), 400)
	op.mustJSON("POST", path+"/organization-identity", answer("close", "uid-1"), 409)
	got := op.mustJSON("POST", path+"/organization-identity", answer("close", "uid-2"), 200)
	if got["org_closed_at"] == nil || got["org_former_slug"] != "acme" || got["slug"] == "acme" {
		t.Fatalf("closed record = %v", got)
	}
	op.mustJSON("POST", path+"/organization-identity", answer("close", "uid-2"), 409)
}
