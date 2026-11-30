package intent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const (
	probeFQDN = "t1.omani.works"
	probePath = "clusters/t1.omani.works/intent/intent-root.yaml"
)

var probeRepo = gitwrite.Repo{Owner: "openova", Name: "sovereign-regions", Branch: "main"}

// probePlaceholder is the placeholder the organization-controller commits
// (intentroot.Manifest), written out by hand.
const probePlaceholder = `apiVersion: v1
kind: ConfigMap
metadata:
  annotations:
    catalyst.openova.io/change-id: 01JCDZ7K9M3Q4T5V6W7X8Y9Z0A
  labels:
    app.kubernetes.io/managed-by: flux
  name: intent-root
  namespace: flux-system
`

// probeWant is the placeholder after a probe whose change id is ID.
const probeWant = `apiVersion: v1
kind: ConfigMap
metadata:
  annotations:
    catalyst.openova.io/change-id: ID
  labels:
    app.kubernetes.io/managed-by: flux
    catalyst.openova.io/probe: ID
  name: intent-root
  namespace: flux-system
`

var changeIDPattern = regexp.MustCompile(`^[0-9A-Z]{26}$`)

func owner() *auth.Claims {
	return &auth.Claims{Email: "owner@example.org", PreferredName: "Owner One", Tier: "owner"}
}

// clock returns the given times in order, then the last one.
func clock(ts ...time.Time) func() time.Time {
	i := 0
	return func() time.Time {
		t := ts[i]
		if i < len(ts)-1 {
			i++
		}
		return t
	}
}

func probeCall(t *testing.T, p *Probe, c *auth.Claims) (*httptest.ResponseRecorder, map[string]string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sovereigns/s1/intent/probe", nil)
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c))
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	body := map[string]string{}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec, body
}

// TestProbeCommitsTheLabel: the owner's probe commits one change of the
// placeholder, the label and the change-id annotation set to a new change
// id, and answers 200 with that commit and the clock before and after it.
func TestProbeCommitsTheLabel(t *testing.T) {
	w := fake.New()
	defer w.Close()
	w.Put(probeRepo, probePath, []byte(probePlaceholder))
	t1 := time.Date(2026, 11, 30, 10, 0, 0, 100, time.UTC)
	t2 := time.Date(2026, 11, 30, 10, 0, 1, 200, time.UTC)
	p := &Probe{Git: w, Repo: probeRepo, FQDN: probeFQDN, Now: clock(t1, t2)}

	rec, body := probeCall(t, p, owner())
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s, want 200", rec.Code, rec.Body.String())
	}
	commits := w.Commits()
	if len(commits) != 1 {
		t.Fatalf("%d commits, want 1", len(commits))
	}
	c := commits[0]
	id := body["changeId"]
	if !changeIDPattern.MatchString(id) {
		t.Fatalf("changeId %q is not a change identifier", id)
	}
	if body["commit"] != c.SHA || body["path"] != probePath {
		t.Errorf("answer commit %q path %q, want %q and %q", body["commit"], body["path"], c.SHA, probePath)
	}
	if body["committedAt"] != "2026-11-30T10:00:00.0000001Z" || body["answeredAt"] != "2026-11-30T10:00:01.0000002Z" {
		t.Errorf("answer committedAt %q answeredAt %q, want the clock before and after the commit", body["committedAt"], body["answeredAt"])
	}
	if strings.Join(c.Paths, ",") != probePath || c.Author.Email != "owner@example.org" || c.Author.Name != "Owner One" || c.Repo.Name != "sovereign-regions" {
		t.Errorf("commit paths %v author %+v repo %+v; want the placeholder, the owner, the fleet repository", c.Paths, c.Author, c.Repo)
	}
	if !strings.HasPrefix(c.Message, probeSummary) {
		t.Errorf("commit message %q, want the summary %q", c.Message, probeSummary)
	}
	got, _, err := w.Read(context.Background(), gitwrite.FleetIntent(probeFQDN), probeRepo, probePath)
	if err != nil {
		t.Fatalf("read the placeholder back: %v", err)
	}
	if want := strings.ReplaceAll(probeWant, "ID", id); string(got) != want {
		t.Errorf("placeholder after the probe:\n%s\nwant:\n%s", got, want)
	}

	// A second probe makes a second commit with another change id.
	rec2, body2 := probeCall(t, p, owner())
	if rec2.Code != http.StatusOK || len(w.Commits()) != 2 || body2["changeId"] == id || body2["commit"] == c.SHA {
		t.Errorf("second probe: status %d, %d commits, change id %q (first %q), commit %q (first %q); want 200, 2, both new",
			rec2.Code, len(w.Commits()), body2["changeId"], id, body2["commit"], c.SHA)
	}
}

