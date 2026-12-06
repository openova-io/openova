package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// remediationAPI answers the routes check CMP-G12 reads, as catalyst-api
// does for one remediation request: its state is derived on every read from
// the seed and the clock, never stored. A fault makes one answer wrong.
type remediationAPI struct {
	sync.Mutex
	fault    string
	seed     bool // the seed is in the region
	ns       string
	listed   bool // the regions applied the commit of the request
	due      time.Time
	resolved bool // resolved by hand
	waived   int
	frames   chan string
	writes   []string // the writes, "<session> <path> <status>"
}

const remediationName = "cd-0000000001"

func (a *remediationAPI) frame() { a.frames <- `{"type":"score"}` }

// stateLocked is the state of the request, the table of RemediationState.
func (a *remediationAPI) stateLocked() string {
	switch {
	case a.fault == "never-resolved" && !a.resolved:
	case a.resolved, !a.seed:
		return "resolved"
	}
	if a.fault == "never-overdue" || time.Now().Before(a.due) {
		return "open"
	}
	return "overdue"
}

func (a *remediationAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if strings.HasSuffix(path, "/stream") {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": connected\n\n")
		for {
			w.(http.Flusher).Flush()
			select {
			case text := <-a.frames:
				_, _ = fmt.Fprintf(w, "event: score\ndata: %s\n\n", text)
			case <-r.Context().Done():
				return
			}
		}
	}
	a.Lock()
	defer a.Unlock()
	session := ""
	if c, err := r.Cookie("catalyst_session"); err == nil {
		session = c.Value
	}
	answer := func(status int, etag string, body any) {
		if r.Method == http.MethodPost {
			a.writes = append(a.writes, fmt.Sprintf("%s %s %d", session, path[strings.LastIndex(path, "/")+1:], status))
		}
		if etag != "" {
			w.Header().Set("ETag", `"`+etag+`"`)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	refuse := func(status int, code, message string) {
		answer(status, "", map[string]any{"error": code, "message": message})
	}
	switch {
	case strings.HasSuffix(path, "/auth/test-session"):
		if r.URL.Query().Get("tier") != "viewer" {
			refuse(http.StatusBadRequest, "invalid-parameter", "tier")
			return
		}
		answer(http.StatusOK, "", map[string]string{"token": "viewer"})
	case strings.HasSuffix(path, "/posture"):
		answer(http.StatusOK, "", map[string]string{"cluster": "c1"})
	case strings.Contains(path, "/subjects/c1/"):
		if !a.seed || !strings.HasSuffix(path, "/"+a.ns+"/Deployment/cmp-bad") {
			refuse(http.StatusNotFound, "not-found", "no subject")
			return
		}
		result := "fail"
		if a.fault == "changes-result" && a.listed {
			result = "waived"
		}
		answer(http.StatusOK, "", map[string]any{"subject": map[string]any{}, "findings": []map[string]string{{"check": decisionsCheck, "result": result}}})
	case strings.HasSuffix(path, "/checks"):
		answer(http.StatusOK, "", map[string]any{"items": []map[string]any{{"id": decisionsCheck, "counts": map[string]int{"waived": a.waived}}}})
	case strings.HasSuffix(path, "/decisions") && r.Method == http.MethodGet:
		items := []map[string]any{{"name": "cd-other", "state": "active", "target": map[string]string{"namespace": "elsewhere"}}}
		if a.listed {
			items = append(items, map[string]any{"name": remediationName, "state": a.stateLocked(), "target": map[string]string{"namespace": a.ns}})
		}
		answer(http.StatusOK, "", map[string]any{"items": items})
	case strings.HasSuffix(path, "/decisions"):
		var in struct {
			Decision string `json:"decision"`
			Target   struct {
				Namespace string `json:"namespace"`
			} `json:"target"`
			Reason struct {
				Code string `json:"code"`
			} `json:"reason"`
			DueAt *time.Time `json:"dueAt"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		now := time.Now().UTC().Truncate(time.Second)
		switch {
		case in.Decision != "remediate" || in.Reason.Code != "remediation":
			refuse(http.StatusBadRequest, "invalid-parameter", "decision is waive or remediate")
		case session == "viewer" && a.fault != "viewer-admitted":
			refuse(http.StatusForbidden, "not-requester", "a fix is requested by a sovereign-admin of tier admin or owner, or by an Organization admin inside its own Organization")
		case in.DueAt == nil && a.fault != "no-due-admitted":
			refuse(http.StatusBadRequest, "invalid-parameter", "a remediation request needs dueAt, the day the fix is due")
		case in.DueAt != nil && !in.DueAt.After(now):
			refuse(http.StatusBadRequest, "invalid-parameter", "dueAt is later than now ("+now.Format(time.RFC3339)+" on the server's clock, UTC)")
		default:
			a.listed = in.Target.Namespace == a.ns && a.fault != "never-listed"
			if in.DueAt != nil {
				a.due = *in.DueAt
			}
			answer(http.StatusAccepted, "blob-request", map[string]any{"targets": []map[string]string{
				{"name": remediationName, "path": "clusters/c1/policy/decisions/" + remediationName + ".yaml"},
				{"name": remediationName, "path": "clusters/c2/policy/decisions/" + remediationName + ".yaml"}}})
			a.frame()
			time.AfterFunc(time.Until(a.due), a.frame) // the change frame Expiry sends at dueAt
		}
	case strings.HasSuffix(path, "/decisions/"+remediationName+"/revocation"):
		var in struct {
			Note string `json:"note"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if len([]rune(strings.TrimSpace(in.Note))) < 20 {
			refuse(http.StatusBadRequest, "invalid-parameter", "the reason a remediation request is resolved by hand has 20 to 500 characters")
			return
		}
		a.resolved = a.fault != "hand-ignored"
		answer(http.StatusAccepted, "blob-resolved", map[string]string{"name": remediationName})
		a.frame()
	default:
		refuse(http.StatusNotFound, "not-found", path)
	}
}

// remediationRun runs the check against the fake the way the runner does and
// returns its steps as "<id> <status>", with the kubectl calls.
func remediationRun(t *testing.T, a *remediationAPI) (CheckResult, []string, []string) {
	t.Helper()
	srv := httptest.NewServer(a)
	defer srv.Close()
	var calls []string
	kubectl := func(_ kube.Region, _ context.Context, stdin io.Reader, args ...string) ([]byte, error) {
		line := strings.Join(args, " ")
		if len(args) > 2 && args[2] == "exec" { // the removal by commit: its paths and blob
			var in struct {
				Files   []struct{ Operation, Path, SHA string } `json:"files"`
				Message string                                  `json:"message"`
			}
			b, _ := io.ReadAll(stdin)
			_ = json.Unmarshal(b, &in)
			line = fmt.Sprintf("exec catalyst-api: %v %q", in.Files, in.Message)
		}
		calls = append(calls, line)
		a.Lock()
		defer a.Unlock()
		switch {
		case len(args) > 2 && args[2] == "get":
			return []byte("registry.example/kyverno:v1\n"), nil
		case len(args) > 2 && args[2] == "apply":
			a.seed, a.ns = true, args[1]
			a.frame()
		case len(args) > 3 && args[2] == "delete" && args[3] == "deployment":
			a.seed = a.fault == "seed-stays"
			a.frame()
		case len(args) > 2 && args[2] == "exec":
			return []byte("201"), nil
		}
		return nil, nil
	}
	cc := &CheckContext{API: api.New(srv.URL, "session-a"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	// dueAt is truncated to the second: the request is open for 1 to 2 seconds.
	c := remediationCheckT{kubectl: kubectl, wait: 2 * time.Second, due: 2 * time.Second}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
	steps := []string{}
	for _, s := range r.run.Steps {
		steps = append(steps, s.ID+" "+s.Status)
	}
	return r.run.Checks[0], steps, calls
}

func TestRemediationCheck(t *testing.T) {
	passed := func(n ...int) []string {
		out := []string{}
		for _, i := range n {
			out = append(out, fmt.Sprintf("CMP-G12.%d %s", i, Pass))
		}
		return out
	}
	with := func(steps []string, n int) []string { return append(steps, fmt.Sprintf("CMP-G12.%d %s", n, Fail)) }
	cleanup := []string{"CMP-G12.12 " + Pass, "CMP-G12.13 " + Pass}
	// The writes of a whole run: the viewer minted, three refusals, the
	// request, its resolution by hand.
	all := []string{"session-a test-session 200", "session-a decisions 400", "session-a decisions 400", "viewer decisions 403", "session-a decisions 202", "session-a revocation 202"}
	for _, tc := range []struct {
		fault  string
		steps  []string
		reason string
		blob   string   // the blob the removal names
		writes []string // the POSTs the fake answered, "<session> <route> <status>"
	}{
		{"", append(passed(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11), cleanup...), "", "blob-resolved", all},
		// A request the API should have refused is removed as well.
		{"no-due-admitted", append(with(passed(1, 2), 3), cleanup...), "want 400 invalid-parameter", "blob-request", []string{all[0], "session-a decisions 202"}},
		{"viewer-admitted", append(with(passed(1, 2, 3, 4), 5), cleanup...), "want 403 not-requester", "blob-request", append(all[:3:3], "viewer decisions 202")},
		{"never-listed", append(with(passed(1, 2, 3, 4, 5, 6), 7), cleanup...), "the request is not listed yet", "blob-request", all[:5]},
		{"changes-result", append(with(passed(1, 2, 3, 4, 5, 6), 7), cleanup...), "a remediation request changes no result", "blob-request", all[:5]},
		{"never-overdue", append(with(passed(1, 2, 3, 4, 5, 6, 7), 8), cleanup...), `the request is "open"`, "blob-request", all[:5]},
		{"seed-stays", append(with(passed(1, 2, 3, 4, 5, 6, 7, 8), 9), cleanup...), `the request is "overdue"`, "blob-request", all[:5]},
		{"never-resolved", append(with(passed(1, 2, 3, 4, 5, 6, 7, 8), 9), cleanup...), `the request is "overdue" and the seed's`, "blob-request", all[:5]},
		{"hand-ignored", append(with(passed(1, 2, 3, 4, 5, 6, 7, 8, 9, 10), 11), cleanup...), `the request is "overdue"`, "blob-resolved", all},
	} {
		t.Run("fault="+tc.fault, func(t *testing.T) {
			a := &remediationAPI{fault: tc.fault, waived: 4, frames: make(chan string, 64)}
			res, steps, calls := remediationRun(t, a)
			if (tc.reason == "") != (res.Status == Pass) || !strings.Contains(res.Reason, tc.reason) {
				t.Errorf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, tc.reason)
			}
			if !reflect.DeepEqual(steps, tc.steps) {
				t.Errorf("steps %q, want %q", steps, tc.steps)
			}
			// What the check created is removed whatever step failed: the
			// namespace, and the decision file of every region in one commit.
			ns := a.ns
			if len(calls) > 1 {
				ns = strings.TrimPrefix(calls[1], "create namespace ")
			}
			removal := fmt.Sprintf("exec catalyst-api: [{delete clusters/c1/policy/decisions/%s.yaml %s} {delete clusters/c2/policy/decisions/%s.yaml %s}] %q", remediationName, tc.blob, remediationName, tc.blob,
				"Remove remediation request "+remediationName+" of gate check CMP-G12\n\nDecision: "+remediationName)
			if n := len(calls); n < 2 || calls[n-2] != "delete namespace "+ns+" --wait=false --ignore-not-found" || calls[n-1] != removal {
				t.Errorf("kubectl calls %q, want the last two: the namespace %s deleted, then %s", calls, ns, removal)
			}
			if !reflect.DeepEqual(a.writes, tc.writes) {
				t.Errorf("writes %q, want %q", a.writes, tc.writes)
			}
		})
	}
}

// TestRemediationWrittenOnce: a path two accepted writes name is removed once,
// with the blob of the later write; a write not accepted is not kept. A commit
// that deletes one path twice is refused by the Git host, so nothing would be
// removed.
func TestRemediationWrittenOnce(t *testing.T) {
	f := &written{blob: map[string]string{}, paths: map[string][]string{}}
	answer := func(paths ...string) map[string]any {
		targets := []any{}
		for _, p := range paths {
			targets = append(targets, map[string]any{"name": remediationName, "path": p})
		}
		return map[string]any{"targets": targets}
	}
	if n := f.keep(http.StatusBadRequest, answer("a.yaml"), "blob-0"); n != "" || len(f.order) != 0 {
		t.Fatalf("a refused write is kept: %q %v", n, f.order)
	}
	f.keep(http.StatusAccepted, answer("a.yaml", "b.yaml"), "blob-1")
	if n := f.keep(http.StatusAccepted, answer("a.yaml"), "blob-2"); n != remediationName {
		t.Fatalf("the accepted write names %q, want %s", n, remediationName)
	}
	want := written{blob: map[string]string{"a.yaml": "blob-2", "b.yaml": "blob-1"}, paths: map[string][]string{remediationName: {"a.yaml", "b.yaml"}},
		order: []string{"a.yaml", "b.yaml"}, names: []string{remediationName}}
	if !reflect.DeepEqual(*f, want) {
		t.Fatalf("kept %+v, want %+v", *f, want)
	}
}

func TestRemediationCheckRemovesNothingItDidNotCreate(t *testing.T) {
	// The posture names no cluster: step 1 fails before the namespace is
	// created, and no deferred step runs.
	a := &remediationAPI{frames: make(chan string, 8)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/posture") {
			_, _ = io.WriteString(w, `{"cluster": ""}`)
			return
		}
		a.ServeHTTP(w, r)
	}))
	defer srv.Close()
	var calls []string
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		return nil, nil
	}
	cc := &CheckContext{API: api.New(srv.URL, "session-a"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}}}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	c := remediationCheckT{kubectl: kubectl, wait: time.Second, due: time.Second}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateExpectedFail)}}, []Check{c}, cc, true)
	if len(r.run.Steps) != 1 || r.run.Steps[0].Status != Fail || len(calls) != 0 {
		t.Fatalf("steps %v and kubectl calls %q, want step 1 failed and no call", r.run.Steps, calls)
	}
}
