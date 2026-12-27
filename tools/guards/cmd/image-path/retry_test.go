package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// failing serves h, but gives the first times requests of method whose path
// holds part to fail. It counts the requests that match, a login's included
// only when they carry one, so a try is counted once.
func failing(t *testing.T, h http.Handler, method, part string, times int32, fail http.HandlerFunc) (string, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == method && strings.Contains(r.URL.Path, part) && r.Header.Get("Authorization") != "" && n.Add(1) <= times {
			fail(w, r)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &n
}

func answers(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// breaksOff ends the connection without an answer.
func breaksOff(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

const retryUser, retryPw = "robot$openova-warmup", "pw"

func retryEnv() map[string]string {
	return map[string]string{"ORIGIN_USER": retryUser, "ORIGIN_TOKEN": retryPw, "GHCR_USER": "", "GHCR_TOKEN": ""}
}

// TestOriginHasRetries: a registry's passing answer is asked again, a real one
// is not (an independent read of 27 December 2026: one 503 ended the cut).
func TestOriginHasRetries(t *testing.T) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	refs := "ghcr.io/openova-io/openova/catalyst-api:1\nghcr.io/openova-io/agenity:1\n"
	has := func(base string, more ...string) (int, string) {
		return runWith(t, retryEnv(), refs, append([]string{"origin-has", "-origin", base, "-ghcr", ghcr.URL, "-retry-pause", "0s"}, more...)...)
	}
	layer, config := "/blobs/"+stubLayer1, "/blobs/"+stubConfig
	for _, c := range []struct {
		label, method, part string
		times               int32
		fail                http.HandlerFunc
	}{
		{"one 503 on a layer", "HEAD", layer, 1, answers(503)},
		{"one 503 on a config", "GET", config, 1, answers(503)},
		{"four 502 on a layer of one image", "HEAD", "agenity" + layer, 4, answers(502)},
		{"one 429 on a manifest", "GET", "/manifests/", 1, answers(429)},
		{"a connection broken off on a config", "GET", config, 1, breaksOff},
		{"one 503 on the token", "GET", "/token", 1, answers(503)},
	} {
		base, n := failing(t, newStub(stubOptions{user: retryUser, password: retryPw}), c.method, c.part, c.times, c.fail)
		rc, out := has(base)
		want(t, c.label, rc, 0, out, `(?m)^ORIGIN-HAS PASS 2 `)
		if n.Load() <= c.times {
			t.Errorf("%s: %d requests, the failed ones were not sent again", c.label, n.Load())
		}
	}

	// A lasting failure is no verdict, and says how often it was tried.
	base, n := failing(t, newStub(stubOptions{user: retryUser, password: retryPw}), "HEAD", "agenity"+layer, 5, answers(503))
	rc, out := has(base)
	want(t, "five 503 in a row", rc, 2, out, `(?m)^CANNOT READ ghcr.io/openova-io/agenity:1: the origin .*: blob `+stubLayer1[:19]+`: http=503 after 5 tries$`)
	want(t, "  nothing is concluded", rc, 2, out, `(?m)^ORIGIN-HAS CANNOT READ 1/2 `)
	if n.Load() != 5 {
		t.Errorf("five 503 in a row: %d requests, want 5", n.Load())
	}
	base, _ = failing(t, newStub(stubOptions{user: retryUser, password: retryPw}), "GET", "/token", 1000, answers(503))
	rc, out = has(base)
	want(t, "a token service that is down is not a refused login", rc, 2, out, `(?m)^CANNOT READ .*: the token of .*: http=503 after 5 tries$`)

	// 404 and 403 are answers.
	base, n = failing(t, newStub(stubOptions{user: retryUser, password: retryPw}), "HEAD", "agenity"+layer, 1, answers(404))
	rc, out = has(base)
	want(t, "a 404 is missing at once", rc, 1, out, `(?m)^MISSING AT THE ORIGIN ghcr.io/openova-io/agenity:1: `)
	if n.Load() != 1 {
		t.Errorf("a 404: %d requests, want 1", n.Load())
	}
	base, n = failing(t, newStub(stubOptions{user: retryUser, password: retryPw}), "HEAD", "agenity"+layer, 1, answers(403))
	rc, out = has(base)
	want(t, "a 403 is refused at once", rc, 2, out, `(?m)^CANNOT READ ghcr.io/openova-io/agenity:1: .* http=403$`)
	if n.Load() != 1 {
		t.Errorf("a 403: %d requests, want 1", n.Load())
	}
}

// TestDeadRegistry: a registry that does not answer ends the run soon, with its
// own sentence.
func TestDeadRegistry(t *testing.T) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	refs := "ghcr.io/openova-io/openova/a:1\nghcr.io/openova-io/openova/b:1\nghcr.io/openova-io/openova/c:1\n"
	rc, out := runWith(t, retryEnv(), refs, "origin-has", "-origin", dead.URL, "-ghcr", ghcr.URL, "-retry-pause", "0s", "-parallel", "1")
	want(t, "a dead registry", rc, 2, out, `(?m)^ORIGIN-HAS CANNOT READ 3/3 `)
	if five, one := strings.Count(out, "after 5 tries"), strings.Count(out, "after 1 try\n"); five != 1 || one != 2 {
		t.Errorf("a dead registry: %d image(s) tried five times and %d once, want 1 and 2:\n%s", five, one, out)
	}

	release := make(chan struct{})
	hangs := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hangs.Close)
	t.Cleanup(func() { close(release) })
	start := time.Now()
	rc, out = runWith(t, retryEnv(), "ghcr.io/openova-io/openova/a:1\n", "origin-has", "-origin", hangs.URL, "-ghcr", ghcr.URL, "-image-limit", "300ms", "-retry-pause", "0s")
	want(t, "the time limit of an image", rc, 2, out, `(?m)^CANNOT READ .* after 1 try \(the 300ms for this image are over\)$`)
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the time limit of 300ms ended after %s", d)
	}
}

