package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/endedsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// A removed User is signed out everywhere; when that cannot be done, the User
// is not removed and the caller hears it.
func TestOrgUsers_DeleteEndsTheSessions(t *testing.T) {
	h, _, em := newTestHandlerWithOrg(t)
	memory := endedsessionstest.NewMemory()
	record := endedsessions.New(memory)
	h.SetAuthConfig(&auth.Config{Ended: record})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/org/users", bytes.NewReader([]byte(`{"email":"alice@acme.example"}`)))
	req.Header.Set("X-Tenant-Host", "console.acme.otech.example")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreateOrgUser(w, req)
	var created orgUserResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	remove := func() int {
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("uuid", created.UUID)
		r := httptest.NewRequest(http.MethodDelete, "/api/v1/org/users/"+created.UUID, nil)
		r.Header.Set("X-Tenant-Host", "console.acme.otech.example")
		w := httptest.NewRecorder()
		h.HandleDeleteOrgUser(w, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx)))
		return w.Code
	}

	memory.SetDown(true)
	if code := remove(); code != http.StatusServiceUnavailable || len(em.deleted) != 0 || storedUser(t, h, created.UUID).State == store.UPSDeleted {
		t.Errorf("store down: delete = %d, events %d; want 503 and the User unchanged", code, len(em.deleted))
	}
	memory.SetDown(false)
	if code := remove(); code != http.StatusNoContent || len(em.deleted) != 1 {
		t.Errorf("delete = %d, events %d; want 204 and one event", code, len(em.deleted))
	}
	given := endedsessions.Session{ID: "jti:1", Persons: []string{"alice@acme.example"}, IssuedAt: time.Now().Add(-time.Hour), Expires: time.Now().Add(time.Hour)}
	if err := record.Check(context.Background(), given); !errors.Is(err, endedsessions.ErrEnded) {
		t.Errorf("a session given before the removal: %v; want ErrEnded", err)
	}
}
