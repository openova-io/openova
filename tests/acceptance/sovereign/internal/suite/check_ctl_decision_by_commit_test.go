package suite

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The commits the fake API answers: the first decision's, then the second's.
var decisionSHAs = []string{strings.Repeat("a", 40), strings.Repeat("b", 40)}

// decisionAPI answers the internal routes as catalyst-api does after CTL-190:
// a decision sent with the token of chargeback/chargeback commits, and the
// answer names the commit. It records every decision it was sent.
type decisionAPI struct {
	mu        sync.Mutex
	calls     []string
	decisions []map[string]any
	suspended bool
	noop      bool // every decision answers noop and no commit
}

func (f *decisionAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/api/v1/internal/organizations/acme/") || r.Header.Get("Authorization") != "Bearer h.p.s" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	body := map[string]any{}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.decisions = append(f.decisions, body)
	f.suspended = strings.HasSuffix(r.URL.Path, "/suspend")
	sha := decisionSHAs[min(len(f.decisions), 2)-1]
	if f.noop {
		sha = ""
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"slug": "acme", "suspended": f.suspended, "changeId": "C1", "commit": sha, "noop": f.noop})
}

// decisionIDOf is the decisionId of the decision that made commit sha; "" when none did.
func (f *decisionAPI) decisionIDOf(sha string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, s := range decisionSHAs {
		if s == sha && i < len(f.decisions) {
			id, _ := f.decisions[i]["decisionId"].(string)
			return id
		}
	}
	return ""
}

// decisionKubectl plays kubectl for journey J10: the token, the
// Organization, the commits in Git (each carries the Decision-Id of the
// decision that made it unless noTrailer) and the Kustomizations, which
// follow the API's state unless stuck.
type decisionKubectl struct {
	mu        sync.Mutex
	calls     []string
	api       *decisionAPI
	before    string // spec.suspended of the Organization before the journey
	noTrailer bool
	stuck     bool
}

func (k *decisionKubectl) run(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	line := strings.Join(args, " ")
	k.calls = append(k.calls, r.ID+": "+line)
	switch {
	case strings.Contains(line, "create token chargeback"):
		return []byte("h.p.s\n"), nil
	case strings.HasPrefix(line, "get organization acme"):
		return []byte(k.before), nil
	case strings.Contains(line, "exec deploy/catalyst-api"):
		_, sha, _ := strings.Cut(line, "/git/commits/")
		sha = strings.TrimSuffix(sha, `"`)
		msg := "Apply decision to Organization acme\n\nChange-Id: X\nRequested-By: robot\nRequested-Via: event"
		if !k.noTrailer {
			msg += "\nDecision-Id: " + k.api.decisionIDOf(sha)
		}
		return json.Marshal(map[string]any{"sha": sha, "commit": map[string]any{"message": msg}})
	case strings.Contains(line, "get kustomizations -l openova.io/organization=acme"):
		f := k.api
		f.mu.Lock()
		state := map[bool]string{true: "true"}[f.suspended && !k.stuck]
		f.mu.Unlock()
		return []byte("catalyst-tenant-acme-vcluster=" + state + "\ncatalyst-tenant-acme-apps=" + state + "\n"), nil
	}
	return nil, nil
}

// decisionNow is the clock of the journey in the tests.
var decisionNow = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func runDecisionByCommit(t *testing.T, f *decisionAPI, k *decisionKubectl, prior ...*Step) *runner {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	k.api = f
	c := decisionByCommitCheck{kubectl: k.run, waits: decisionWaits{park: 200 * time.Millisecond, every: 10 * time.Millisecond}, now: func() time.Time { return decisionNow }}
	return runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, "session-value"), Deploy: &DeploymentInfo{ID: "dep-1"}}, prior...)
}

