package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// signalsCensus is the answer of the census script: two Secrets that no entry
// matches, of one that is allowed, and one overdue review.
const signalsCensus = `{"allowedUnmatched": 1, "judged": 5, "skipped": 1, "matched": 3, "unmatched": ["apps/hidden-one", "apps/hidden-two"], "pastReview": ["pull-login"]}`

// signalsStart is the time at which every run starts.
var signalsStart = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

// pushedSecret is a PushSecret of the secrets library, of that age at the start.
func pushedSecret(namespace, name string, age time.Duration, selector map[string]any) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"namespace": namespace, "name": name, "creationTimestamp": signalsStart.Add(-age).Format(time.RFC3339)},
		"spec":     map[string]any{"selector": selector},
	}
}

// templatedSecret is an ExternalSecret whose Secret has type kind.
func templatedSecret(namespace, name, kind string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"namespace": namespace, "name": name},
		"spec":     map[string]any{"target": map[string]any{"template": map[string]any{"type": kind}}},
	}
}

var (
	fromGenerator = map[string]any{"generatorRef": map[string]any{"kind": "Password", "name": "generator"}}
	fromSecret    = map[string]any{"secret": map[string]any{"name": "source"}}
)

const day = 24 * time.Hour

// signalObjects are the objects of region-a. Counted by hand: one static
// secret is over age (apps/orders-db); flux-system/gitea-webhook-token and
// apps/rotated-db are not, by the object of their highest epoch, and
// apps/session-key has no stated period.
var signalObjects = map[string][]any{
	pushSecrets: {
		pushedSecret("apps", "orders-db-e1", 91*day, fromSecret),
		pushedSecret("flux-system", "gitea-webhook-token-e1", 89*day, fromGenerator),
		pushedSecret("apps", "rotated-db-e9", 200*day, fromSecret),
		pushedSecret("apps", "rotated-db-e10", day, fromSecret),
		pushedSecret("apps", "session-key-e1", 400*day, fromGenerator),
	},
	externalSecrets: {
		templatedSecret("apps", "orders-db", "kubernetes.io/basic-auth"),
		templatedSecret("apps", "rotated-db", "kubernetes.io/basic-auth"),
		templatedSecret("apps", "session-key", "Opaque"),
	},
}

func signalAnswer(count, limit int, over bool) map[string]any {
	return map[string]any{"state": "counted", "count": count, "limit": limit, "over": over}
}

func staticAnswer(count, withoutPeriod int) map[string]any {
	s := signalAnswer(count, 0, count > 0)
	s["withoutPeriod"] = withoutPeriod
	return s
}

// signalsRun is one run of the check on region-a, whose cluster is c1.
type signalsRun struct {
	objects map[string][]any
	static  map[string]any                               // the answer of R18 for staticOverAge
	change  func(read int, c1 map[string]any) (code int) // changes the answer of the read-th read of R18
	refuse  func(call int, resource string) (string, error)
	cluster string // the cluster the posture names
	census  string
	exit    string // the exit code of the census script, "" for 0
	noRoot  bool
}

// run answers the runner after the run and the number of reads of R18.
func (s signalsRun) run(t *testing.T) (*runner, int) {
	t.Helper()
	// The wait runs on a test clock that only its pauses advance.
	clock, pauses := signalsStart, 0
	sleep := func(_ context.Context, d time.Duration) error {
		if pauses++; pauses > 1000 {
			return errors.New("the check paused 1000 times: its wait does not end")
		}
		clock = clock.Add(d)
		return nil
	}
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/compliance/posture"):
			_ = json.NewEncoder(w).Encode(map[string]any{"cluster": s.cluster, "overall": 80, "axes": []any{}})
		case strings.HasSuffix(r.URL.Path, "/compliance/clusters"):
			reads++
			c1 := map[string]any{"cluster": "c1", "secrets": map[string]any{"unregistered": signalAnswer(2, 1, true), "reviewsOverdue": signalAnswer(1, 0, true), "staticOverAge": s.static}}
			if s.change != nil {
				if code := s.change(reads, c1); code != 0 {
					w.WriteHeader(code)
					_, _ = io.WriteString(w, `{"error":"internal"}`)
					return
				}
			}
			c2 := map[string]any{"cluster": "c2", "secrets": map[string]any{"unregistered": signalAnswer(9, 1, true), "reviewsOverdue": signalAnswer(9, 0, true), "staticOverAge": staticAnswer(9, 9)}}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{c2, c1}})
		default:
			t.Errorf("the check called %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	core := &censusFake{orgs: "acme", secrets: censusSecrets}
	calls := 0
	kubectl := func(region kube.Region, ctx context.Context, in io.Reader, args ...string) ([]byte, error) {
		if region.ID != "region-a" || args[0] != "get" {
			t.Errorf("kubectl call %q in %s; want only reads in region-a", args, region.ID)
		}
		calls++
		if s.refuse != nil {
			if out, err := s.refuse(calls, args[1]); out != "" || err != nil {
				return []byte(out), err
			}
		}
		switch strings.Join(args, " ") {
		case "get " + pushSecrets + " -A -o json -l secrets.openova.io/library=secrets-lib", "get " + externalSecrets + " -A -o json":
			return json.Marshal(map[string]any{"items": append([]any{}, s.objects[args[1]]...)})
		}
		return core.kubectl(region, ctx, in, args...)
	}
	root := censusRoot(t, s.census)
	if s.exit != "" {
		if err := os.WriteFile(filepath.Join(root, "exit.txt"), []byte(s.exit), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if s.noRoot {
		root = ""
	}
	cc := &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}, Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}, RepoRoot: root}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(secretSignalsID, StateExpectedFail)}},
		[]Check{secretSignalsCheck{kubectl: kubectl, wait: 50 * time.Millisecond, poll: 10 * time.Millisecond, now: func() time.Time { return clock }, sleep: sleep}}, cc, true)
	return r, reads
}

