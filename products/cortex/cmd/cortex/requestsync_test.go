package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const scheduleJWT = "schedule.jwt.signature"

// tokenFile writes body to a token file of the test.
func tokenFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRequestSync: the request posts the token once, as a bearer token with no body, and exits 0
// when the sync started or runs already, 1 on any other answer and 2 on a wrong flag or token
// file; it never writes the token.
func TestRequestSync(t *testing.T) {
	var calls int
	answer := struct {
		code int
		body string
	}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+scheduleJWT || r.ContentLength > 0 {
			http.Error(w, `{"error":"wrong-request"}`, http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answer.code)
		_, _ = w.Write([]byte(answer.body))
	}))
	defer srv.Close()
	route := srv.URL + "/internal/v1/sources/docs/sync"
	good := tokenFile(t, scheduleJWT+"\n")
	for _, c := range []struct {
		what      string
		args      []string
		code      int
		body      string
		exit      int
		calls     int
		mentioned string
	}{
		{"the sync started", []string{"--url", route, "--token-file", good}, 202, `{"jobId":"cortex-fetch-docs-1"}`, 0, 1, "cortex-fetch-docs-1"},
		{"a sync runs already", []string{"--url", route, "--token-file", good}, 409, `{"error":"sync-running"}`, 0, 1, "runs already"},
		{"the source takes uploads", []string{"--url", route, "--token-file", good}, 409, `{"error":"not-a-fetched-source"}`, 1, 1, "not-a-fetched-source"},
		{"the token is refused", []string{"--url", route, "--token-file", good}, 403, `{"error":"refused"}`, 1, 1, "403 refused"},
		{"the index process fails", []string{"--url", route, "--token-file", good}, 500, `{"error":"internal"}`, 1, 1, "500"},
		{"no token file", []string{"--url", route}, 0, "", 2, 0, "--token-file"},
		{"a missing token file", []string{"--url", route, "--token-file", filepath.Join(t.TempDir(), "none")}, 0, "", 2, 0, "cannot be read"},
		{"an empty token file", []string{"--url", route, "--token-file", tokenFile(t, " \n")}, 0, "", 2, 0, "not one token"},
		{"a token file of two words", []string{"--url", route, "--token-file", tokenFile(t, "a b")}, 0, "", 2, 0, "not one token"},
		{"a token file too long", []string{"--url", route, "--token-file", tokenFile(t, strings.Repeat("a", maxTokenBytes+1))}, 0, "", 2, 0, "more than"},
		{"no address", []string{"--token-file", good}, 0, "", 2, 0, "--url"},
		{"an address with a user", []string{"--url", "http://u:p@cortex-results:9091/x", "--token-file", good}, 0, "", 2, 0, "--url"},
		{"an argument too many", []string{"--url", route, "--token-file", good, "docs"}, 0, "", 2, 0, "unexpected"},
		{"a wrong flag", []string{"--source", "docs"}, 0, "", 2, 0, "-source"},
	} {
		calls, answer.code, answer.body = 0, c.code, c.body
		var out bytes.Buffer
		exit := run(context.Background(), append([]string{"request-sync"}, c.args...), &out, deps{})
		if exit != c.exit || calls != c.calls || !strings.Contains(out.String(), c.mentioned) {
			t.Errorf("%s: exit %d after %d calls, want %d after %d, mentioning %q:\n%s", c.what, exit, calls, c.exit, c.calls, c.mentioned, &out)
		}
		if strings.Contains(out.String(), scheduleJWT) {
			t.Errorf("%s: the token was written", c.what)
		}
	}
}

// TestRequestSyncNoAnswer: a closed address is one failed attempt, exit 1, with no retry.
func TestRequestSyncNoAnswer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	route := srv.URL + "/internal/v1/sources/docs/sync"
	srv.Close()
	var out bytes.Buffer
	if exit := run(context.Background(), []string{"request-sync", "--url", route, "--token-file", tokenFile(t, scheduleJWT)}, &out, deps{}); exit != 1 ||
		!strings.Contains(out.String(), "no answer") {
		t.Errorf("exit %d:\n%s", exit, &out)
	}
}
