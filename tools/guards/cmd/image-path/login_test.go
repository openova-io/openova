package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// registry is a stand-in that notes the credential of every request it gets.
type registry struct {
	*httptest.Server
	mu    sync.Mutex
	asked int
	creds []string // "<path> <the Authorization header>"
}

func newRegistry(t *testing.T, h http.HandlerFunc) *registry {
	t.Helper()
	r := &registry{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.asked++
		if a := req.Header.Get("Authorization"); a != "" {
			r.creds = append(r.creds, req.URL.Path+" "+a)
		}
		r.mu.Unlock()
		h(w, req)
	}))
	t.Cleanup(r.Close)
	return r
}

// noLogin fails when a login, or a token that is not this registry's own,
// reached r, and when r was not asked at all (the case then proves nothing).
func (r *registry) noLogin(t *testing.T, label, own string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.asked == 0 {
		t.Errorf("%s: the second registry was never asked", label)
	}
	for _, c := range r.creds {
		if own == "" || !strings.HasSuffix(c, " Bearer "+own) {
			t.Errorf("%s: a credential left for another registry: %s", label, c)
		}
	}
}

func refuse(challenge string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", challenge)
		w.WriteHeader(http.StatusUnauthorized)
	}
}

// withEntry is the node map with one more entry, whose endpoint is base and
// which no rewrite leads into a proxy project of the origin.
func withEntry(t *testing.T, mirrors, host, base string) string {
	t.Helper()
	var m map[string]mirror
	if err := json.Unmarshal([]byte(mirrors), &m); err != nil {
		t.Fatal(err)
	}
	m[host] = mirror{Endpoint: []string{base}}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestProbeLoginStaysWithItsRegistry: a list that names a second registry is
// probed without the node's login there, whatever that registry asks for.
func TestProbeLoginStaysWithItsRegistry(t *testing.T) {
	_, base, mirrors := originStub(t, stubOptions{user: robot, password: "node-token"})
	const own, second = "ghcr.io/healthy/app:16", "registry.example.test/healthy/app:16"
	run := func(r *registry) (int, string) {
		env := probeEnv(withEntry(t, mirrors, "registry.example.test", r.URL), robot, "node-token")
		return runWith(t, env, own+"\n"+second+"\n", "probe", "-parallel", "1")
	}

	// Its own token address: asked without a login, and the image is judged.
	st := newStub(stubOptions{})
	r := newRegistry(t, st.ServeHTTP)
	rc, out := run(r)
	want(t, "a second registry with a token for everyone", rc, 0, out, `(?m)^IMAGE-PATH PASS 2 images `)
	r.noLogin(t, "its own token address", "stub-token")

	for _, c := range []struct{ label, challenge string }{
		{"the first registry's token address", fmt.Sprintf(`Bearer realm="%s/token",service="stub",scope="repository:x:pull"`, base)},
		{"a Basic challenge", `Basic realm="registry"`},
	} {
		r := newRegistry(t, refuse(c.challenge))
		rc, out := run(r)
		want(t, c.label, rc, 1, out, `(?m)^IMAGE-PATH FAIL 1/2: registry.example.test/healthy/app:16 \(LOGIN REQUIRED\)$`)
		want(t, "  the first registry still gets the login", rc, 1, out, `(?m)^PASS ghcr.io/healthy/app:16 `)
		r.noLogin(t, c.label, "")
	}
}

// TestLoginDoesNotFollowARedirect: a registry the login was given for sends a
// request on to another one, which asks for a login of its own.
func TestLoginDoesNotFollowARedirect(t *testing.T) {
	r := newRegistry(t, refuse(`Basic realm="registry"`))
	st := newStub(stubOptions{user: robot, password: "node-token"})
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.Contains(req.URL.Path, "/manifests/") {
			http.Redirect(w, req, r.URL+req.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		st.ServeHTTP(w, req)
	}))
	t.Cleanup(first.Close)
	b, err := json.Marshal(map[string]mirror{"ghcr.io": {Endpoint: []string{first.URL}, Rewrite: map[string]string{"(.*)": "proxy-ghcr/$1"}}})
	if err != nil {
		t.Fatal(err)
	}
	rc, out := runWith(t, probeEnv(string(b), robot, "node-token"), "ghcr.io/healthy/app:16\n", "probe")
	want(t, "a redirect to another registry", rc, 1, out, `(?m)^IMAGE-PATH FAIL 1/1: `)
	r.noLogin(t, "a redirect to another registry", "")
}

// TestOriginHasLoginsStayApart: the login of ghcr reaches ghcr alone and that
// of the origin the origin alone, also when either sends a request elsewhere.
func TestOriginHasLoginsStayApart(t *testing.T) {
	r := newRegistry(t, refuse(`Basic realm="registry"`))
	away := newRegistry(t, func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, r.URL+req.URL.Path, http.StatusTemporaryRedirect)
	})
	env := map[string]string{"ORIGIN_USER": "one", "ORIGIN_TOKEN": "origin-token", "GHCR_USER": "two", "GHCR_TOKEN": "ghcr-token"}
	near := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(near.Close)
	for _, c := range []struct{ label, origin, ghcr string }{
		{"ghcr sends the request elsewhere", near.URL, away.URL},
		{"the origin sends the request elsewhere", away.URL, near.URL},
	} {
		rc, out := runWith(t, env, "ghcr.io/openova-io/openova/catalyst-api:1\n",
			"origin-has", "-origin", c.origin, "-ghcr", c.ghcr, "-retry-pause", "0s")
		want(t, c.label, rc, 2, out, `(?m)^ORIGIN-HAS CANNOT READ 1/1 `)
		r.noLogin(t, c.label, "")
	}
}
