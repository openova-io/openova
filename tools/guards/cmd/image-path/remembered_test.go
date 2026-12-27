package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const rememberedApp = "openova-io/openova/remembered"

// lostLayer is the line of origin-has for an image whose layer cannot be read.
func lostLayer(image string) string {
	return `(?m)^MISSING AT THE ORIGIN ghcr.io/` + image + `:1: .* but not 1 of its 2 blobs, first layer ` + stubLayer1[:19]
}

// TestRememberedLayer: the origin answers the HEAD request for a layer whose
// content it lost, and the GET with 200, the full Content-Length and no content
// (distribution) or with 404. The check fails and names the image and the blob;
// the repeated copy (skopeo skips such a blob and ends well) sends it again; then
// the same check passes. The same for a config.
func TestRememberedLayer(t *testing.T) {
	app := commaSet(rememberedApp)
	layer := lostLayer(rememberedApp)
	config := strings.Replace(layer, "first layer "+stubLayer1[:19], "first the config "+stubConfig[:19], 1)
	t.Run("the read ends short", func(t *testing.T) { sentAgain(t, stubOptions{remembers: app}, layer) })
	t.Run("the read answers 404", func(t *testing.T) { sentAgain(t, stubOptions{forgets: app}, layer) })
	t.Run("the config ends short", func(t *testing.T) { sentAgain(t, stubOptions{remembersConfig: app}, config) })
}

func sentAgain(t *testing.T, opt stubOptions, missing string) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	opt.user, opt.password = retryUser, retryPw
	st, base, _ := originStub(t, opt)
	flags := []string{"-origin", base, "-ghcr", ghcr.URL, "-retry-pause", "10ms"}
	has, cp := append([]string{"origin-has"}, flags...), append([]string{"origin-copy"}, flags...)
	ref := "ghcr.io/" + rememberedApp + ":1\n"

	rc, out := runWith(t, retryEnv(), ref, has...)
	want(t, "a blob the origin only remembers", rc, 1, out, missing+`: copy it again$`)

	calls, _ := fakeSkopeo(t, "exit 0")
	rc, out = runWith(t, retryEnv(), ref, cp...)
	want(t, "the repeated copy sends it again", rc, 0, out, `(?m)^COPIED ghcr.io/`+rememberedApp+`:1 sha256:[0-9a-f]{64} \(1 blob\(s\) sent again\)$`)
	if got := calls(); len(got) != 1 {
		t.Errorf("skopeo was called as %q, want once", got)
	}
	if _, log := st.record(); !slices.Contains(log, "PUT /v2/"+rememberedApp+"/blobs/uploads/") {
		t.Errorf("no blob was uploaded: %q", log)
	}

	rc, out = runWith(t, retryEnv(), ref, has...)
	want(t, "the same check then passes", rc, 0, out, `(?m)^ORIGIN-HAS PASS 1 `)
}

// TestRememberedLayerKept: what the copy could not repair it says, and it ends
// with a failure.
func TestRememberedLayerKept(t *testing.T) {
	const through = "openova-io/openova-mcp"
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	_, base, _ := originStub(t, stubOptions{user: retryUser, password: retryPw,
		remembers: commaSet(rememberedApp + "," + through), noPush: commaSet(rememberedApp)})
	args := []string{"origin-copy", "-origin", base, "-ghcr", ghcr.URL, "-retry-pause", "10ms", "-settle-every", "10ms"}
	fakeSkopeo(t, "exit 0")

	rc, out := runWith(t, retryEnv(), "ghcr.io/"+rememberedApp+":1\n", args...)
	want(t, "an upload the origin refuses", rc, 1, out, `(?m)^COPY FAILED ghcr.io/`+rememberedApp+`:1: .*`+stubLayer1[:19]+`.* could not be sent again: .*http=403`)

	rc, out = runWith(t, retryEnv(), "ghcr.io/"+through+":1\n", args...)
	want(t, "nobody pushes to the pull-through project", rc, 1, out, `(?m)^COPY FAILED ghcr.io/`+through+`:1: .*`+stubLayer1[:19]+`.*unexpected EOF after 5 tries`)
}

