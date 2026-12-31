package main

import (
	"net/http"
	"sync/atomic"
	"testing"
)

// The login of ghcr reaches ghcr alone and that of the origin the origin alone,
// also when either sends a request on to a registry that asks for a login.
func TestLoginsStayWithTheirRegistry(t *testing.T) {
	env := map[string]string{"ORIGIN_USER": "one", "ORIGIN_TOKEN": "origin-token", "GHCR_USER": "two", "GHCR_TOKEN": "ghcr-token"}
	near := startFront(t, stubOptions{}, nil)
	for _, command := range []string{"origin-has", "origin-copy"} {
		for _, side := range []string{"ghcr", "origin"} {
			var asked atomic.Int32
			ask := refuse(`Basic realm="registry"`)
			third := startFront(t, stubOptions{}, func(w http.ResponseWriter, r *http.Request) bool {
				asked.Add(1)
				return ask(w, r)
			})
			away := startFront(t, stubOptions{}, func(w http.ResponseWriter, r *http.Request) bool {
				http.Redirect(w, r, third.url+r.URL.Path, http.StatusTemporaryRedirect)
				return true
			})
			at := map[string]string{"ghcr": near.url, "origin": near.url}
			at[side] = away.url
			rc, out := runWith(t, env, "ghcr.io/openova-io/openova/catalyst-api:1\n",
				command, "-origin", at["origin"], "-ghcr", at["ghcr"], "-retry-pause", "0s")
			if rc == 0 {
				t.Errorf("%s, %s sends the request elsewhere: exit 0, want a refusal\n%s", command, side, out)
			}
			if asked.Load() == 0 {
				t.Errorf("%s, %s sends the request elsewhere: the third registry was never asked, the case proves nothing\n%s", command, side, out)
			}
			if n := len(third.credentials()); n != 0 {
				t.Errorf("%s, %s sends the request elsewhere: the third registry received %d credential(s), want none", command, side, n)
			}
		}
	}
}