// signals are the secrets signals of a row of R18.
func signals(row map[string]any) map[string]any { return row["secrets"].(map[string]any) }

// set returns a change that sets one field of one signal in every read.
func set(signal, field string, value any) func(int, map[string]any) int {
	return func(_ int, c1 map[string]any) int {
		signals(c1)[signal].(map[string]any)[field] = value
		return 0
	}
}

// answers returns a refuse that answers every read of resource with out and err.
func answers(resource, out string, err error) func(int, string) (string, error) {
	return func(_ int, asked string) (string, error) {
		if asked != resource {
			return "", nil
		}
		return out, err
	}
}

func TestSecretSignalsCheck(t *testing.T) {
	// Each run has its own answer: a change of one never reaches another.
	good := func() signalsRun {
		return signalsRun{objects: signalObjects, static: staticAnswer(1, 1), cluster: "c1", census: signalsCensus}
	}
	const own = "; the objects of region region-a give counted, count "
	for _, tc := range []struct {
		name   string
		with   func(s *signalsRun)
		change func(read int, c1 map[string]any) int
		refuse func(call int, resource string) (string, error)
		want   string // a part of the reason; empty: PASS
		// When not empty, a part of a reason step 2 records as read again; the
		// reads of R18 are then 3: step 1, the refused one, the last.
		again string
	}{
		// Two of the three signals are over their limit: that is no failure.
		{name: "equal numbers"},
		{name: "wrong count", change: set("unregistered", "count", 3), want: "the signal unregistered answers counted, count 3, limit 1, over true, without a period null" + own + "2, limit 1, over true"},
		{name: "wrong count of the overdue reviews", change: set("reviewsOverdue", "count", 2), want: "the signal reviewsOverdue answers counted, count 2, limit 0, over true, without a period null" + own + "1, limit 0"},
		{name: "wrong limit", change: set("unregistered", "limit", 0), want: "the signal unregistered answers counted, count 2, limit 0" + ", over true, without a period null" + own + "2, limit 1"},
		{name: "wrong over", change: set("unregistered", "over", false), want: "the signal unregistered answers counted, count 2, limit 1, over false"},
		{name: "no over", change: set("unregistered", "over", nil), want: "the signal unregistered answers counted, count 2, limit 1, over null"},
		{name: "wrong number without a period", change: set("staticOverAge", "withoutPeriod", 0), want: "the signal staticOverAge answers counted, count 1, limit 0, over true, without a period 0" + own + "1, limit 0, over true, without a period 1"},
		{name: "no number without a period", change: set("staticOverAge", "withoutPeriod", nil), want: "the signal staticOverAge answers counted, count 1, limit 0, over true, without a period null"},
		{name: "not known", with: func(s *signalsRun) {
			s.static = map[string]any{"state": "not-known", "reason": "The cache of this region has not listed: pushsecret"}
		},
			want: "the signal staticOverAge answers not-known, count null, limit null, over null, without a period null: The cache of this region has not listed: pushsecret"},
		// A number beside a signal not counted is no count.
		{name: "not known with the numbers", change: set("unregistered", "state", "not-known"), want: "the signal unregistered answers not-known, count 2"},
		{name: "not installed", with: func(s *signalsRun) {
			s.static = map[string]any{"state": "not-installed", "reason": "pushsecret is not installed in this region"}
		},
			want: "the signal staticOverAge answers not-installed"},
		{name: "a missing signal", change: func(_ int, c1 map[string]any) int { delete(signals(c1), "reviewsOverdue"); return 0 },
			want: "R18 answers no secrets signal reviewsOverdue for cluster c1"},
		{name: "an API older than the signals", change: func(_ int, c1 map[string]any) int { delete(c1, "secrets"); return 0 },
			want: "R18 answers no secrets signal unregistered for cluster c1"},
		{name: "no cluster", with: func(s *signalsRun) { s.cluster = "c3" }, want: "R18 lists no cluster c3"},
		{name: "the posture names no cluster", with: func(s *signalsRun) { s.cluster = "" }, want: "the Sovereign posture names no cluster"},
		{name: "R18 refused", change: func(int, map[string]any) int { return http.StatusInternalServerError },
			want: "GET /api/v1/sovereigns/dep/compliance/clusters: HTTP 500"},
		{name: "no checkout", with: func(s *signalsRun) { s.noRoot = true }, want: "the run has no --repo-root"},
		{name: "the register is not valid", with: func(s *signalsRun) { s.exit = "2" }, want: "--census exited 2: ERROR secret-object-register"},
		{name: "no Secret judged", with: func(s *signalsRun) { s.census = `{"allowedUnmatched": 1}` }, want: "no Secret of a platform namespace was judged"},
		{name: "a Secret the census cannot read", refuse: answers("secrets", "apps\thidden-one\n", nil), want: "a line of the list of Secrets is not a namespace, a name and a type"},
		{name: "PushSecret not served", refuse: answers(pushSecrets, "", errors.New("exit status 1: error: "+notServed+` "pushsecrets"`)),
			want: "region region-a does not serve " + pushSecrets},
		{name: "ExternalSecrets not JSON", refuse: answers(externalSecrets, "error", nil), want: "[region-a] the " + externalSecrets + " are not JSON"},
		// Both sides are read again until they agree.
		{name: "the read model is late", change: func(read int, c1 map[string]any) int {
			if read == 2 {
				signals(c1)["staticOverAge"] = staticAnswer(0, 1)
			}
			return 0
		}, again: "the signal staticOverAge answers counted, count 0"},
		{name: "kubectl refused once", refuse: func(call int, _ string) (string, error) {
			if call == 1 {
				return "", errors.New("connection refused")
			}
			return "", nil
		}, again: "connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := good()
			s.change, s.refuse = tc.change, tc.refuse
			if tc.with != nil {
				tc.with(&s)
			}
			r, reads := s.run(t)
			res := r.run.Checks[0]
			if (tc.want == "") != (res.Status == Pass) || !strings.Contains(res.Reason, tc.want) {
				t.Fatalf("status %s, reason %q; want a reason that holds %q (empty: PASS)", res.Status, res.Reason, tc.want)
			}
			b, err := json.Marshal(r.run)
			if err != nil || strings.Contains(string(b), "hidden-") {
				t.Errorf("the record %s names a Secret (%v)", b, err)
			}
			if tc.again == "" {
				return
			}
			step := r.run.Steps[len(r.run.Steps)-1]
			again, _ := step.Evidence["readAgain"].([]string)
			if len(again) != 1 || !strings.Contains(again[0], tc.again) || reads != 3 {
				t.Errorf("step 2 read again %q after %d reads of R18; want one reason that holds %q and 3 reads", again, reads, tc.again)
			}
		})
	}

	// The kind of a static secret: in both the object is 91 days old, an answer
	// that counts it passes and an answer of 0 fails.
	for name, objects := range map[string]map[string][]any{
		"gitea token pushed from a generator": {pushSecrets: {pushedSecret("flux-system", "gitea-webhook-token-e1", 91*day, fromGenerator)}},
		"database password of the basic-auth type": {
			pushSecrets:     {pushedSecret("apps", "orders-db-e1", 91*day, fromSecret)},
			externalSecrets: {templatedSecret("apps", "orders-db", "kubernetes.io/basic-auth")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := good()
			s.objects, s.static = objects, staticAnswer(1, 0)
			if r, _ := s.run(t); r.run.Checks[0].Status != Pass {
				t.Errorf("an answer that counts the secret: %s, %q; want PASS", r.run.Checks[0].Status, r.run.Checks[0].Reason)
			}
			s.static = staticAnswer(0, 0)
			r, _ := s.run(t)
			if want := "the signal staticOverAge answers counted, count 0"; r.run.Checks[0].Status == Pass || !strings.Contains(r.run.Checks[0].Reason, want) {
				t.Errorf("an answer of 0: %s, %q; want a reason that holds %q", r.run.Checks[0].Status, r.run.Checks[0].Reason, want)
			}
		})
	}

	// Exactly the period is not over it; one second more is.
	t.Run("the edge of the period", func(t *testing.T) {
		for age, want := range map[time.Duration]int{90 * day: 0, 90*day + time.Second: 1} {
			got := staticOverAge([]kube.Object{pushedSecret("flux-system", "gitea-webhook-token-e1", age, fromGenerator)}, nil, signalsStart)
			if *got.Count != want || *got.WithoutPeriod != 0 {
				t.Errorf("a Gitea token of age %s: %s; want count %d", age, got, want)
			}
		}
	})
}
