package hetzner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// serveList answers every list with n entries under its key and, unless paging
// is nil, with paging as meta.
func serveList(t *testing.T, status, n int, paging any) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entries := make([]map[string]any, n)
		for i := range entries {
			entries[i] = map[string]any{"id": i + 1, "name": "another", "public_key": "ssh-ed25519 AAAA another"}
		}
		body := map[string]any{r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]: entries}
		if paging != nil {
			body["meta"] = paging
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	to, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	before := purgeHTTPClient
	purgeHTTPClient = &http.Client{Transport: &rewriteTransport{from: "api.hetzner.cloud", to: to, base: http.DefaultTransport}}
	t.Cleanup(func() { purgeHTTPClient = before; srv.Close() })
}

// A list that was not read whole is an error and never the end of the list: a
// 404, and a full page that does not say whether another follows.
func TestLists_NotWholeIsAnError(t *testing.T) {
	last := map[string]any{"pagination": map[string]any{"next_page": nil}}
	for _, c := range []struct {
		name      string
		status, n int
		paging    any
		whole     bool
	}{
		{"a full page that names no next one", 200, 50, last, true},
		{"a short page without paging", 200, 49, nil, true},
		{"a full page without paging", 200, 50, nil, false},
		{"a full page with empty paging", 200, 50, map[string]any{}, false},
		{"paging that cannot be read", 200, 50, "none", false},
		{"404", 404, 0, last, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			serveList(t, c.status, c.n, c.paging)
			for list, read := range map[string]func() (int, error){
				"by label": func() (int, error) {
					got, err := listResources(context.Background(), "x", "/v1/servers", "a=b", "servers")
					return len(got), err
				},
				"all": func() (int, error) {
					got, err := listAllResources(context.Background(), "x", "/v1/servers", "servers")
					return len(got), err
				},
				"SSH keys": func() (int, error) {
					got, err := listAllSSHKeysWithPublicKey(context.Background(), "x")
					return len(got), err
				},
			} {
				if n, err := read(); (err == nil) != c.whole || (c.whole && n != c.n) {
					t.Errorf("%s: %d entries, %v; want whole %v", list, n, err, c.whole)
				}
			}
		})
	}
}
