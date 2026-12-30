package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// suspendWorld is the engine, the fleet repository and the Kustomizations of
// one Organization as BSS-G08 sees them.
type suspendWorld struct {
	mu           sync.Mutex
	before       string // spec.suspended of the Organization before the check
	orgErr       bool   // the onboarding fails
	codes        map[string]int
	noDecision   bool            // the engine answers 200 and records no decision
	noTrailer    map[string]bool // decision id → its commit carries no Decision-Id
	stuck        map[string]bool // decision id → the Kustomizations never follow it
	neverApplied map[string]bool // decision id → the engine never sees it applied
	decisions    []engineDecision
	suspended    bool // what the engine decided last
	parked       bool // what the Kustomizations show: spec.suspend true
	posts        []string
}

func newSuspendWorld() *suspendWorld {
	return &suspendWorld{codes: map[string]int{}, decisions: []engineDecision{
		{ID: "01OLD1", OrgSlug: "acme", Sequence: 1, Decision: "suspend"},
		{ID: "01OLD2", OrgSlug: "acme", Sequence: 2, Decision: "resume"},
	}}
}

func (w *suspendWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	answer := func(code int, body string) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		_, _ = io.WriteString(rw, body)
	}
	if r.Header.Get("X-Forwarded-Email") != "owner@sov.test" {
		answer(http.StatusUnauthorized, `{"error":"no identity"}`)
		return
	}
	switch key := r.Method + " " + r.URL.Path; key {
	case "GET /api/v1/me":
		answer(200, `{"email":"owner@sov.test","scopes":["sovereign"]}`)
	case "GET /api/v1/customers":
		answer(200, `{"customers":[{"id":"c0","org_slug":null},{"id":"cu1","org_slug":"acme"}]}`)
	case "POST /api/v1/customers/cu1/suspend", "POST /api/v1/customers/cu1/resume":
		action := key[strings.LastIndex(key, "/")+1:]
		w.posts = append(w.posts, action)
		if code := w.codes[action]; code != 0 {
			answer(code, `{"error":"refused"}`)
			return
		}
		if !w.noDecision {
			n := int64(len(w.decisions) + 1)
			id := fmt.Sprintf("01D%d", n)
			w.decisions = append(w.decisions, engineDecision{ID: id, OrgSlug: "acme", Sequence: n, Decision: action})
			w.suspended = action == "suspend"
			if !w.stuck[id] {
				w.parked = w.suspended
			}
		}
		answer(200, fmt.Sprintf(`{"id":%d,"customer_id":"cu1","action":%q,"ok":true}`, len(w.posts), action))
	case "GET /api/v1/customers/cu1/suspensions":
		list := []engineDecision{}
		for i := len(w.decisions) - 1; i >= 0; i-- {
			d := w.decisions[i]
			if !w.neverApplied[d.ID] && !w.stuck[d.ID] {
				at := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)
				d.AppliedAt = &at
			}
			list = append(list, d)
		}
		b, _ := json.Marshal(map[string]any{"suspensions": []any{}, "decisions": list})
		answer(200, string(b))
	default:
		answer(http.StatusNotFound, `{"error":"no route `+key+`"}`)
	}
}

func (w *suspendWorld) kubectl(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := strings.Join(args, " ")
	switch {
	case strings.Contains(a, "get deploy chargeback"):
		return []byte("owner@sov.test,other@sov.test"), nil
	case a == "get organization acme -o jsonpath={.spec.suspended}":
		return []byte(w.before), nil
	case strings.HasPrefix(a, "-n catalyst-system exec deploy/catalyst-api -- sh -c ") &&
		strings.Contains(a, `"$CATALYST_GITEA_URL/api/v1/repos/openova/sovereign-regions/commits?sha=main&path=clusters/$SOVEREIGN_FQDN/intent/organizations/acme.yaml&limit=10&stat=false"`):
		type commit struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message string `json:"message"`
			} `json:"commit"`
		}
		list := []commit{}
		for i := len(w.decisions) - 1; i >= 0; i-- {
			c := commit{SHA: fmt.Sprintf("sha%d", i)}
			c.Commit.Message = fmt.Sprintf("Apply %s to Organization acme\n", w.decisions[i].Decision)
			if !w.noTrailer[w.decisions[i].ID] {
				c.Commit.Message += "\nDecision-Id: " + w.decisions[i].ID + "\n"
			}
			list = append(list, c)
		}
		return json.Marshal(list)
	case a == `-n flux-system get kustomizations -l openova.io/organization=acme -o jsonpath={range .items[*]}{.metadata.name}={.spec.suspend}{"\n"}{end}`:
		if w.parked {
			return []byte("acme-apps=true\nacme-base=true\n"), nil
		}
		return []byte("acme-apps=\nacme-base=false\n"), nil
	}
	return nil, fmt.Errorf("unexpected kubectl %v", args)
}

func (w *suspendWorld) run(t *testing.T) (CheckResult, *runner) {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	c := suspendResumeCheck{
		kubectl: w.kubectl,
		forward: func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
			if ns != "chargeback" || svc != "chargeback" || port != 8080 {
				return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
			}
			return strings.TrimPrefix(eng.URL, "http://"), func() {}, nil
		},
		http: http.DefaultClient,
		org: func(context.Context, *CheckContext, StepRecorder) (OnboardResult, error) {
			if w.orgErr {
				return OnboardResult{}, errors.New("PIN mail never arrived")
			}
			return OnboardResult{OrgSlug: "acme", OrderID: "ord-1", Token: "tok-1"}, nil
		},
		apply: 300 * time.Millisecond,
		every: 10 * time.Millisecond,
	}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(suspendResumeID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0], r
}

