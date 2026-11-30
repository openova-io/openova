package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// pushProbeAPI answers POST /api/v1/sovereigns/dep-1/intent/probe as the
// route does: commit i (from 1) has the SHA of pushSHA(i), committedAt base
// + i minutes and answeredAt 200 ms later. status and body replace the
// answer when set.
type pushProbeAPI struct {
	mu     sync.Mutex
	posts  []string
	status int
	body   string
}

var pushBase = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

func pushSHA(i int) string { return fmt.Sprintf("%040x", i) }

func (f *pushProbeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, r.Method+" "+r.URL.EscapedPath())
	n := len(f.posts)
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.body))
		return
	}
	committed := pushBase.Add(time.Duration(n) * time.Minute)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"commit":      pushSHA(n),
		"changeId":    fmt.Sprintf("CHANGE%020d", n),
		"path":        "clusters/t1.omani.works/intent/intent-root.yaml",
		"committedAt": committed.Format(time.RFC3339Nano),
		"answeredAt":  committed.Add(200 * time.Millisecond).Format(time.RFC3339Nano),
	})
}

// pushClock is the runner's clock: each answer is received at a new hour,
// and the watch of commit i matches lag(i) later.
type pushClock struct {
	mu      sync.Mutex
	t       time.Time
	lag     func(i int) time.Duration
	commit  int
	waited  []string
	waitErr error
}

func (c *pushClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// wait is called after the answer was received: it records the revision
// and moves the clock by the lag of this commit.
func (c *pushClock) wait(_ context.Context, _ kube.Region, revision string, _ time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.commit++
	c.waited = append(c.waited, revision)
	if c.waitErr != nil {
		return c.waitErr
	}
	c.t = c.t.Add(c.lag(c.commit))
	return nil
}

// beforePost runs before each answer: the answer is received at a new hour.
func (c *pushClock) beforePost() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = pushBase.Add(time.Duration(c.commit+1) * time.Hour)
}

type pushRun struct {
	steps []*Step
	api   *pushProbeAPI
	clock *pushClock
}

func runPushApply(t *testing.T, runs int, lag func(int) time.Duration, configure func(*pushProbeAPI, *pushClock), branch string) pushRun {
	t.Helper()
	f := &pushProbeAPI{}
	clk := &pushClock{lag: lag}
	if configure != nil {
		configure(f, clk)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clk.beforePost()
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c := pushApplyCheck{
		runs:   runs,
		branch: func(context.Context, kube.Region) (string, error) { return branch, nil },
		wait:   clk.wait,
		now:    clk.now,
	}
	r := runCheck(t, "none", c, &CheckContext{API: api.New(srv.URL, "session-value"), Deploy: &DeploymentInfo{ID: "dep-1"}})
	return pushRun{steps: r.run.Steps, api: f, clock: clk}
}

func constLag(d time.Duration) func(int) time.Duration { return func(int) time.Duration { return d } }

// pushStep returns the one step of the check.
func pushStep(t *testing.T, p pushRun) *Step {
	t.Helper()
	var got []*Step
	for _, s := range p.steps {
		if s.Journey == pushApplyID {
			got = append(got, s)
		}
	}
	if len(got) != 1 {
		t.Fatalf("%d steps of %s, want 1: %+v", len(got), pushApplyID, got)
	}
	return got[0]
}

func TestPushApplyRegistered(t *testing.T) {
	if _, ok := registry[pushApplyID]; !ok || pushApplyID != "CTL-G01" {
		t.Fatalf("check %s is not registered", pushApplyID)
	}
	if pushApplyRuns != 10 || pushApplyLimit != 15*time.Second {
		t.Errorf("runs %d and limit %v, want 10 commits under 15 s (CTL-130)", pushApplyRuns, pushApplyLimit)
	}
}

// TestPushApplyTenFastCommitsPass: ten commits whose revision appears 2 s
// after the answer, 200 ms after the commit call on the API's clock, are
// each measured at 2.2 s, and the 95th percentile 2.2 s passes. Each watch
// waits for main@sha1:<the answered commit>.
func TestPushApplyTenFastCommitsPass(t *testing.T) {
	p := runPushApply(t, 10, constLag(2*time.Second), nil, "main")
	s := pushStep(t, p)
	if s.Status != Pass {
		t.Fatalf("status %s (%s), want PASS", s.Status, s.Error)
	}
	if len(p.api.posts) != 10 || p.api.posts[0] != "POST /api/v1/sovereigns/dep-1/intent/probe" {
		t.Errorf("requests %v, want ten POST /api/v1/sovereigns/dep-1/intent/probe", p.api.posts)
	}
	for i, rev := range p.clock.waited {
		if want := "main@sha1:" + pushSHA(i+1); rev != want {
			t.Errorf("watch %d waited for %q, want %q", i+1, rev, want)
		}
	}
	want := []float64{2.2, 2.2, 2.2, 2.2, 2.2, 2.2, 2.2, 2.2, 2.2, 2.2}
	if got := fmt.Sprint(s.Evidence["measured_seconds"]); got != fmt.Sprint(want) {
		t.Errorf("measured_seconds %s, want %v", got, want)
	}
	if s.Evidence["p95_seconds"] != 2.2 || s.Evidence["branch"] != "main" {
		t.Errorf("p95_seconds %v branch %v, want 2.2 and main", s.Evidence["p95_seconds"], s.Evidence["branch"])
	}
}

// TestPushApplyOneSlowCommitFails: the 95th percentile of ten is their
// largest, so commit 3 at 15.1 s fails the check, which stops after it.
// Exactly 15 s is not under 15 s; 14.9 s is.
func TestPushApplyOneSlowCommitFails(t *testing.T) {
	for _, c := range []struct {
		name  string
		third time.Duration // lag of commit 3; the others lag 2 s
		pass  bool
		posts int
	}{
		{"15.1 s fails", 14900 * time.Millisecond, false, 3},
		{"15.0 s fails", 14800 * time.Millisecond, false, 3},
		{"14.9 s passes", 14700 * time.Millisecond, true, 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			lag := func(i int) time.Duration {
				if i == 3 {
					return c.third
				}
				return 2 * time.Second
			}
			p := runPushApply(t, 10, lag, nil, "main")
			s := pushStep(t, p)
			if (s.Status == Pass) != c.pass || len(p.api.posts) != c.posts {
				t.Fatalf("status %s (%s) after %d commits, want pass=%v after %d", s.Status, s.Error, len(p.api.posts), c.pass, c.posts)
			}
			if !c.pass && !strings.Contains(s.Error, "commit 3 ("+pushSHA(3)+") reached the source after") {
				t.Errorf("error %q, want one that names commit 3", s.Error)
			}
		})
	}
}

