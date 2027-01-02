package keycloak

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUserIDByName(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		id     string
		found  bool
		fails  bool
	}{
		"the account":                        {200, `[{"id":"a","username":"ann+work@acme.example"}]`, "a", true, false},
		"in another case":                    {200, `[{"id":"a","username":"Ann+Work@acme.example"}]`, "a", true, false},
		"one alike first":                    {200, `[{"id":"b","username":"ann work@acme.example"},{"id":"a","username":"ann+work@acme.example"}]`, "a", true, false},
		"only one alike":                     {200, `[{"id":"b","username":"ann work@acme.example"}]`, "", false, false},
		"none":                               {200, `[]`, "", false, false},
		"an account without its id":          {200, `[{"username":"ann+work@acme.example"}]`, "", true, false},
		"the service is away":                {503, `[]`, "", false, true},
		"the right is missing":               {403, `{"error":"no"}`, "", false, true},
		"a page in the place of the answer":  {200, `<html>`, "", false, true},
		"an empty answer":                    {200, ``, "", false, true},
		"null, which is not an empty answer": {200, `null`, "", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("username"); got != "ann+work@acme.example" {
					t.Errorf("asked for %q", got)
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			id, found, err := UserIDByName(t.Context(), srv.Client(), srv.URL+"/users", "service", "ann+work@acme.example")
			if id != c.id || found != c.found || (err != nil) != c.fails {
				t.Errorf("%q, %v, %v; want %q, %v, an error %v", id, found, err, c.id, c.found, c.fails)
			}
		})
	}
}
