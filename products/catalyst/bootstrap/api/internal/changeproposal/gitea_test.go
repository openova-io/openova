package changeproposal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

type tokens struct {
	err   error
	asked []string
}

func (t *tokens) Token(_ context.Context, robot string) (string, error) {
	t.asked = append(t.asked, robot)
	if t.err != nil {
		return "", t.err
	}
	return "tok-" + robot, nil
}

type pull struct {
	number int
	head   string
	files  []string
}

// giteaDouble answers the two list endpoints of the lister with paging, as
// Gitea does: limit per page, a short page is the last.
type giteaDouble struct {
	mu     sync.Mutex
	pulls  []pull
	status int    // non-zero answers every request with it
	raw    string // non-empty answers every request with it
	// filesStatus and filesRaw do the same for the files of a pull request
	// only: the list of pull requests is answered well.
	filesStatus int
	filesRaw    string
	token       string
	requests    []string
}

func (g *giteaDouble) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = append(g.requests, r.URL.Path+"?"+r.URL.RawQuery)
	if r.Header.Get("Authorization") != "token "+g.token || r.Method != http.MethodGet {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if g.status != 0 {
		w.WriteHeader(g.status)
		return
	}
	if g.raw != "" {
		_, _ = w.Write([]byte(g.raw))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if limit <= 0 || page <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	window := func(n int) (int, int) {
		lo, hi := (page-1)*limit, page*limit
		if lo > n {
			lo = n
		}
		if hi > n {
			hi = n
		}
		return lo, hi
	}
	const prefix = "/api/v1/repos/acme/catalyst-tenant/pulls"
	switch {
	case r.URL.Path == prefix:
		if r.URL.Query().Get("state") != "open" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		lo, hi := window(len(g.pulls))
		out := []map[string]any{}
		for _, p := range g.pulls[lo:hi] {
			out = append(out, map[string]any{"number": p.number, "html_url": fmt.Sprintf("https://gitea.example.invalid/acme/catalyst-tenant/pulls/%d", p.number), "head": map[string]any{"ref": p.head}})
		}
		_ = json.NewEncoder(w).Encode(out)
	case strings.HasPrefix(r.URL.Path, prefix+"/") && strings.HasSuffix(r.URL.Path, "/files"):
		if g.filesStatus != 0 {
			w.WriteHeader(g.filesStatus)
			return
		}
		if g.filesRaw != "" {
			_, _ = w.Write([]byte(g.filesRaw))
			return
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix+"/"), "/files"))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for _, p := range g.pulls {
			if p.number == n {
				lo, hi := window(len(p.files))
				out := []map[string]any{}
				for _, f := range p.files[lo:hi] {
					out = append(out, map[string]any{"filename": f, "status": "modified"})
				}
				_ = json.NewEncoder(w).Encode(out)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func lister(t *testing.T, g *giteaDouble, tk *tokens) OpenProposals {
	t.Helper()
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return NewGitea(gitwrite.Config{BaseURL: srv.URL + "/", Tokens: tk})
}

// TestGiteaOpen: the lister keeps only change/ heads and walks every page of
// both lists.
func TestGiteaOpen(t *testing.T) {
	var pulls []pull
	for i := 1; i <= 60; i++ {
		pulls = append(pulls, pull{number: i, head: fmt.Sprintf("feature/%d", i), files: []string{"README.md"}})
	}
	pulls[2] = pull{number: 3, head: "change/01JA", files: []string{"intent/applications/site.yaml"}}
	var many []string
	for i := 0; i < 51; i++ {
		many = append(many, fmt.Sprintf("intent/applications/a%02d.yaml", i))
	}
	pulls[54] = pull{number: 55, head: "change/01JB", files: many}
	pulls[56] = pull{number: 57, head: "changes/01JC", files: []string{"intent/applications/x.yaml"}}
	g := &giteaDouble{pulls: pulls, token: "tok-acme-iac-bot"}
	tk := &tokens{}
	got, err := lister(t, g, tk).Open(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	want := []Proposal{
		{URL: "https://gitea.example.invalid/acme/catalyst-tenant/pulls/3", Branch: "change/01JA", Paths: []string{"intent/applications/site.yaml"}},
		{URL: "https://gitea.example.invalid/acme/catalyst-tenant/pulls/55", Branch: "change/01JB", Paths: many},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if !reflect.DeepEqual(tk.asked, []string{"acme-iac-bot"}) {
		t.Fatalf("tokens asked for %v", tk.asked)
	}
	wantReq := []string{
		"/api/v1/repos/acme/catalyst-tenant/pulls?state=open&limit=50&page=1",
		"/api/v1/repos/acme/catalyst-tenant/pulls/3/files?limit=50&page=1",
		"/api/v1/repos/acme/catalyst-tenant/pulls?state=open&limit=50&page=2",
		"/api/v1/repos/acme/catalyst-tenant/pulls/55/files?limit=50&page=1",
		"/api/v1/repos/acme/catalyst-tenant/pulls/55/files?limit=50&page=2",
	}
	if !reflect.DeepEqual(g.requests, wantReq) {
		t.Fatalf("requests %v\nwant %v", g.requests, wantReq)
	}
}

// TestGiteaOpenNone: a repository without an open change/ pull request is an
// empty answer and no error.
func TestGiteaOpenNone(t *testing.T) {
	g := &giteaDouble{pulls: []pull{{number: 1, head: "main", files: []string{"x"}}}, token: "tok-acme-iac-bot"}
	got, err := lister(t, g, &tokens{}).Open(context.Background(), "acme")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want none and no error", got, err)
	}
}

// TestGiteaOpenFailures: every failure is gitwrite.ErrUnavailable, never an
// empty list.
func TestGiteaOpenFailures(t *testing.T) {
	change := []pull{{number: 4, head: "change/01JD", files: []string{"intent/applications/site.yaml"}}}
	var full []pull
	for i := 1; i <= pageSize*maxPages; i++ {
		full = append(full, pull{number: i, head: "feature/x", files: []string{"x"}})
	}
	var fullFiles []string
	for i := 0; i < pageSize*maxPages; i++ {
		fullFiles = append(fullFiles, fmt.Sprintf("intent/applications/a%04d.yaml", i))
	}
	cases := []struct {
		name  string
		g     *giteaDouble
		tk    *tokens
		base  string // "none" builds a lister without a base
		files bool   // the failure is a read of files after a good list
	}{
		{"status 500", &giteaDouble{pulls: change, token: "tok-acme-iac-bot", status: 500}, &tokens{}, "", false},
		{"status 404", &giteaDouble{pulls: change, token: "tok-acme-iac-bot", status: 404}, &tokens{}, "", false},
		{"a wrong token", &giteaDouble{pulls: change, token: "other"}, &tokens{}, "", false},
		{"a body not JSON", &giteaDouble{pulls: change, token: "tok-acme-iac-bot", raw: "<html>"}, &tokens{}, "", false},
		{"a body of another shape", &giteaDouble{pulls: change, token: "tok-acme-iac-bot", raw: `{"message":"x"}`}, &tokens{}, "", false},
		{"the token cannot be had", &giteaDouble{pulls: change, token: "tok-acme-iac-bot"}, &tokens{err: errors.New("no robot")}, "", false},
		{"more pages than the bound", &giteaDouble{pulls: full, token: "tok-acme-iac-bot"}, &tokens{}, "", false},
		{"no base", &giteaDouble{pulls: change, token: "tok-acme-iac-bot"}, &tokens{}, "none", false},
		{"the files fail after a good list", &giteaDouble{pulls: change, token: "tok-acme-iac-bot", filesStatus: 502}, &tokens{}, "", true},
		{"the files are not JSON after a good list", &giteaDouble{pulls: change, token: "tok-acme-iac-bot", filesRaw: "<html>"}, &tokens{}, "", true},
		{"more pages of files than the bound", &giteaDouble{pulls: []pull{{number: 4, head: "change/01JD", files: fullFiles}}, token: "tok-acme-iac-bot"}, &tokens{}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := lister(t, tc.g, tc.tk)
			if tc.base == "none" {
				l = NewGitea(gitwrite.Config{Tokens: tc.tk})
			}
			got, err := l.Open(context.Background(), "acme")
			if !errors.Is(err, gitwrite.ErrUnavailable) || got != nil {
				t.Fatalf("got %v, %v; want gitwrite.ErrUnavailable", got, err)
			}
			if !tc.files {
				return
			}
			tc.g.mu.Lock()
			defer tc.g.mu.Unlock()
			last := ""
			if n := len(tc.g.requests); n > 0 {
				last = tc.g.requests[n-1]
			}
			if !strings.Contains(last, "/pulls/4/files?") {
				t.Fatalf("the last request is %q; want a read of the files of pull request 4", last)
			}
			if tc.name == "more pages of files than the bound" && len(tc.g.requests) != 1+maxPages {
				t.Fatalf("%d requests; want the list and %d pages of files, then a stop", len(tc.g.requests), maxPages)
			}
		})
	}
	if _, err := NewGitea(gitwrite.Config{BaseURL: "http://x.invalid"}).Open(context.Background(), "acme"); !errors.Is(err, gitwrite.ErrUnavailable) {
		t.Fatalf("no token source: %v", err)
	}
}
