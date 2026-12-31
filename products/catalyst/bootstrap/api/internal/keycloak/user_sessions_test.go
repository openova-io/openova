package keycloak

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestEndUserSessions(t *testing.T) {
	var calls []string
	logoutStatus := http.StatusNoContent
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/sovereign/protocol/openid-connect/token":
			_, _ = w.Write([]byte(`{"access_token":"service"}`))
			return
		case "/admin/realms/sovereign/users":
			if r.URL.Query().Get("email") == "ada@example.com" && r.URL.Query().Get("exact") == "true" {
				_, _ = w.Write([]byte(`[{"id":"u-1"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer service" {
			t.Errorf("%s without the service account's token", r.URL.Path)
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.WriteHeader(logoutStatus)
	}))
	defer server.Close()
	c := New(server.URL, "sovereign", "catalyst-api-server", "test-only")

	if err := c.EndUserSessions(t.Context(), " Ada@Example.com"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"POST /admin/realms/sovereign/users/u-1/logout"}; !slices.Equal(calls, want) {
		t.Errorf("calls = %q; want %q", calls, want)
	}
	if err := c.EndUserSessions(t.Context(), "nobody@example.com"); err != nil || len(calls) != 1 {
		t.Errorf("an unknown person: %v, calls %q; want nothing ended", err, calls)
	}
	logoutStatus = http.StatusForbidden
	if err := c.EndUserSessions(t.Context(), "ada@example.com"); err == nil {
		t.Error("a refused logout is reported as done")
	}
}