// TestShortReadIsNotAlwaysALoss: only a read that ended short at every try says
// that the content is gone. One that ended short and then was answered is a
// sound image; one that met another failure, ran out of time or was cancelled
// proves nothing.
func TestShortReadIsNotAlwaysALoss(t *testing.T) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stalls := func(w http.ResponseWriter, r *http.Request) {
		endsShort(w, r)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	refusesAt := func(try int32) http.HandlerFunc {
		var n atomic.Int32
		return func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == try {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			endsShort(w, r)
		}
	}
	const perTry = "every time by the time limit of one try"
	for _, blob := range []string{stubLayer1, stubConfig} {
		for _, c := range []struct {
			label string
			times int32
			fail  http.HandlerFunc
			ctx   context.Context
			more  []string
			rc    int
			line  string
		}{
			{"four times, then the content", 4, endsShort, context.Background(), nil, 0, `(?m)^ORIGIN-HAS PASS 1 `},
			{"four times, then 503", 5, refusesAt(5), context.Background(), nil, 2, `(?m)^CANNOT READ .*http=503 after 5 tries`},
			{"four times after a 503", 5, refusesAt(1), context.Background(), nil, 2, `(?m)^CANNOT READ .*unexpected EOF after 5 tries`},
			{perTry, 5, stalls, context.Background(), []string{"-timeout", "400ms"}, 2, `(?m)^CANNOT READ .*` + blob[:19] + `.*after 5 tries`},
			{"until the image's time is over", 5, stalls, context.Background(), []string{"-image-limit", "600ms"}, 2, `(?m)^CANNOT READ .*` + blob[:19]},
			{"no time for a second try", 5, endsShort, context.Background(), []string{"-image-limit", "5s", "-retry-pause", "1h"}, 2, `(?m)^CANNOT READ .*after 1 try \(the 5s for this image are over\)$`},
			{"until the run is cancelled", 5, func(w http.ResponseWriter, r *http.Request) {
				time.AfterFunc(20*time.Millisecond, cancel)
				stalls(w, r)
			}, ctx, nil, 2, `(?m)^CANNOT READ .*\(the run was cancelled\)$`},
		} {
			if blob == stubConfig && c.ctx == ctx {
				continue // the run is cancelled by now
			}
			if blob == stubLayer1 && c.label == perTry {
				continue // a layer's try has a third of -image-limit: the image's time is over first
			}
			base, _ := failing(t, newStub(stubOptions{user: retryUser, password: retryPw}), "GET", "/blobs/"+blob, c.times, c.fail)
			args := append([]string{"origin-has", "-origin", base, "-ghcr", ghcr.URL, "-retry-pause", "10ms"}, c.more...)
			rc, out := runIn(c.ctx, t, retryEnv(), "ghcr.io/"+rememberedApp+":1\n", args...)
			want(t, blob[:19]+" ended short "+c.label, rc, c.rc, out, c.line)
		}
	}
}

// TestTokenRequestCarriesNoBlob: an origin that asks for a new token at the
// upload gets the blob at the upload only.
func TestTokenRequestCarriesNoBlob(t *testing.T) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	fakeSkopeo(t, "exit 0")
	st := newStub(stubOptions{user: retryUser, password: retryPw, remembers: commaSet(rememberedApp)})
	var mu sync.Mutex
	refused, asked := false, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.URL.Path == "/token" && refused {
			asked++
			if r.ContentLength != 0 {
				t.Errorf("the token request carries a body of %d bytes", r.ContentLength)
			}
		}
		if r.Method == http.MethodPut && !refused {
			refused = true
			mu.Unlock()
			w.Header().Set("WWW-Authenticate", `Bearer realm="http://`+r.Host+`/token",service="new"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Unlock()
		st.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	rc, out := runWith(t, retryEnv(), "ghcr.io/"+rememberedApp+":1\n", "origin-copy", "-origin", srv.URL, "-ghcr", ghcr.URL, "-retry-pause", "10ms")
	want(t, "a token renewed at the upload", rc, 0, out, `(?m)^COPIED .* \(1 blob\(s\) sent again\)$`)
	if asked == 0 {
		t.Error("no token was asked for after the 401")
	}
}

// TestLayerReadRetries: a layer read that broke off, or a passing answer to it
// or to an upload, is asked again.
func TestLayerReadRetries(t *testing.T) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	ref := "ghcr.io/" + rememberedApp + ":1\n"
	sound := newStub(stubOptions{user: retryUser, password: retryPw})
	for _, c := range []struct {
		label string
		times int32
	}{{"once", 1}, {"twice", 2}} {
		base, n := failing(t, sound, "GET", "/blobs/"+stubLayer1, c.times, breaksOff)
		rc, out := runWith(t, retryEnv(), ref, "origin-has", "-origin", base, "-ghcr", ghcr.URL, "-retry-pause", "10ms")
		want(t, "the layer read broke off "+c.label, rc, 0, out, `(?m)^ORIGIN-HAS PASS 1 `)
		if n.Load() != c.times+1 {
			t.Errorf("%s: %d reads of the layer, want %d", c.label, n.Load(), c.times+1)
		}
	}

	fakeSkopeo(t, "exit 0")
	hurt := newStub(stubOptions{user: retryUser, password: retryPw, remembers: commaSet(rememberedApp)})
	base, n := failing(t, hurt, "PUT", "/blobs/uploads/", 1, answers(503))
	rc, out := runWith(t, retryEnv(), ref, "origin-copy", "-origin", base, "-ghcr", ghcr.URL, "-retry-pause", "10ms")
	want(t, "an upload the origin answered with 503", rc, 0, out, `(?m)^COPIED .* \(1 blob\(s\) sent again\)$`)
	if n.Load() != 2 || strings.Contains(out, "FAILED") {
		t.Errorf("%d uploads, want 2: %s", n.Load(), out)
	}
}