// TestCancelledRun: a cancelled run ends inside a pause of an hour, the one
// before a retry and the one between two reads of a layer that settles.
func TestCancelledRun(t *testing.T) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	const ref = "ghcr.io/openova-io/openova-mcp:1"
	ends := func(label string, rc int, line string, base string, ctx context.Context, args ...string) {
		t.Helper()
		start := time.Now()
		got, out := runIn(ctx, t, retryEnv(), ref+"\n", append(args, "-origin", base, "-ghcr", ghcr.URL, "-image-limit", "9h", "-settle", "9h")...)
		want(t, label, got, rc, out, line)
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%s: the run ended after %s", label, d)
		}
	}
	fakeSkopeo(t, "exit 1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base, _ := failing(t, newStub(stubOptions{user: retryUser, password: retryPw}), "HEAD", "/blobs/"+stubLayer1, 1000, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		time.AfterFunc(20*time.Millisecond, cancel)
	})
	ends("cancelled before a retry", 2, `(?m)^CANNOT READ `+ref+`: .*: http=503 after 1 try \(the run was cancelled\)$`, base, ctx, "origin-copy", "-retry-pause", "1h")

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	// The layer is served whole by GET and never kept.
	var heads atomic.Int32
	st := newStub(stubOptions{user: retryUser, password: retryPw})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.Header.Get("Authorization") != "" && strings.Contains(r.URL.Path, stubLayer1) {
			if heads.Add(1) == 2 {
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		st.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ends("cancelled while a layer settles", 1, `(?m)^COPY FAILED `+ref+`: .* could not be read again: context canceled$`, srv.URL, ctx, "origin-copy", "-settle-every", "1h")
}

// TestTokenRenewed: a cached token the registry no longer takes is asked for
// again, once.
func TestTokenRenewed(t *testing.T) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	for _, c := range []struct {
		label string
		heals bool
		rc    int
		line  string
	}{
		{"an expired token", true, 0, `(?m)^ORIGIN-HAS PASS 1 `},
		{"a login refused for good", false, 2, `(?m)^CANNOT READ .* http=401$`},
	} {
		st := newStub(stubOptions{user: retryUser, password: retryPw})
		var expired atomic.Bool
		var tokens atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/token":
				tokens.Add(1)
				if c.heals {
					expired.Store(false)
				}
			case r.Header.Get("Authorization") != "" && strings.Contains(r.URL.Path, stubConfig) && tokens.Load() == 1:
				expired.Store(true)
			}
			if expired.Load() {
				r.Header.Del("Authorization")
			}
			if r.URL.Path == "/token" {
				r.SetBasicAuth(retryUser, retryPw)
			}
			st.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		rc, out := runWith(t, retryEnv(), "ghcr.io/openova-io/openova/a:1\n", "origin-has", "-origin", srv.URL, "-ghcr", ghcr.URL, "-retry-pause", "0s")
		want(t, c.label, rc, c.rc, out, c.line)
		if tokens.Load() != 2 {
			t.Errorf("%s: %d tokens asked for, want 2", c.label, tokens.Load())
		}
	}
}

// TestFillRetries: the same inside the fill of the pull-through project.
func TestFillRetries(t *testing.T) {
	const ref = "ghcr.io/openova-io/openova-mcp:1"
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	for _, c := range []struct {
		label string
		times int32
		fail  http.HandlerFunc
		rc    int
		line  string
		asked int32
	}{
		{"one 503", 1, answers(503), 0, `(?m)^COPIED ` + ref + ` sha256:[0-9a-f]{64} \(1 layer\(s\) fetched`, 2},
		{"a layer broken off", 1, breaksOff, 0, `(?m)^COPIED ` + ref + ` `, 2},
		{"five 503", 5, answers(503), 1, `(?m)^COPY FAILED ` + ref + `: .* broke off layer .*: http=503 after 5 tries$`, 5},
		{"a 404", 1, answers(404), 1, `(?m)^COPY FAILED ` + ref + `: .* with http=404$`, 1},
	} {
		fakeSkopeo(t, "exit 1")
		base, n := failing(t, newStub(stubOptions{user: retryUser, password: retryPw, noLayer: map[string]bool{"openova-io/openova-mcp": true}}),
			"GET", "/blobs/"+stubLayer1, c.times, c.fail)
		rc, out := runWith(t, retryEnv(), ref+"\n", "origin-copy", "-origin", base, "-ghcr", ghcr.URL, "-settle-every", "10ms", "-retry-pause", "0s")
		want(t, c.label, rc, c.rc, out, c.line)
		if n.Load() != c.asked {
			t.Errorf("%s: the layer was asked for %d time(s), want %d", c.label, n.Load(), c.asked)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	for v, ok := range map[string]func(time.Duration) bool{
		"":     func(d time.Duration) bool { return d == 0 },
		"-3":   func(d time.Duration) bool { return d == 0 },
		"soon": func(d time.Duration) bool { return d == 0 },
		"7":    func(d time.Duration) bool { return d == 7*time.Second },
		time.Now().Add(time.Hour).UTC().Format(http.TimeFormat):  func(d time.Duration) bool { return d > 58*time.Minute && d <= time.Hour },
		time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat): func(d time.Duration) bool { return d == 0 },
	} {
		if d := retryAfter(http.Header{"Retry-After": {v}}); !ok(d) {
			t.Errorf("Retry-After %q gives %s", v, d)
		}
	}
}
