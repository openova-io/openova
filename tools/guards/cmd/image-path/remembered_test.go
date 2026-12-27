package main

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

const rememberedApp = "openova-io/openova/remembered"

// lostLayer is the line of origin-has for an image whose layer cannot be read.
func lostLayer(image string) string {
	return `(?m)^MISSING AT THE ORIGIN ghcr.io/` + image + `:1: .* but not 1 of its 2 blobs, first layer ` + stubLayer1[:19]
}

// TestRememberedLayer: the origin answers the HEAD request for a layer whose
// content it lost. The check fails and names the image and the layer; the
// repeated copy (skopeo skips such a blob and ends well) sends it again; then
// the same check passes.
func TestRememberedLayer(t *testing.T) {
	ghcr := httptest.NewServer(newStub(stubOptions{}))
	t.Cleanup(ghcr.Close)
	st, base, _ := originStub(t, stubOptions{user: retryUser, password: retryPw, remembers: commaSet(rememberedApp)})
	flags := []string{"-origin", base, "-ghcr", ghcr.URL, "-retry-pause", "10ms"}
	has, cp := append([]string{"origin-has"}, flags...), append([]string{"origin-copy"}, flags...)
	ref := "ghcr.io/" + rememberedApp + ":1\n"

	rc, out := runWith(t, retryEnv(), ref, has...)
	want(t, "a layer the origin only remembers", rc, 1, out, lostLayer(rememberedApp)+`: copy it again$`)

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
	want(t, "nobody pushes to the pull-through project", rc, 1, out, `(?m)^COPY FAILED ghcr.io/`+through+`:1: .*`+stubLayer1[:19]+`.*http=404`)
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
