package handlers

// The sovereign-admin's action that erases a customer (BSS-623): who may do
// it, when it is refused, and what the report says. The tests that write need
// BILLING_TEST_PG_URL, like metering_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

func asRole(r *http.Request, role string) *http.Request {
	return r.WithContext(middleware.WithClaims(r.Context(), jwt.MapClaims{"sub": "admin-1", "role": role}))
}

func erasureCall(h *Handler, role, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, asRole(httptest.NewRequest(method, path, strings.NewReader(body)), role))
	return w
}

// organizationService answers the question which Organizations a user owns.
func organizationService(t *testing.T, code int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/internal/users/") || !strings.HasSuffix(r.URL.Path, "/organizations") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestErasure_OnlyTheSovereignAdminMayAct(t *testing.T) {
	h := &Handler{} // a call that passes the check would panic: no store
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/billing/admin/erasure-settings", ""},
		{http.MethodPut, "/billing/admin/erasure-settings", `{"purchase_records_keep_months":84}`},
		{http.MethodPost, "/billing/admin/erasures", `{"user_id":"u1"}`},
		{http.MethodGet, "/billing/admin/erasures/e1", ""},
	} {
		for _, role := range []string{"", "member", "owner"} {
			w := erasureCall(h, role, c.method, c.path, c.body)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "sovereign-admin") {
				t.Errorf("%s %s as %q = %d %s; want 403 that says who may", c.method, c.path, role, w.Code, w.Body)
			}
		}
	}
}

func TestErasure_RefusedOrUnclearWithoutTouchingTheStore(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for name, c := range map[string]struct {
		url  string
		want int
		say  string
	}{
		"owns a running Organization": {organizationService(t, 200, `{"organizations":[{"id":"o1","slug":"acme","status":"active"}]}`), 409, "acme"},
		"no address configured":       {"", 503, ""},
		"service away":                {closed.URL, 503, ""},
		"service fails":               {organizationService(t, 500, `{}`), 503, ""},
		"answer is no JSON":           {organizationService(t, 200, `<html>`), 503, ""},
		"answer without a list":       {organizationService(t, 200, `{}`), 503, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := &Handler{TenantURL: c.url} // no store: a write would panic
			w := erasureCall(h, "sovereign-admin", http.MethodPost, "/billing/admin/erasures", `{"user_id":"u1"}`)
			if w.Code != c.want || !strings.Contains(w.Body.String(), c.say) {
				t.Fatalf("answer = %d %s; want %d naming %q", w.Code, w.Body, c.want, c.say)
			}
		})
	}
	h := &Handler{}
	for _, body := range []string{``, `{}`, `{"user_id":" "}`, `{"user_id":"u1","email":"a@example.com"}`} {
		if w := erasureCall(h, "superadmin", http.MethodPost, "/billing/admin/erasures", body); w.Code != http.StatusBadRequest {
			t.Errorf("body %q = %d, want 400", body, w.Code)
		}
	}
}

func erasureCount(t *testing.T, db *sql.DB) (n int) {
	t.Helper()
	if err := db.QueryRow(`SELECT count(*) FROM customer_erasures`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestErasure_FromTheRequestToTheFinishedReport(t *testing.T) {
	h, db, _ := pgWallet(t, 0)
	h.TenantURL = organizationService(t, 200, `{"organizations":[]}`)
	var userID, email string
	if err := db.QueryRow(`SELECT user_id, email FROM customers`).Scan(&userID, &email); err != nil {
		t.Fatal(err)
	}
	const admin = "sovereign-admin"
	post := func(user string) *httptest.ResponseRecorder {
		return erasureCall(h, admin, http.MethodPost, "/billing/admin/erasures", `{"user_id":"`+user+`"}`)
	}

	if w := post(userID); w.Code != http.StatusConflict || erasureCount(t, db) != 0 {
		t.Fatalf("without a keeping time = %d %s; want 409 and nothing recorded", w.Code, w.Body)
	}
	for _, body := range []string{`{"purchase_records_keep_months":0}`, `{"purchase_records_keep_months":601}`, `{}`} {
		if w := erasureCall(h, admin, http.MethodPut, "/billing/admin/erasure-settings", body); w.Code != http.StatusBadRequest {
			t.Errorf("keeping time %s = %d, want 400", body, w.Code)
		}
	}
	if w := erasureCall(h, admin, http.MethodPut, "/billing/admin/erasure-settings", `{"purchase_records_keep_months":84}`); w.Code != http.StatusOK {
		t.Fatalf("record the keeping time = %d %s", w.Code, w.Body)
	}
	if w := erasureCall(h, admin, http.MethodGet, "/billing/admin/erasure-settings", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "84") {
		t.Fatalf("read the keeping time = %d %s", w.Code, w.Body)
	}
	if w := post("nobody"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown customer = %d, want 404", w.Code)
	}

	w := post(userID)
	var rep store.ErasureReport
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil || w.Code != http.StatusAccepted {
		t.Fatalf("erase = %d %s (%v); want 202 with the report", w.Code, w.Body, err)
	}
	if rep.RequestedBy != "admin-1" || rep.Complete || strings.Contains(w.Body.String(), email) {
		t.Fatalf("report = %s", w.Body)
	}

	consumer := &ErasureConsumer{Store: h.Store}
	send := func(data string) {
		t.Helper()
		if err := consumer.handle(context.Background(), &events.Event{ID: "ev", Data: json.RawMessage(data)}); err != nil {
			t.Fatalf("answer %s is delivered again for ever: %v", data, err)
		}
	}
	read := func() (got store.ErasureReport) {
		t.Helper()
		w := erasureCall(h, admin, http.MethodGet, "/billing/admin/erasures/"+rep.ID, "")
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("report = %d %s (%v)", w.Code, w.Body, err)
		}
		return got
	}
	// None of these is an answer: nobody may stand as done because of one.
	for _, bad := range []string{
		`"text"`,
		`{"erasureId":"` + rep.ID + `","service":"auth"}`,
		`{"erasureId":"` + rep.ID + `","service":"auth","removed":[],"kept":[{"what":"x","count":1,"reason":"","until":null}]}`,
		`{"erasureId":"unknown","service":"auth","removed":[],"kept":[]}`,
	} {
		send(bad)
	}
	for _, line := range read().Services {
		if line.Result != store.ErasureResultMissing {
			t.Fatalf("%s stands as %s without an answer", line.Service, line.Result)
		}
	}
	for _, service := range store.ErasureServices {
		if read().Complete {
			t.Fatalf("complete before %s answered", service)
		}
		send(`{"erasureId":"` + rep.ID + `","service":"` + service + `","removed":[{"what":"addresses","count":1}],"kept":[]}`)
	}
	if got := read(); !got.Complete {
		t.Fatalf("report after every answer = %+v", got)
	}
	if w := erasureCall(h, admin, http.MethodGet, "/billing/admin/erasures/none", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown report = %d, want 404", w.Code)
	}

	// The bus delivers again when the write fails.
	_ = db.Close()
	err := consumer.handle(context.Background(), &events.Event{ID: "ev",
		Data: json.RawMessage(`{"erasureId":"` + rep.ID + `","service":"auth","removed":[],"kept":[]}`)})
	if err == nil {
		t.Fatal("a failed write was acknowledged: the answer is lost")
	}
}
