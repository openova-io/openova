package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/cortex/internal/ingest/connector"
	"github.com/openova-io/openova/products/cortex/internal/ingest/web"
)

// route records what the fetch posts to a result route.
type route struct {
	mu    sync.Mutex
	posts []connector.Result
	auth  []string
	raw   bytes.Buffer
}

func (r *route) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var res connector.Result
		if err := json.Unmarshal(body, &res); err != nil {
			t.Errorf("a post is not a result: %v", err)
		}
		r.mu.Lock()
		r.posts = append(r.posts, res)
		r.auth = append(r.auth, req.Header.Get("Authorization"))
		r.raw.Write(body)
		r.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func files(t *testing.T, cred string) (token, credential string) {
	dir := t.TempDir()
	token, credential = filepath.Join(dir, "token"), filepath.Join(dir, "credential")
	if err := os.WriteFile(token, []byte("the-job-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credential, []byte(cred), 0o600); err != nil {
		t.Fatal(err)
	}
	return token, credential
}

// TestARefusedFetchPostsItsRuleNeverTheCredential: a source the rules refuse ends the run failed
// with the rule as its reason; neither the post nor the log holds the credential, and the post
// presents the Job's token.
func TestARefusedFetchPostsItsRuleNeverTheCredential(t *testing.T) {
	const secret = "user:s3cret-token-value"
	var r route
	srv := r.serve(t)
	token, cred := files(t, secret)
	for _, u := range []string{"http://git.example.com/repo.git", "https://10.0.0.1/repo.git", "https://git.example.com/repo.git?x=1"} {
		r.posts, r.auth = nil, nil
		var stderr bytes.Buffer
		code := run(context.Background(), []string{"--url=" + u, "--run=r1", "--results-url=" + srv.URL,
			"--token-file=" + token, "--credential-file=" + cred}, &stderr, nil)
		if code != 1 || len(r.posts) != 1 || r.posts[0].Failed == nil || r.posts[0].Run != "r1" {
			t.Fatalf("%s: exit %d, posts %+v, want one failure", u, code, r.posts)
		}
		if !strings.Contains(r.posts[0].Failed.Reason, "refused by rule") {
			t.Errorf("%s: reason %q does not name the rule", u, r.posts[0].Failed.Reason)
		}
		if r.auth[0] != "Bearer the-job-token" {
			t.Errorf("%s: the post presents %q, want the Job's token", u, r.auth[0])
		}
		if strings.Contains(r.raw.String()+stderr.String(), "s3cret") {
			t.Errorf("%s: the credential is in the post or the log", u)
		}
	}
}

// TestALargeCredentialFailsTheRun: a credential file larger than the connector's bound fails
// the run without a fetch.
func TestALargeCredentialFailsTheRun(t *testing.T) {
	var r route
	srv := r.serve(t)
	token, cred := files(t, strings.Repeat("x", connector.MaxCredentialBytes+1))
	code := run(context.Background(), []string{"--url=https://git.example.com/repo.git", "--run=r2",
		"--results-url=" + srv.URL, "--token-file=" + token, "--credential-file=" + cred}, io.Discard, nil)
	if code != 1 || len(r.posts) != 1 || r.posts[0].Failed == nil || !strings.Contains(r.posts[0].Failed.Reason, "larger than") {
		t.Fatalf("exit %d, posts %+v, want one failure for the size", code, r.posts)
	}
}

// TestFlagsAreRequired: a run without its run id or result route does not start, nor a git run
// of two repositories, a web run with a git reference, path or credential, or another connector.
func TestFlagsAreRequired(t *testing.T) {
	if code := run(context.Background(), []string{"--url=https://git.example.com/r.git"}, io.Discard, nil); code != 2 {
		t.Errorf("exit %d, want 2", code)
	}
	tail := []string{"--run=r4", "--results-url=http://127.0.0.1:1/", "--token-file=/nonexistent"}
	for _, args := range [][]string{
		{"--url=https://git.example.com/a.git", "--url=https://git.example.com/b.git"},
		{"--connector=web", "--url=https://docs.example.com/a", "--ref=main"},
		{"--connector=web", "--url=https://docs.example.com/a", "--path=docs/**"},
		{"--connector=web", "--url=https://docs.example.com/a", "--credential-file=/nonexistent"},
		{"--connector=svn", "--url=https://docs.example.com/a"},
	} {
		if code := run(context.Background(), append(args, tail...), io.Discard, nil); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

// TestAWebPageOnAPrivateAddressFailsTheRun: a web page whose host resolves to a private address
// ends the run failed with the reason address-not-public, and no connection to it is opened: the
// fence refuses the address before the dial.
func TestAWebPageOnAPrivateAddressFailsTheRun(t *testing.T) {
	var r route
	srv := r.serve(t)
	token, _ := files(t, "")
	resolved := 0
	fence, err := connector.NewFence("10.42.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	fence = fence.WithResolver(func(context.Context, string) ([]netip.Addr, error) {
		resolved++
		return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
	}, nil)
	code := run(context.Background(), []string{"--connector=web", "--url=https://intranet.example.com/handbook",
		"--run=r3", "--results-url=" + srv.URL, "--token-file=" + token}, io.Discard, fence)
	if code != 1 || len(r.posts) != 1 || r.posts[0].Failed == nil || resolved == 0 {
		t.Fatalf("exit %d, posts %+v, resolved %d: want one failure after a lookup", code, r.posts, resolved)
	}
	if reason := r.posts[0].Failed.Reason; !strings.HasPrefix(reason, "refused by rule 3: "+web.NotPublic) {
		t.Errorf("reason %q, want rule 3 and %s", reason, web.NotPublic)
	}
}
