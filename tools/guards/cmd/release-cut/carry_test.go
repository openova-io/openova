package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const tracker = "docs/ledger/TRACKER.md"

// guardLog gives the cut one guard that writes a line each time it runs, and returns the count.
func guardLog(t *testing.T, o *cutOptions) func() int {
	t.Helper()
	log := filepath.Join(t.TempDir(), "guards")
	o.guards = []string{"echo ran >> '" + log + "'"}
	return func() int {
		b, err := os.ReadFile(filepath.Clean(log))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "ran\n")
	}
}

// moveAt moves main when the cut reaches step, once for each of the moves; it returns the count of
// the times the cut reached it.
func (f *fixture) moveAt(t *testing.T, o *cutOptions, step string, moves ...map[string]string) *int {
	t.Helper()
	n := 0
	o.fail = func(s string) error {
		if s == step {
			if n < len(moves) {
				f.onMain(t, fmt.Sprintf("move %d", n), moves[n])
			}
			n++
		}
		return nil
	}
	return &n
}

// wantCarried: the cut ended in its first attempt, and its one commit sits on the head main moved to.
func (f *fixture) wantCarried(t *testing.T, sha, now string, guards int) {
	t.Helper()
	if guards != 1 {
		t.Errorf("the guards ran %d times, want once: the attempt stays valid", guards)
	}
	if want := []string{appDir + " 1.0.1", umbrellaDir + " 1.4.1"}; strings.Join(f.reg.order, ", ") != strings.Join(want, ", ") {
		t.Errorf("published %q, want %q", f.reg.order, want)
	}
	if main := f.ref(t, "main"); main != sha {
		t.Errorf("main is %s, want the cut %s", main, sha)
	}
	if parent := mustGit(t, f.work, "rev-parse", sha+"^"); parent != now {
		t.Errorf("the cut's parent is %s, want %s, the head main moved to", parent, now)
	}
	if got := trailer(mustGit(t, f.work, "log", "-1", "--format=%B", sha), "Candidate-Cut"); got != cutTime {
		t.Errorf("the carried commit's Candidate-Cut is %q, want %q", got, cutTime)
	}
	want := strings.Join([]string{"clusters/kit.yaml", appDir + "/Chart.yaml", appDir + "/values.yaml", umbrellaDir + "/Chart.yaml", umbrellaDir + "/values.yaml"}, "\n")
	if got := mustGit(t, f.work, "diff", "--name-only", sha+"^", sha); got != want {
		t.Errorf("the carried commit changes\n%s\nwant\n%s", got, want)
	}
}

// A timer's commit of a file the cut neither reads nor writes leaves the attempt valid, at both
// places the cut looks at main.
func TestCutIsCarriedOverALedgerRefresh(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"guards", "push"} {
		t.Run(step, func(t *testing.T) {
			f := cutFixture(t, appPR, "1.0.0")
			o := f.options(t)
			guards := guardLog(t, &o)
			f.moveAt(t, &o, step, map[string]string{tracker: "refreshed\n"})
			sha, err := cut(o)
			if err != nil {
				t.Fatal(err)
			}
			f.wantCarried(t, sha, mustGit(t, f.work, "rev-parse", "main"), guards())
			if got := mustGit(t, f.work, "show", sha+":"+tracker); got != "refreshed" {
				t.Errorf("the cut holds the tracker %q, want the refreshed one", got)
			}
		})
	}
}

// Refreshes that land one after another, each in the seconds before a push, do not use up the
// attempts.
func TestCutIsCarriedOverThreeRefreshesAtThePush(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	guards := guardLog(t, &o)
	pushes := f.moveAt(t, &o, "push",
		map[string]string{tracker: "refreshed\n"},
		map[string]string{"docs/ledger/north-star-dashboard.md": "refreshed\n", "docs/ledger/dashboard/velocity-sm.svg": "<svg/>\n"},
		map[string]string{"docs/ledger/acceptance/one.json": "{}\n"})
	sha, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	f.wantCarried(t, sha, mustGit(t, f.work, "rev-parse", "main"), guards())
	if *pushes != 4 {
		t.Errorf("the cut pushed %d times, want 4", *pushes)
	}
}

