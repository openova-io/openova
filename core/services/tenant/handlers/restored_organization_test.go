package handlers

// restored_organization_test.go — an Organization that was deleted and set back
// to active is in its owner's list again. The storefront reads that list to
// decide whether the customer still has what he paid for.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/openova-io/openova/core/services/shared/middleware"
)

func setStatus(t *testing.T, h *Handler, id, status string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/tenant/admin/tenants/"+id+"/status", bytes.NewBufferString(`{"status":"`+status+`"}`))
	req.SetPathValue("id", id)
	req = req.WithContext(middleware.WithClaims(req.Context(), jwt.MapClaims{"sub": "admin", "role": "superadmin"}))
	rec := httptest.NewRecorder()
	h.AdminUpdateStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("set %s: HTTP %d: %s", status, rec.Code, rec.Body)
	}
}

// listedFor is what the storefront gets from GET /tenant/orgs for one customer.
func listedFor(t *testing.T, h *Handler, user string) []string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/tenant/orgs", nil)
	req = req.WithContext(middleware.WithClaims(req.Context(), jwt.MapClaims{"sub": user}))
	rec := httptest.NewRecorder()
	h.ListOrgs(rec, req)
	var orgs []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &orgs); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("list: HTTP %d: %s (%v)", rec.Code, rec.Body, err)
	}
	ids := []string{}
	for _, o := range orgs {
		ids = append(ids, o.ID)
	}
	return ids
}

func TestRestoredOrganization_IsInItsOwnersListAgain(t *testing.T) {
	h, db, _ := creationHandler(t)
	cleanup := &MembersCleanupConsumer{Store: h.Store}
	_, id := createAs(t, h, "ann", cartM)
	deletion := mkMembersTenantDeletedEvent(id, "acme")

	setStatus(t, h, id, "deleted")
	if err := cleanup.handleTenantDeleted(t.Context(), deletion); err != nil {
		t.Fatal(err)
	}
	if members := db.all("members"); len(members) != 0 {
		t.Fatalf("members after the deletion: %v; want none", members)
	}

	setStatus(t, h, id, "active")
	if got := listedFor(t, h, "ann"); !slices.Equal(got, []string{id}) {
		t.Errorf("after the restore the owner's list is %q, want %q", got, id)
	}
	// The event of the deletion arrives again, and the restore is repeated.
	if err := cleanup.handleTenantDeleted(t.Context(), deletion); err != nil {
		t.Fatal(err)
	}
	setStatus(t, h, id, "active")
	if got := listedFor(t, h, "ann"); !slices.Equal(got, []string{id}) {
		t.Errorf("after the repeated event the owner's list is %q, want %q", got, id)
	}
	members := db.all("members")
	if len(members) != 1 || members[0]["role"] != "owner" || members[0]["email"] != "ann@example.test" {
		t.Errorf("members: %v; want ann once, as owner", members)
	}
}

// A deletion that is taken back before its event is read keeps every member.
func TestRestoredOrganization_BeforeItsEventKeepsAllMembers(t *testing.T) {
	h, db, _ := creationHandler(t)
	_, id := createAs(t, h, "ann", cartM)
	db.mu.Lock()
	db.docs["members"] = append(db.docs["members"], bson.M{"_id": "m2", "tenant_id": id, "user_id": "bob", "role": "admin"})
	db.mu.Unlock()

	setStatus(t, h, id, "deleted")
	setStatus(t, h, id, "active")
	if err := (&MembersCleanupConsumer{Store: h.Store}).handleTenantDeleted(t.Context(), mkMembersTenantDeletedEvent(id, "acme")); err != nil {
		t.Fatal(err)
	}
	if members := db.all("members"); len(members) != 2 {
		t.Errorf("members: %v; want ann and bob", members)
	}
}