// TestPushApplyFails: a refused probe, a malformed answer, a watch that
// ends without the revision and a source without a branch each fail with
// their own reason.
func TestPushApplyFails(t *testing.T) {
	for _, c := range []struct {
		name, branch, want string
		configure          func(*pushProbeAPI, *pushClock)
	}{
		{"the probe is refused", "main", "HTTP 403", func(f *pushProbeAPI, _ *pushClock) {
			f.status, f.body = http.StatusForbidden, `{"error":"not-owner"}`
		}},
		{"the answer has no SHA", "main", `answered commit "abc"`, func(f *pushProbeAPI, _ *pushClock) {
			f.status, f.body = http.StatusOK, `{"commit":"abc","committedAt":"2026-11-30T10:00:00Z","answeredAt":"2026-11-30T10:00:01Z"}`
		}},
		{"the answer runs backwards", "main", "the second not before the first", func(f *pushProbeAPI, _ *pushClock) {
			f.status, f.body = http.StatusOK, `{"commit":"`+pushSHA(1)+`","committedAt":"2026-11-30T10:00:01Z","answeredAt":"2026-11-30T10:00:00Z"}`
		}},
		{"the watch ends without the revision", "main", "did not reach revision main@sha1:" + pushSHA(1), func(_ *pushProbeAPI, k *pushClock) {
			k.waitErr = errors.New("timed out waiting for the condition")
		}},
		{"the source names no branch", " ", "names no branch", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := runPushApply(t, 10, constLag(time.Second), c.configure, c.branch)
			s := pushStep(t, p)
			if s.Status != Fail || !strings.Contains(s.Error, c.want) {
				t.Fatalf("status %s error %q, want FAIL with %q", s.Status, s.Error, c.want)
			}
		})
	}
}

// TestPushApplyPercentile: by nearest rank the 95th percentile of ten is
// the tenth value, of twenty the nineteenth; so with twenty commits one slow
// one passes and a second fails.
func TestPushApplyPercentile(t *testing.T) {
	for _, c := range []struct{ n, rank int }{{1, 1}, {10, 10}, {20, 19}, {40, 38}} {
		if got := pushApplyRank(c.n, 95); got != c.rank {
			t.Errorf("rank of the 95th percentile of %d = %d, want %d", c.n, got, c.rank)
		}
	}
	if got := pushApplyPercentile([]float64{5, 1, 4, 2, 3, 9, 8, 7, 6, 10}, 95); got != 10 {
		t.Errorf("95th percentile of 1..10 = %v, want 10", got)
	}
	slowAt := func(slow ...int) func(int) time.Duration {
		return func(i int) time.Duration {
			for _, s := range slow {
				if i == s {
					return 20 * time.Second
				}
			}
			return time.Second
		}
	}
	if s := pushStep(t, runPushApply(t, 20, slowAt(4), nil, "main")); s.Status != Pass || s.Evidence["p95_seconds"] != 1.2 {
		t.Errorf("twenty commits with one slow: %s (%s) p95 %v, want PASS with 1.2", s.Status, s.Error, s.Evidence["p95_seconds"])
	}
	p := runPushApply(t, 20, slowAt(4, 9), nil, "main")
	if s := pushStep(t, p); s.Status != Fail || len(p.api.posts) != 9 {
		t.Errorf("twenty commits with two slow: %s after %d commits, want FAIL after 9", s.Status, len(p.api.posts))
	}
}