// An attempt that loses every push ends: pushTries bounds it.
func TestCutCarriesABoundedNumberOfTimes(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	o.attempts = 1
	var moves []map[string]string
	for i := 0; i <= pushTries; i++ {
		moves = append(moves, map[string]string{tracker: fmt.Sprintf("refresh %d\n", i)})
	}
	pushes := f.moveAt(t, &o, "push", moves...)
	if _, err := cut(o); err == nil || !strings.Contains(err.Error(), "main moved during each of 1 attempt(s)") {
		t.Fatalf("cut = %v, want an end after its one attempt", err)
	}
	if *pushes != pushTries {
		t.Errorf("the attempt pushed %d times, want %d", *pushes, pushTries)
	}
}

// A move of anything else starts the cut again, also when a refresh landed beside it.
func TestCutStartsAgainAfterAMoveItReads(t *testing.T) {
	t.Parallel()
	chart := map[string]string{appDir + "/templates/app.yaml": "kind: ConfigMap\nmetadata: {name: two}\n"}
	code := map[string]string{"core/cmd/app/main.go": "package main\n"}
	refresh := map[string]string{tracker: "refreshed\n"}
	for _, c := range []struct {
		name, step string
		moves      []map[string]string
	}{
		{"a chart during the guards", "guards", []map[string]string{chart}},
		{"code at the push", "push", []map[string]string{code}},
		{"a refresh, then code, during the guards", "guards", []map[string]string{refresh, code}},
		{"code, then a refresh, at the push", "push", []map[string]string{code, refresh}},
		{"one commit of both, at the push", "push", []map[string]string{{tracker: "refreshed\n", "core/cmd/app/main.go": "package main\n"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := cutFixture(t, appPR, "1.0.0")
			o := f.options(t)
			guards := guardLog(t, &o)
			moved := false
			o.fail = func(step string) error {
				if step == c.step && !moved {
					moved = true
					for i, files := range c.moves {
						f.onMain(t, fmt.Sprintf("move %d", i), files)
					}
				}
				return nil
			}
			sha, err := cut(o)
			if err != nil {
				t.Fatal(err)
			}
			if n := guards(); n != 2 {
				t.Errorf("the guards ran %d times, want twice: the cut starts again", n)
			}
			if parent, now := mustGit(t, f.work, "rev-parse", sha+"^"), mustGit(t, f.work, "rev-parse", "main"); parent != now {
				t.Errorf("the cut's parent is %s, want the new head %s", parent, now)
			}
		})
	}
}

// The carried commit is signed again: it is good against the allowed signers of main, as P4 asks.
func TestCarriedCutIsSignedByTheReleaseWriter(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"guards", "push"} {
		t.Run(step, func(t *testing.T) {
			f := cutFixture(t, appPR, "1.0.0")
			f.writer(t)
			o := f.signed(t)
			guards := guardLog(t, &o)
			f.moveAt(t, &o, step, map[string]string{tracker: "refreshed\n"})
			sha, err := cut(o)
			if err != nil {
				t.Fatal(err)
			}
			now := mustGit(t, f.work, "rev-parse", "main")
			f.wantCarried(t, sha, now, guards())
			wantReleaseWriter(t, f.work, sha, "the carried commit")
			g := gitRepo{dir: f.work}
			signers, err := readSigners(g, now)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Remove(signers) }()
			if good, err := signedByWriter(g, sha, signers); err != nil || !good {
				t.Errorf("the carried commit is signed by the release writer = %v, %v", good, err)
			}
		})
	}
}

// The list holds the files its writers commit and nothing beside them.
func TestNotInTheCut(t *testing.T) {
	for p, want := range map[string]bool{
		tracker:                                 true,
		"docs/ledger/north-star-dashboard.md":   true,
		"docs/ledger/north-star-dashboard.html": true,
		"docs/ledger/dashboard/burndown.svg":    true,
		"docs/ledger/dashboard/epics-sm.svg":    true,
		"docs/ledger/acceptance/one.json":       true,
		"docs/ledger/uat-row-map.csv":           false,
		"docs/ledger/TRACKER.md.yaml":           false,
		"docs/ledger/dashboard/data.json":       false,
		"docs/ledger/dashboard/deep/one.svg":    false,
		"docs/ledger/acceptance/deep/one.json":  false,
		"platform/x/docs/ledger/TRACKER.md":     false,
		"docs/note.md":                          false,
		appDir + "/Chart.yaml":                  false,
	} {
		if got := matchesAny(notInTheCut, p); got != want {
			t.Errorf("%s is outside the cut = %v, want %v", p, got, want)
		}
	}
}