func TestDecisionByCommitPassesWhenBothDecisionsAreCommitsThatParkAndReleaseTheOrganization(t *testing.T) {
	f, k := &decisionAPI{}, &decisionKubectl{before: "false"}
	r := runDecisionByCommit(t, f, k, j1Create())
	if got := stepStatuses(r, decisionByCommitID); strings.Join(got, ",") != "CTL-G06.1 PASS,CTL-G06.2 PASS,CTL-G06.3 PASS,CTL-G06.4 PASS,CTL-G06.5 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	if len(f.decisions) != 2 {
		t.Fatalf("decisions %v; want the suspend and the resume", f.decisions)
	}
	s, rs := f.decisions[0], f.decisions[1]
	sid, _ := s["decisionId"].(string)
	rid, _ := rs["decisionId"].(string)
	sseq, _ := s["sequence"].(float64)
	rseq, _ := rs["sequence"].(float64)
	if !strings.HasPrefix(sid, "ctl-g06-20261203t100000z-") || !strings.HasSuffix(sid, "-suspend") || !strings.HasSuffix(rid, "-resume") ||
		strings.TrimSuffix(sid, "-suspend") != strings.TrimSuffix(rid, "-resume") || sseq != float64(decisionNow.UnixMilli()) || rseq != sseq+1 {
		t.Fatalf("decisions %v; want ctl-g06-<run>-suspend at the run's time in Unix milliseconds, then ctl-g06-<run>-resume one above it", f.decisions)
	}
	calls := joined(f.calls)
	for _, want := range []string{"POST /api/v1/internal/organizations/acme/suspend Bearer h.p.s", "POST /api/v1/internal/organizations/acme/resume Bearer h.p.s"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("API calls lack %q:\n%s", want, calls)
		}
	}
	kc := joined(k.calls)
	for _, want := range []string{"region-a: -n chargeback create token chargeback --audience=catalyst-organizations --duration=10m",
		"/api/v1/repos/openova/sovereign-regions/git/commits/" + decisionSHAs[0], "/api/v1/repos/openova/sovereign-regions/git/commits/" + decisionSHAs[1],
		"region-a: -n flux-system get kustomizations -l openova.io/organization=acme"} {
		if !strings.Contains(kc, want) {
			t.Fatalf("kubectl calls lack %q:\n%s", want, kc)
		}
	}
}

// A commit without the trailer fails its step; the end still resumes the
// Organization the journey suspended.
func TestDecisionByCommitFailsWhenTheCommitCarriesNoDecisionID(t *testing.T) {
	f, k := &decisionAPI{}, &decisionKubectl{noTrailer: true}
	r := runDecisionByCommit(t, f, k, j1Create())
	failed := failedSteps(r)
	if len(failed) != 2 || !strings.Contains(failed[0], "carries no trailer Decision-Id: ctl-g06-") || !strings.Contains(failed[0], decisionSHAs[0]) {
		t.Fatalf("failures %v; want step 2 naming the commit without the trailer, then the end's resume", failed)
	}
	if got := stepStatuses(r, decisionByCommitID); strings.Join(got, ",") != "CTL-G06.1 PASS,CTL-G06.2 FAIL,CTL-G06.6 FAIL" || f.suspended {
		t.Fatalf("steps %v, suspended %v; want the Organization resumed by the end", got, f.suspended)
	}
}

// Kustomizations that do not follow the decision fail step 3, and the end
// resumes the Organization.
func TestDecisionByCommitFailsWhenTheKustomizationsAreNotParked(t *testing.T) {
	f, k := &decisionAPI{}, &decisionKubectl{stuck: true}
	r := runDecisionByCommit(t, f, k, j1Create())
	if got := stepStatuses(r, decisionByCommitID); strings.Join(got, ",") != "CTL-G06.1 PASS,CTL-G06.2 PASS,CTL-G06.3 FAIL,CTL-G06.6 PASS" {
		t.Fatalf("steps %v, failures %v", got, failedSteps(r))
	}
	if failed := failedSteps(r); !strings.Contains(failed[0], "catalyst-tenant-acme-vcluster=, catalyst-tenant-acme-apps=") || f.suspended {
		t.Fatalf("failures %v, suspended %v; want step 3 naming the Kustomizations and the Organization resumed", failed, f.suspended)
	}
}

// A decision answered without a commit is not a commit.
func TestDecisionByCommitFailsWhenTheRouteMakesNoCommit(t *testing.T) {
	f, k := &decisionAPI{noop: true}, &decisionKubectl{}
	r := runDecisionByCommit(t, f, k, j1Create())
	if failed := failedSteps(r); len(failed) == 0 || !strings.Contains(failed[0], `answered commit "" and noop true: the decision made no commit`) {
		t.Fatalf("failures %v; want step 2 refusing an answer without a commit", failed)
	}
	if strings.Contains(joined(k.calls), "/git/commits/") {
		t.Fatalf("the check read a commit the route did not name:\n%s", joined(k.calls))
	}
}

// An Organization suspended before the journey is not touched, and without
// step J1.1 the journey has no Organization: neither sends a decision.
func TestDecisionByCommitTouchesNoOrganizationItMayNotRelease(t *testing.T) {
	f, k := &decisionAPI{}, &decisionKubectl{before: "true"}
	r := runDecisionByCommit(t, f, k, j1Create())
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "suspended before the journey") || len(f.calls) != 0 {
		t.Fatalf("failures %v, API calls %v; want step 1 failed and no decision", failed, f.calls)
	}
	f, k = &decisionAPI{}, &decisionKubectl{}
	r = runDecisionByCommit(t, f, k)
	if failed := failedSteps(r); len(failed) != 1 || !strings.Contains(failed[0], "step J1.1") || len(f.calls) != 0 || len(k.calls) != 0 {
		t.Fatalf("failures %v, calls %v %v; want the check refused before any call", failed, f.calls, k.calls)
	}
}
