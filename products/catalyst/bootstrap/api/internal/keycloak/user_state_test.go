package keycloak

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUserState(t *testing.T) {
	answers := map[string]struct {
		status int
		body   string
		want   UserState
	}{
		"on":      {http.StatusOK, `{"id":"on","enabled":true,"email":"ada@example.com"}`, UserEnabled},
		"off":     {http.StatusOK, `{"id":"off","enabled":false}`, UserDisabled},
		"gone":    {http.StatusNotFound, `{"error":"User not found"}`, UserMissing},
		"refused": {http.StatusForbidden, `{}`, UserUnknown},
		"silent":  {http.StatusOK, `{"id":"silent"}`, UserUnknown},
		"empty":   {http.StatusOK, `{}`, UserUnknown},
		"broken":  {http.StatusOK, `<html>`, UserUnknown},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/realms/sovereign/protocol/openid-connect/token":
			_, _ = w.Write([]byte(`{"access_token":"service"}`))
			return
		case "/admin/realms/sovereign/users":
			if r.URL.Query().Get("email") == "ada@example.com" {
				_, _ = w.Write([]byte(`[{"id":"off"}]`))
			} else {
				_, _ = w.Write([]byte(`[]`))
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer service" {
			t.Errorf("%s without the service account's token", r.URL.Path)
		}
		a := answers[r.URL.Path[len("/admin/realms/sovereign/users/"):]]
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	defer server.Close()
	c := New(server.URL, "sovereign", "catalyst-api-server", "test-only")

	for id, a := range answers {
		got, err := c.UserState(t.Context(), id)
		if got != a.want || (err != nil) != (a.want == UserUnknown) {
			t.Errorf("UserState(%s) = %v, %v; want %v", id, got, err, a.want)
		}
	}
	for id, want := range map[string]string{"on": "ada@example.com", "off": "", "gone": "", "refused": "error", "broken": "error", "empty": "error"} {
		if got, err := c.UserEmail(t.Context(), id); (err != nil) != (want == "error") || err == nil && got != want {
			t.Errorf("UserEmail(%s) = %q, %v; want %q", id, got, err, want)
		}
	}
	if got, err := c.UserStateByEmail(t.Context(), " Ada@Example.com"); got != UserDisabled || err != nil {
		t.Errorf("by address: %v, %v; want disabled", got, err)
	}
	if got, err := c.UserStateByEmail(t.Context(), "nobody@example.com"); got != UserMissing || err != nil {
		t.Errorf("an unknown address: %v, %v; want missing", got, err)
	}
	for email, want := range map[string]string{" Ada@Example.com": "off", "nobody@example.com": ""} {
		if got, err := c.UserIDByEmail(t.Context(), email); got != want || err != nil {
			t.Errorf("UserIDByEmail(%q) = %q, %v; want %q", email, got, err, want)
		}
	}
}