func TestSuspendResumeCheck(t *testing.T) {
	all := []string{"BSS-G08.1 PASS", "BSS-G08.2 PASS", "BSS-G08.3 PASS", "BSS-G08.4 PASS", "BSS-G08.5 PASS",
		"BSS-G08.6 PASS", "BSS-G08.7 PASS", "BSS-G08.8 PASS", "BSS-G08.9 PASS"}
	for _, c := range []struct {
		name  string
		set   func(w *suspendWorld)
		steps []string
		want  string // a part of the first failed step; "" is PASS
		posts []string
	}{
		{"the decisions are committed, followed and applied both ways", func(*suspendWorld) {}, all, "", []string{"suspend", "resume"}},
		{"the onboarding fails", func(w *suspendWorld) { w.orgErr = true },
			[]string{"BSS-G08.1 FAIL"}, "the onboarding journey: PIN mail never arrived", nil},
		{"an Organization suspended before the check is not touched", func(w *suspendWorld) { w.before = "true" },
			[]string{"BSS-G08.1 FAIL"}, "is suspended before the check", nil},
		{"an engine without enforcement takes nothing to resume", func(w *suspendWorld) { w.codes["suspend"] = http.StatusServiceUnavailable },
			[]string{"BSS-G08.1 PASS", "BSS-G08.2 FAIL"}, "suspend answered 503", []string{"suspend"}},
		{"a refused suspend takes nothing to resume", func(w *suspendWorld) { w.codes["suspend"] = http.StatusBadRequest },
			[]string{"BSS-G08.1 PASS", "BSS-G08.2 FAIL"}, "suspend answered 400", []string{"suspend"}},
		{"a decision the platform refused is resumed at the end", func(w *suspendWorld) { w.codes["suspend"] = http.StatusBadGateway },
			[]string{"BSS-G08.1 PASS", "BSS-G08.2 FAIL", "BSS-G08.10 PASS"}, "suspend answered 502", []string{"suspend", "resume"}},
		{"the engine records no decision", func(w *suspendWorld) { w.noDecision = true },
			[]string{"BSS-G08.1 PASS", "BSS-G08.2 FAIL", "BSS-G08.10 PASS"}, "lists no new decision suspend", []string{"suspend", "resume"}},
		{"no commit carries the decision", func(w *suspendWorld) { w.noTrailer = map[string]bool{"01D3": true} },
			[]string{"BSS-G08.1 PASS", "BSS-G08.2 PASS", "BSS-G08.3 FAIL", "BSS-G08.10 PASS"}, `carries "Decision-Id: 01D3"`, []string{"suspend", "resume"}},
		{"the Kustomizations never follow Git", func(w *suspendWorld) { w.stuck = map[string]bool{"01D3": true} },
			[]string{"BSS-G08.1 PASS", "BSS-G08.2 PASS", "BSS-G08.3 PASS", "BSS-G08.4 FAIL", "BSS-G08.10 PASS"}, "acme-apps=, acme-base=false", []string{"suspend", "resume"}},
		{"the engine never sees the decision applied", func(w *suspendWorld) { w.neverApplied = map[string]bool{"01D3": true} },
			[]string{"BSS-G08.1 PASS", "BSS-G08.2 PASS", "BSS-G08.3 PASS", "BSS-G08.4 PASS", "BSS-G08.5 FAIL", "BSS-G08.10 PASS"}, "with no applied_at", []string{"suspend", "resume"}},
		// The resume is checked as its own decision: the suspend before it,
		// committed, followed and applied, never stands in for it.
		{"no commit carries the resume", func(w *suspendWorld) { w.noTrailer = map[string]bool{"01D4": true} },
			append(all[:6:6], "BSS-G08.7 FAIL"), `carries "Decision-Id: 01D4"`, []string{"suspend", "resume"}},
		{"the Kustomizations never follow the resume", func(w *suspendWorld) { w.stuck = map[string]bool{"01D4": true} },
			append(all[:7:7], "BSS-G08.8 FAIL"), "acme-apps=true, acme-base=true", []string{"suspend", "resume"}},
		{"the engine never sees the resume applied", func(w *suspendWorld) { w.neverApplied = map[string]bool{"01D4": true} },
			append(all[:8:8], "BSS-G08.9 FAIL"), "with no applied_at", []string{"suspend", "resume"}},
		{"a refused resume is tried again at the end", func(w *suspendWorld) { w.codes["resume"] = http.StatusBadGateway },
			[]string{"BSS-G08.1 PASS", "BSS-G08.2 PASS", "BSS-G08.3 PASS", "BSS-G08.4 PASS", "BSS-G08.5 PASS", "BSS-G08.6 FAIL", "BSS-G08.10 FAIL"},
			"resume answered 502", []string{"suspend", "resume", "resume"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSuspendWorld()
			c.set(w)
			res, r := w.run(t)
			if got := stepStatuses(r, suspendResumeID); !slices.Equal(got, c.steps) {
				t.Errorf("steps %v; want %v (failed: %v)", got, c.steps, failedSteps(r))
			}
			failed := failedSteps(r)
			switch {
			case c.want == "" && (res.Status != Pass || len(failed) > 0):
				t.Errorf("status %s, failed %v; want PASS", res.Status, failed)
			case c.want != "" && (len(failed) == 0 || !strings.Contains(failed[0], c.want)):
				t.Errorf("failed %v; want the first to contain %q", failed, c.want)
			}
			if !slices.Equal(w.posts, c.posts) {
				t.Errorf("the engine was sent %v; want %v", w.posts, c.posts)
			}
			if w.suspended && w.codes["resume"] == 0 {
				t.Errorf("the check leaves the Organization suspended")
			}
		})
	}
}
