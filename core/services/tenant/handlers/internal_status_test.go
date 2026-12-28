package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Billing asks this route whether an Organization it heard was deleted still is,
// before a customer pays the same purchase again.
func TestInternalGetSubdomain_SaysTheStatus(t *testing.T) {
	h, db, _ := creationHandler(t)
	db.mu.Lock()
	db.docs["tenants"] = []bson.M{
		{"_id": "org-1", "subdomain": "one", "status": "active"},
		{"_id": "org-2", "subdomain": "two", "status": "deleted"},
	}
	db.mu.Unlock()
	for id, want := range map[string]struct {
		code        int
		status, err string
	}{
		"org-1": {http.StatusOK, "active", ""},
		"org-2": {http.StatusOK, "deleted", ""},
		"org-3": {http.StatusNotFound, "", "tenant not found"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		h.InternalGetSubdomain(rec, r)
		var got map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if rec.Code != want.code || got["status"] != want.status || got["error"] != want.err {
			t.Errorf("%s: %d %v, want %+v", id, rec.Code, got, want)
		}
	}
}
