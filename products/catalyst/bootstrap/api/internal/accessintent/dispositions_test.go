package accessintent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

const sessionPath = "/sessions/shop/s1/findings/"

// broker is the access broker's internal listener as a test sees it.
type broker struct {
	status int
	answer string
	got    []map[string]string
	auth   []string
	path   []string
}

// reviewEnv is newEnv with a session shop/s1 of dev@example.org holding the
// findings f1 (open) and f2 (dismissed), and routes forwarding to b.
func reviewEnv(t *testing.T, b *broker, url string) *env {
	t.Helper()
	e := newEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		b.got, b.auth, b.path = append(b.got, body), append(b.auth, r.Header.Get("Authorization")), append(b.path, r.URL.Path)
		w.WriteHeader(b.status)
		_, _ = w.Write([]byte(b.answer))
	}))
	t.Cleanup(srv.Close)
	if url == "broker" {
		url = srv.URL
	}
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("tok-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := &Routes{Deps: func() (intent.Deps, error) { return e.d, e.dErr }, List: e.cache.list,
		Synced: func(string, string) bool { return e.sync }, Now: func() time.Time { return e.now },
		Disposition: &Forward{URL: url, TokenFile: tok}}
	r := chi.NewRouter()
	rt.Register(r)
	e.h = r
	e.cache.set(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": "AccessSession",
		"metadata": map[string]any{"namespace": "shop", "name": "s1", "uid": "u-1"},
		"spec":     map[string]any{"subject": map[string]any{"email": "dev@example.org"}},
		"status": map[string]any{"phase": "Closed", "review": map[string]any{"state": "pending", "findings": []any{
			map[string]any{"id": "f1", "ruleId": "r-sudo", "severity": "high", "offsetSeconds": int64(12), "clock": "session", "source": "rule"},
			map[string]any{"id": "f2", "ruleId": "r-scp", "severity": "low", "offsetSeconds": int64(40), "clock": "recording", "source": "model",
				"disposition": map[string]any{"by": "admin@example.org", "at": "2026-12-01T09:00:00Z", "decision": "dismissed"}},
		}}},
	}})
	e.cache.set(&unstructured.Unstructured{Object: map[string]any{ // s2: active, not reviewed yet
		"apiVersion": apiVersion, "kind": "AccessSession",
		"metadata": map[string]any{"namespace": "shop", "name": "s2", "uid": "u-2"},
		"spec":     map[string]any{"subject": map[string]any{"email": "dev@example.org"}},
		"status":   map[string]any{"phase": "Active"},
	}})
	return e
}

func reviewer(email, tier string) *auth.Claims {
	c := person(email, tier)
	c.Groups = []string{"/sovereign-admins"}
	return c
}

// TestDispose_Forwarded: a disposition is forwarded to the broker; its comment
// is counted in characters, as the broker and the screen count it, so 300
// characters pass whether they are ASCII or not (300 "é" are 600 bytes).
func TestDispose_Forwarded(t *testing.T) {
	for _, comment := range []string{"ran sudo", strings.Repeat("a", 300), strings.Repeat("é", 300)} {
		b := &broker{status: http.StatusNoContent}
		e := reviewEnv(t, b, "broker")
		st, _, body := e.do(reviewer("Admin@Example.org", "admin"), http.MethodPost, sessionPath+"f1/disposition", map[string]any{"decision": "confirmed", "comment": comment})
		if st != http.StatusOK {
			t.Fatalf("a comment of %d characters, %d bytes: status %d %v", utf8.RuneCountInString(comment), len(comment), st, body)
		}
		if len(b.got) != 1 || b.got[0]["by"] != "admin@example.org" || b.got[0]["decision"] != "confirmed" || b.got[0]["comment"] != comment {
			t.Fatalf("broker got %v", b.got)
		}
		if b.auth[0] != "Bearer tok-1" || b.path[0] != "/internal/v1/sessions/shop/s1/findings/f1/disposition" {
			t.Fatalf("broker auth %q path %q", b.auth[0], b.path[0])
		}
	}
}

// TestDispose_AnotherOrganization: a reviewer of Organization acme (a member
// of the reviewer group) disposes a finding of acme's session, and is answered
// for a session of Organization other exactly as for a session that does not
// exist: 404 session-not-found, nothing forwarded to the broker.
func TestDispose_AnotherOrganization(t *testing.T) {
	b := &broker{status: http.StatusNoContent}
	e := reviewEnv(t, b, "broker")
	e.cache.set(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": "AccessSession",
		"metadata": map[string]any{"namespace": "north", "name": "s3", "uid": "u-3"},
		"spec":     map[string]any{"subject": map[string]any{"email": "dev@example.org"}},
		"status": map[string]any{"phase": "Closed", "review": map[string]any{"state": "pending", "findings": []any{
			map[string]any{"id": "f1", "ruleId": "r-sudo", "severity": "high", "offsetSeconds": int64(12), "clock": "session", "source": "rule"},
		}}},
	}})
	acme := &auth.Claims{Email: "orgadmin@example.org", Tier: auth.OrgScopedTier, Org: "acme", Groups: []string{"/sovereign-admins"}}
	body := map[string]any{"decision": "confirmed"}
	if st, _, got := e.do(acme, http.MethodPost, sessionPath+"f1/disposition", body); st != http.StatusOK || len(b.got) != 1 {
		t.Fatalf("acme's own session: status %d %v, broker got %v", st, got, b.got)
	}
	st, _, got := e.do(acme, http.MethodPost, "/sessions/north/s3/findings/f1/disposition", body)
	gst, _, gone := e.do(acme, http.MethodPost, "/sessions/north/s9/findings/f1/disposition", body)
	if st != http.StatusNotFound || got["error"] != "session-not-found" || st != gst || got["error"] != gone["error"] ||
		got["message"] != strings.Replace(fmt.Sprint(gone["message"]), "s9", "s3", 1) || len(b.got) != 1 {
		t.Fatalf("another Organization's session: status %d %v (none: %d %v), broker got %v", st, got, gst, gone, b.got)
	}
}

