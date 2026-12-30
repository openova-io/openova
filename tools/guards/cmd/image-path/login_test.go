package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// front is a registry stand-in behind a front that keeps every credential it
// was sent, and that answers itself where its hook says so.
type front struct {
	url  string
	mu   sync.Mutex
	sent []string // the Authorization headers, in the order they arrived
}

func (f *front) logins() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, a := range f.sent {
		if strings.HasPrefix(a, "Basic ") {
			n++
		}
	}
	return n
}

func (f *front) credentials() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

func startFront(t *testing.T, opt stubOptions, hook func(w http.ResponseWriter, r *http.Request) bool) *front {
	t.Helper()
	f, st := &front{}, newStub(opt)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != "" {
			f.mu.Lock()
			f.sent = append(f.sent, a)
			f.mu.Unlock()
		}
		if hook != nil && hook(w, r) {
			return
		}
		st.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

// refuse answers 401 with the challenge ch.
func refuse(ch string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("WWW-Authenticate", ch)
		w.WriteHeader(http.StatusUnauthorized)
		return true
	}
}

// withOther is the node map of the parent at base with one more name,
// registry.example, that keeps its own registry at other.
func withOther(t *testing.T, base, other string) string {
	t.Helper()
	b, err := json.Marshal(map[string]mirror{
		"ghcr.io":          {Endpoint: []string{base}, Rewrite: map[string]string{"(.*)": "proxy-ghcr/$1"}},
		"registry.example": {Endpoint: []string{other}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The node's login goes to the parent's addresses and to no other: a name that
// keeps its own registry is read without it, whatever that registry asks for.
func TestLoginGoesOnlyToTheParent(t *testing.T) {
	const refs = "ghcr.io/healthy/app:16\nregistry.example/healthy/app:1\n"
	fast := []string{"probe", "-parallel", "1", "-fill-wait", "1s", "-fill-every", "100ms"}
	parentOpt := stubOptions{user: robot, password: "node-token"}

	parent := startFront(t, parentOpt, nil)
	other := startFront(t, stubOptions{}, nil) // a public registry: any reader gets a token
	rc, out := runWith(t, probeEnv(withOther(t, parent.url, other.url), robot, "node-token"), refs, fast...)
	want(t, "a public registry with a Bearer challenge is read without a login", rc, 0, out, `(?m)^IMAGE-PATH PASS 2 images`)
	if n := other.logins(); n != 0 {
		t.Errorf("Bearer: the third party received the node's login %d time(s), want 0", n)
	}
	if parent.logins() == 0 {
		t.Error("Bearer: the parent received no login, want the node's")
	}

	parent = startFront(t, parentOpt, nil)
	other = startFront(t, stubOptions{}, refuse(`Basic realm="x"`))
	rc, out = runWith(t, probeEnv(withOther(t, parent.url, other.url), robot, "node-token"), refs, fast...)
	want(t, "a third party that asks for a Basic login is named, not the node's login", rc, 1, out,
		`(?m)^FAIL registry.example/healthy/app:1 stage=index http=401 .*refuses a read without a login; the node's login goes only to the parent's addresses`)
	if n := other.logins(); n != 0 {
		t.Errorf("Basic: the third party received the node's login %d time(s), want 0", n)
	}

	// The parent names a token service that is not one of its addresses.
	other = startFront(t, stubOptions{}, nil)
	parent = startFront(t, parentOpt, refuse(`Bearer realm="`+other.url+`/token",service="x"`))
	rc, out = runWith(t, probeEnv(withOther(t, parent.url, other.url), robot, "node-token"), "ghcr.io/healthy/app:16\n", fast...)
	want(t, "a foreign token service of the parent is named", rc, 1, out, `(?m)^FAIL ghcr.io/healthy/app:16 .*names the token service .*not an address of the parent`)
	if n := other.logins(); n != 0 {
		t.Errorf("foreign realm: it received the node's login %d time(s), want 0", n)
	}

	// The third party names the parent's token service: a token bought with the
	// node's login would then travel to the third party.
	parent = startFront(t, parentOpt, nil)
	other = startFront(t, stubOptions{}, refuse(`Bearer realm="`+parent.url+`/token",service="stub",scope="repository:x:pull"`))
	rc, out = runWith(t, probeEnv(withOther(t, parent.url, other.url), robot, "node-token"), refs, fast...)
	want(t, "a third party that names the parent's token service", rc, 1, out, `(?m)^IMAGE-PATH FAIL 1/2: registry.example/healthy/app:1 `)
	if got := other.credentials(); len(got) != 0 {
		t.Errorf("borrowed realm: the third party received %d credential(s), want none", len(got))
	}
}

// The origin itself (PROBE_ORIGIN) is an address of the parent: the fill's GET
// there carries the login, also when the node map leads to a cache beside it.
func TestLoginGoesToTheOrigin(t *testing.T) {
	cache := startFront(t, stubOptions{user: robot, password: "node-token"}, nil)
	at := startFront(t, stubOptions{user: robot, password: "node-token"}, nil)
	env := fillEnv(withOther(t, cache.url, "https://registry.example"), at.url)
	runWith(t, env, "ghcr.io/getfill/app:1\n", "probe", "-fill-wait", "300ms", "-fill-every", "100ms")
	if at.logins() == 0 {
		t.Error("the origin received no login, want the node's: its fill needs one")
	}
}

func TestMayLogin(t *testing.T) {
	c := &client{logins: map[string]bool{"parent.example": true, "cache.example:8080": true}}
	for u, ok := range map[string]bool{
		"https://parent.example/v2/":       true,
		"https://PARENT.example:443/token": true,
		"http://parent.example:80/token":   true,
		"http://cache.example:8080/v2/":    true,
		"http://cache.example/v2/":         false,
		"https://parent.example:8443/":     false,
		"https://parent.example.evil/":     false,
		"https://parent.example@evil/":     false,
		"":                                 false,
	} {
		if got := c.mayLogin(u); got != ok {
			t.Errorf("mayLogin(%q) = %v, want %v", u, got, ok)
		}
	}
	if !(&client{}).mayLogin("https://any.example/") {
		t.Error("a client without a list (origin-has, origin-copy) sends its login to the registry it is given")
	}
}

// absentAndHeld answers 404 for the config blob and holds the first layer
// until the reader gives up.
func absentAndHeld(repo string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case !strings.HasPrefix(r.URL.Path, "/v2/"+repo+"/blobs/") || r.Header.Get("Authorization") == "":
			return false
		case strings.HasSuffix(r.URL.Path, stubConfig):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, stubLayer1):
			<-r.Context().Done()
		default:
			return false
		}
		return true
	}
}

// A blob the cache answered 404 for is named, also when another one never answers.
func TestStillFillingNamesTheAbsentBlob(t *testing.T) {
	opt := stubOptions{user: robot, password: "node-token"}
	args := []string{"probe", "-parallel", "1", "-timeout", "300ms", "-fill-wait", "600ms", "-fill-every", "100ms"}

	f := startFront(t, opt, absentAndHeld("proxy-ghcr/healthy/app"))
	rc, out := runWith(t, probeEnv(withOther(t, f.url, "https://registry.example"), robot, "node-token"), "ghcr.io/healthy/app:1\n", args...)
	want(t, "a proxied image", rc, 1, out, `(?m)^FAIL ghcr.io/healthy/app:1 STILL FILLING .*no answer within 600ms .*1 blob\(s\) answered 404, first sha256:`)
	if strings.Contains(out, "nothing is known to be missing") {
		t.Errorf("one blob answered 404 and the line says that nothing is known to be missing:\n%s", out)
	}

	f = startFront(t, opt, absentAndHeld("openova-io/openova/api"))
	m, err := json.Marshal(map[string]mirror{"ghcr.io": {Endpoint: []string{f.url}, Rewrite: map[string]string{"^openova-io/openova/(.*)": "openova-io/openova/$1"}}})
	if err != nil {
		t.Fatal(err)
	}
	rc, out = runWith(t, probeEnv(string(m), robot, "node-token"), "ghcr.io/openova-io/openova/api:1\n", args...)
	want(t, "a hosted image with an absent blob is refused as such", rc, 1, out, `(?m)^IMAGE-PATH FAIL 1/1: ghcr.io/openova-io/openova/api:1 \(MISSING AT THE ORIGIN\)$`)
}

// After a 404 a blob is asked for again, and that request too is held open
// longer than the timeout of one request while the cache fetches.
func TestReadAgainWaitsForTheFill(t *testing.T) {
	var mu sync.Mutex
	asked := 0
	f := startFront(t, stubOptions{user: robot, password: "node-token"}, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") == "" || !strings.HasSuffix(r.URL.Path, "/blobs/"+stubConfig) {
			return false
		}
		mu.Lock()
		asked++
		n := asked
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		time.Sleep(time.Second)
		return false
	})
	rc, out := runWith(t, probeEnv(withOther(t, f.url, "https://registry.example"), robot, "node-token"), "ghcr.io/healthy/app:1\n",
		"probe", "-timeout", "300ms", "-fill-wait", "5s", "-fill-every", "100ms")
	want(t, "the request after a 404 is held as long as the fill may take", rc, 0, out, `(?m)^PASS ghcr.io/healthy/app:1 .*was not cached yet: filled after`)
}