// TestProbeOwnerOnly: only the owner (tier owner or role catalyst-owner,
// never an Organization-scoped session) may probe; nothing is committed
// for a refused call.
func TestProbeOwnerOnly(t *testing.T) {
	for _, c := range []struct {
		name   string
		claims *auth.Claims
		want   int
	}{
		{"no session", nil, http.StatusUnauthorized},
		{"no e-mail", &auth.Claims{Tier: "owner"}, http.StatusUnauthorized},
		{"admin", &auth.Claims{Email: "a@example.org", Tier: "admin"}, http.StatusForbidden},
		{"Organization-scoped with the owner role", &auth.Claims{Email: "o@example.org", Tier: auth.OrgScopedTier, RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}}}, http.StatusForbidden},
		{"role catalyst-owner", &auth.Claims{Email: "r@example.org", Tier: "viewer", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}}}, http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := fake.New()
			defer w.Close()
			w.Put(probeRepo, probePath, []byte(probePlaceholder))
			rec, _ := probeCall(t, &Probe{Git: w, Repo: probeRepo, FQDN: probeFQDN}, c.claims)
			if rec.Code != c.want {
				t.Fatalf("status %d %s, want %d", rec.Code, rec.Body.String(), c.want)
			}
			if want := map[bool]int{true: 1, false: 0}[c.want == http.StatusOK]; len(w.Commits()) != want {
				t.Errorf("%d commits, want %d", len(w.Commits()), want)
			}
		})
	}
}

// conflictWriter answers every commit with a conflict, as when another
// writer changed the placeholder between the read and the commit.
type conflictWriter struct{ *fake.Writer }

func (conflictWriter) Commit(context.Context, gitwrite.Change) (gitwrite.Result, error) {
	return gitwrite.Result{}, &gitwrite.ConflictError{Path: probePath, Want: "a", Current: "b"}
}

// TestProbeRefuses: no commit library, no placeholder and a conflict are
// refused with their own status and code, and nothing is committed.
func TestProbeRefuses(t *testing.T) {
	w := fake.New()
	defer w.Close()
	rec, body := probeCall(t, &Probe{Repo: probeRepo, FQDN: probeFQDN}, owner())
	if rec.Code != http.StatusServiceUnavailable || body["error"] != "git-unavailable" {
		t.Errorf("no commit library: %d %v, want 503 git-unavailable", rec.Code, body)
	}
	rec, body = probeCall(t, &Probe{Git: w, Repo: probeRepo, FQDN: probeFQDN}, owner())
	if rec.Code != http.StatusConflict || body["error"] != "placeholder-missing" {
		t.Errorf("no placeholder: %d %v, want 409 placeholder-missing", rec.Code, body)
	}
	w.Put(probeRepo, probePath, []byte(probePlaceholder))
	rec, body = probeCall(t, &Probe{Git: conflictWriter{w}, Repo: probeRepo, FQDN: probeFQDN}, owner())
	if rec.Code != http.StatusConflict || body["error"] != "conflict" {
		t.Errorf("conflict: %d %v, want 409 conflict", rec.Code, body)
	}
	if len(w.Commits()) != 0 {
		t.Errorf("%d commits, want none", len(w.Commits()))
	}
}
