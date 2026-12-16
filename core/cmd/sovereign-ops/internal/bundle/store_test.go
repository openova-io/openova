package bundle

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func call(s *store, method, target, mt, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if mt != "" {
		r.Header.Set("Content-Type", mt)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestStoreRoutes(t *testing.T) {
	rw, err := newStore(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	ro, err := newStore(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	layer := "a layer"
	ld := digestOf([]byte(layer))
	m := `{"schemaVersion":2,"mediaType":"` + manifestType + `","config":{"mediaType":"c","digest":"` + ld + `","size":7},"layers":[]}`
	md := digestOf([]byte(m))
	cases := []struct {
		name               string
		s                  *store
		method, target, mt string
		body               string
		want               int
		wantBody           string
	}{
		{"the version check", rw, http.MethodGet, "/v2/", "", "", http.StatusOK, ""},
		{"no registry path", rw, http.MethodGet, "/healthz", "", "", http.StatusNotFound, ""},
		{"a manifest put into the bundle", ro, http.MethodPut, "/v2/r/manifests/1.0.0", manifestType, m, http.StatusMethodNotAllowed, "read-only"},
		{"an upload into the bundle", ro, http.MethodPost, "/v2/r/blobs/uploads/", "", "", http.StatusMethodNotAllowed, "read-only"},
		{"a manifest whose config is not held", rw, http.MethodPut, "/v2/r/manifests/1.0.0", manifestType, m, http.StatusBadRequest, "the blob " + ld + " is not held"},
		{"a manifest put at another digest", rw, http.MethodPut, "/v2/r/manifests/" + ld, manifestType, m, http.StatusBadRequest, "not to " + ld},
		{"a manifest of no media type", rw, http.MethodPut, "/v2/r/manifests/1.0.0", "", m, http.StatusBadRequest, "no media type"},
		{"a repository name that is none", rw, http.MethodPut, "/v2/R..x/manifests/1.0.0", manifestType, m, http.StatusBadRequest, "is not a repository name"},
		{"a tag that is none", rw, http.MethodPut, "/v2/r/manifests/-x", manifestType, m, http.StatusBadRequest, "is not a tag"},
		{"a manifest larger than 4 MiB", rw, http.MethodPut, "/v2/r/manifests/1.0.0", manifestType, strings.Repeat(" ", maxManifest+1), http.StatusRequestEntityTooLarge, ""},
		{"a manifest deleted", rw, http.MethodDelete, "/v2/r/manifests/" + md, "", "", http.StatusMethodNotAllowed, ""},
		{"a manifest not held", rw, http.MethodGet, "/v2/r/manifests/1.0.0", "", "", http.StatusNotFound, ""},
		{"a blob of no digest", rw, http.MethodGet, "/v2/r/blobs/../../oci-layout", "", "", http.StatusNotFound, ""},
		{"a blob not held", rw, http.MethodGet, "/v2/r/blobs/" + ld, "", "", http.StatusNotFound, ""},
		{"a blob deleted", rw, http.MethodDelete, "/v2/r/blobs/" + ld, "", "", http.StatusMethodNotAllowed, ""},
		{"an upload never opened", rw, http.MethodPut, "/v2/r/blobs/uploads/7?digest=" + ld, "", layer, http.StatusNotFound, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := call(c.s, c.method, c.target, c.mt, c.body)
			if w.Code != c.want || !strings.Contains(w.Body.String(), c.wantBody) {
				t.Fatalf("got %d %q, want %d %q", w.Code, w.Body.String(), c.want, c.wantBody)
			}
		})
	}
	if !empty(t, rw) {
		t.Fatal("a refused request wrote to the store")
	}

	open := func(repo string) string {
		w := call(rw, http.MethodPost, "/v2/"+repo+"/blobs/uploads/", "", "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("POST upload: %d %q", w.Code, w.Body.String())
		}
		return w.Header().Get("Location")
	}
	if w := call(rw, http.MethodPut, open("r")+"?digest="+ld, "", "a layeR"); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "does not hash to "+ld) {
		t.Fatalf("a blob that does not hash to its digest: %d %q", w.Code, w.Body.String())
	}
	if !empty(t, rw) {
		t.Fatal("a blob that does not hash to its digest was kept")
	}
	loc := open("r")
	if w := call(rw, http.MethodPut, loc+"?digest="+ld, "", layer); w.Code != http.StatusCreated {
		t.Fatalf("a blob upload: %d %q", w.Code, w.Body.String())
	}
	if w := call(rw, http.MethodPut, loc+"?digest="+ld, "", layer); w.Code != http.StatusNotFound {
		t.Fatalf("a closed upload took a second blob: %d", w.Code)
	}
	if w := call(rw, http.MethodGet, "/v2/r/blobs/"+ld, "", ""); w.Code != http.StatusOK || w.Body.String() != layer {
		t.Fatalf("a blob read: %d %q", w.Code, w.Body.String())
	}
	if w := call(rw, http.MethodPut, "/v2/r/manifests/1.0.0", manifestType, m); w.Code != http.StatusCreated || w.Header().Get("Docker-Content-Digest") != md {
		t.Fatalf("a manifest put: %d %q", w.Code, w.Body.String())
	}
	if w := call(rw, http.MethodPut, "/v2/r/manifests/1.0.1", ociIndex, m); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "is held as "+manifestType) {
		t.Fatalf("one manifest under a second media type: %d %q", w.Code, w.Body.String())
	}
	for _, ref := range []string{"r/manifests/1.0.0", "other/manifests/" + md} {
		w := call(rw, http.MethodHead, "/v2/"+ref, "", "")
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != manifestType || w.Header().Get("Docker-Content-Digest") != md || w.Body.Len() != 0 {
			t.Fatalf("HEAD %s: %d %v", ref, w.Code, w.Header())
		}
	}
	if got := tagOf(rw, "r", "1.0.0"); got != md {
		t.Fatalf("the tag r:1.0.0 holds %q", got)
	}
}
