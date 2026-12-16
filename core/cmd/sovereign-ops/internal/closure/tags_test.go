package closure

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// TestReleaseTags: the tags of catalyst-bom are read page after page as the
// Link header names them; a registry without catalyst-bom holds none.
func TestReleaseTags(t *testing.T) {
	f := newFake(t)
	f.page = 2
	f.tags[bomRepo] = map[string]string{"1.2.3": "sha256:a", "stable": "sha256:a", "1.2.4": "sha256:b", "sha256-a.sig": "sha256:c", "edge": "sha256:b"}
	args := []string{"--to", f.host(), "--to-ca", f.ca, "--release-path", relPath}
	got, err := ReleaseTags(context.Background(), args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1.2.3", "1.2.4", "edge", "sha256-a.sig", "stable"}; !slices.Equal(got, want) {
		t.Fatalf("tags %v, want %v", got, want)
	}
	if n := strings.Count(strings.Join(f.reqs, "\n"), "/tags/list"); n != 3 {
		t.Fatalf("%d pages read, want 3: %v", n, f.reqs)
	}
	got, err = ReleaseTags(context.Background(), []string{"--to", f.host(), "--to-ca", f.ca, "--release-path", "elsewhere"}, io.Discard)
	if err != nil || got != nil {
		t.Fatalf("a registry without catalyst-bom: %v, %v; want no tags", got, err)
	}
	for _, bad := range [][]string{{"--to", f.host()}, {"--release-path", relPath}, append(slices.Clone(args), "extra"), {"--version", "1"}} {
		if _, err := ReleaseTags(context.Background(), bad, io.Discard); err == nil || !strings.Contains(err.Error(), "usage:") {
			t.Fatalf("%v: %v, want the usage", bad, err)
		}
	}
}

// TestReleaseTagsRefusals: a registry that names pages without end, a Link
// without an address, an answer that is not a tag list or a failing registry
// ends the read with an error; 503 is transient.
func TestReleaseTagsRefusals(t *testing.T) {
	cases := []struct {
		name, want string
		serve      func(w http.ResponseWriter, req *http.Request)
		transient  bool
	}{
		{"pages without end", "more than 64 pages", func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Link", `<`+req.URL.RequestURI()+`>; rel="next"`)
			_, _ = io.WriteString(w, `{"tags":["1.0.0"]}`)
		}, false},
		{"a Link without an address", "names no address", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Link", `rel="next"`)
			_, _ = io.WriteString(w, `{"tags":[]}`)
		}, false},
		{"not a tag list", "is not a tag list", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `<html>`)
		}, false},
		{"a refusal", "HTTP 403", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, false},
		{"unavailable", "HTTP 503", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, true},
		{"a later page is gone", "not found", func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Query().Get("last") != "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Link", `</v2/x/tags/list?last=a>; rel="next"`)
			_, _ = io.WriteString(w, `{"tags":["a"]}`)
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(c.serve))
			t.Cleanup(srv.Close)
			args := []string{"--to", strings.TrimPrefix(srv.URL, "http://"), "--to-scheme", "http", "--release-path", relPath}
			_, err := ReleaseTags(context.Background(), args, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want an error with %q", err, c.want)
			}
			if got := errors.Is(err, ops.ErrTransient); got != c.transient {
				t.Fatalf("transient %v, want %v: %v", got, c.transient, err)
			}
		})
	}
}