// TestHold: a hold suspends, in one commit, each grant of the subject (its
// email in any case) in the session's namespace that is neither suspended nor
// ended, with the reason review:<rule id>; a grant already suspended keeps its
// reason, and a grant ended, another subject's or another namespace's is not
// touched.
func TestHold(t *testing.T) {
	e := newEnv(t)
	e.grant("shop", "g1", pending("dev@example.org").approved("admin@example.org"))
	e.grant("shop", "g2", pending("dev@example.org").on("open"))
	e.grant("shop", "held", pending("dev@example.org").suspend())
	e.grant("shop", "done", pending("dev@example.org").ended())
	e.grant("shop", "someone", pending("someone@example.org"))
	e.grant("north", "far", pending("dev@example.org").on("vault"))
	rt := &Routes{Deps: func() (intent.Deps, error) { return e.d, e.dErr }, List: e.cache.list,
		Synced: func(string, string) bool { return e.sync }, Now: func() time.Time { return e.now }}
	ce, err := natsbus.NewCloudEvent(HoldSubject, "access-controller", "", map[string]any{"namespace": "shop", "session": "s1", "subject": "Dev@Example.org",
		"finding": map[string]any{"id": "f1", "ruleId": "r-sudo", "action": "hold"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(ce)
	if err != nil {
		t.Fatal(err)
	}
	before := len(e.git.Commits())
	if !rt.HandleHoldEvent(context.Background(), raw, slog.New(slog.DiscardHandler)) {
		t.Fatal("the hold was not acknowledged")
	}
	cs := e.git.Commits()
	if len(cs) != before+1 || len(cs[len(cs)-1].Paths) != 2 {
		t.Fatalf("commits %d after %d, want one of two files: %+v", len(cs), before, cs[before:])
	}
	for name, want := range map[string]any{"g1": "review:r-sudo", "g2": "review:r-sudo", "held": why, "done": nil, "someone": nil} {
		if got := spec1(t, e, pluralGrants, name)["suspendReason"]; got != want {
			t.Errorf("grant shop/%s: suspendReason %v, want %v", name, got, want)
		}
	}
	if f := e.file(pluralGrants, "north", "far"); f == nil || f["spec"].(map[string]any)["suspended"] != nil {
		t.Errorf("grant north/far: %v", f)
	}
}

// TestDispose_Refused holds a row for every refusal the disposition route
// names in the table of doc.go (TestRouteTable reads the code of each row).
func TestDispose_Refused(t *testing.T) {
	long := strings.Repeat("x", 301)
	for _, tc := range []struct {
		name   string
		who    *auth.Claims
		path   string // the session and the finding: s1/f1 is shop/s1, finding f1
		body   map[string]any
		broker int
		answer string
		url    string
		status int
		code   string
	}{
		{name: "own session", who: reviewer("dev@example.org", "developer"), path: "s1/f1", url: "broker", status: 403, code: "own-session"},
		{name: "not a reviewer", who: admin2, path: "s1/f1", url: "broker", status: 403, code: "not-reviewer"},
		{name: "decision", path: "s1/f1", body: map[string]any{"decision": "maybe"}, url: "broker", status: 422, code: "decision-invalid"},
		{name: "comment", path: "s1/f1", body: map[string]any{"decision": "dismissed", "comment": long}, url: "broker", status: 422, code: "comment-invalid"},
		{name: "comment of 301 non-ASCII characters", path: "s1/f1", body: map[string]any{"decision": "dismissed", "comment": strings.Repeat("é", 301)}, url: "broker", status: 422, code: "comment-invalid"},
		{name: "no session", path: "gone/f1", url: "broker", status: 404, code: "session-not-found"},
		{name: "no finding", path: "s1/f9", url: "broker", status: 404, code: "finding-not-found"},
		{name: "a session not reviewed yet", path: "s2/f1", url: "broker", status: 404, code: "finding-not-found"},
		{name: "disposed", path: "s1/f2", url: "broker", status: 409, code: "disposed"},
		{name: "broker disposed", path: "s1/f1", broker: 409, answer: `{"error":"disposed"}`, url: "broker", status: 409, code: "disposed"},
		{name: "broker own session", path: "s1/f1", broker: 403, answer: `{"error":"own-session"}`, url: "broker", status: 403, code: "own-session"},
		{name: "broker not a disposer", path: "s1/f1", broker: 403, answer: `{"error":"not-disposer"}`, url: "broker", status: 403, code: "not-reviewer"},
		{name: "broker fails", path: "s1/f1", broker: 500, url: "broker", status: 503, code: "broker-unavailable"},
		{name: "no broker", path: "s1/f1", status: 503, code: "broker-unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &broker{status: tc.broker, answer: tc.answer}
			e := reviewEnv(t, b, tc.url)
			who, body := tc.who, tc.body
			if who == nil {
				who = reviewer("admin@example.org", "admin")
			}
			if body == nil {
				body = map[string]any{"decision": "confirmed"}
			}
			session, finding, _ := strings.Cut(tc.path, "/")
			st, _, got := e.do(who, http.MethodPost, "/sessions/shop/"+session+"/findings/"+finding+"/disposition", body)
			if st != tc.status || got["error"] != tc.code {
				t.Fatalf("status %d %v, want %d %s", st, got, tc.status, tc.code)
			}
			if tc.broker == 0 && len(b.got) != 0 {
				t.Fatalf("a refused disposition reached the broker: %v", b.got)
			}
		})
	}
}
