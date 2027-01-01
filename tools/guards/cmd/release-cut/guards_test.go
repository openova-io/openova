package main

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// SOV-686: a cut with nothing to write is cut at main's head, and that commit passes the guards
// too, before the run completes the release of an earlier cut.
func TestACutWithNothingToWriteRunsTheGuards(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	sha, h := f.cutAndLose(t)
	before := len(f.reg.order)

	o := f.signed(t)
	o.guards = []string{"true", "exit 3"}
	_, err := cut(o)
	var r refusal
	if !errors.As(err, &r) || !strings.Contains(err.Error(), `"exit 3"`) {
		t.Fatalf("cut returned %v, want the refusal that names the guard", err)
	}
	if len(f.reg.order) != before {
		t.Errorf("a refused cut published %v, want nothing", f.reg.order[before:])
	}

	o.guards = []string{`test "$(git rev-parse HEAD) $CUT_COMMIT $CUT_BASE" = "` + sha + " " + sha + " " + sha + `"`,
		`printf '%s\n' "$CUT_PUBLISHES" | grep -q " ` + sha + `$"`} // the chart it completes, at the cut that named it
	got, err := cut(o)
	if err != nil || got != sha {
		t.Fatalf("cut returned %s, %v; want main's head %s", got, err, sha)
	}
	f.wantCompleted(t, h)
}

// SOV-686: the guards of a commit that is given run in a checkout of it; one that refuses and one
// that cannot run are both a refusal that names the guard, and none at all is one too.
func TestGuardsJudgeAGivenCommit(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	at := `test "$(git rev-parse HEAD) $CUT_COMMIT $CUT_BASE" = "` + f.c0 + " " + f.c0 + " " + f.c0 + `"`
	off := mustGit(t, f.work, "commit-tree", f.c0+"^{tree}", "-p", f.c0, "-m", "off main")
	for _, c := range []struct {
		name, commit string
		guards       []string
		want         int
		says         string
	}{
		{"pass", f.c0, []string{at, "echo x > left"}, 0, "2 guard(s) passed on the commit " + f.c0},
		{"refuses", f.c0, []string{at, "exit 3", "echo later >&2"}, 1, `the guard "exit 3" fails`},
		{"cannot run", f.c0, []string{"no-such-guard"}, 1, `the guard "no-such-guard" fails`},
		{"no guard", f.c0, nil, 1, "no -guard"},
		{"not on main", off, []string{"echo later >&2"}, 1, "the commit " + off + " is not on refs/remotes/origin/main"},
		{"no such commit", strings.Repeat("1", 40), []string{"true"}, 2, "rev-parse"},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := []string{"guards", "-repo", f.work, "-commit", c.commit}
			for _, g := range c.guards {
				args = append(args, "-guard", g)
			}
			var out, errb bytes.Buffer
			if got := run(args, &out, &errb); got != c.want || !strings.Contains(errb.String(), c.says) {
				t.Errorf("exit %d, want %d with %q:\n%s", got, c.want, c.says, errb.String())
			}
			if out.Len() != 0 || strings.Contains(errb.String(), "later\n") {
				t.Errorf("stdout %q, stderr %q; want no stdout and no guard after the refusal", out.String(), errb.String())
			}
			if list := mustGit(t, f.work, "worktree", "list"); strings.Contains(list, "\n") {
				t.Errorf("a worktree is left:\n%s", list)
			}
			if left, _ := filepath.Glob(filepath.Join(f.work, "left")); left != nil {
				t.Errorf("a guard ran in the checkout itself: %v", left)
			}
		})
	}
}

// The guards judge the commit the cut releases, made from the base the cut was given, wherever main
// is by then (FND-669 and SOV-686 together): main merged on before the cut starts and again when its
// guards start. With something to write that is the cut's commit on the base, with nothing to write
// it is the base itself; never main's head.
func TestGuardsJudgeTheFixedBaseWhileMainMovesOn(t *testing.T) {
	t.Parallel()
	for _, made := range []bool{true, false} {
		t.Run(fmt.Sprintf("the cut makes a commit %v", made), func(t *testing.T) {
			f := cutFixture(t, appPR, "1.0.0")
			f.writer(t)
			base, h := f.p, ""
			judged := `test "$(git rev-parse HEAD) $(git rev-parse HEAD^) $CUT_BASE" = "$CUT_COMMIT ` + base + " " + base + `"`
			if !made {
				base, h = f.cutAndLose(t)
				mustGit(t, f.work, "fetch", "--quiet", "origin", "main")
				mustGit(t, f.work, "reset", "--hard", "--quiet", base)
				judged = `test "$(git rev-parse HEAD) $CUT_COMMIT $CUT_BASE" = "` + base + " " + base + " " + base + `"`
			}
			f.onMain(t, "merged before the cut", map[string]string{"core/x.go": "package x\n"})
			before := len(f.reg.order)

			o := f.signed(t)
			o.base = base
			f.moveAt(t, &o, "guards", map[string]string{"core/y.go": "package y\n"})
			o.guards = []string{judged, "test ! -e core/x.go && test ! -e core/y.go", "exit 3"}
			if _, err := cut(o); err == nil || !strings.Contains(err.Error(), `"exit 3"`) {
				t.Fatalf("cut returned %v, want the refusal of the last guard only", err)
			}
			if len(f.reg.order) != before {
				t.Errorf("a refused cut published %v, want nothing", f.reg.order[before:])
			}

			o.guards = o.guards[:2]
			sha, err := cut(o)
			if err != nil {
				t.Fatal(err)
			}
			if made {
				f.joined(t, sha, base, mustGit(t, f.work, "rev-parse", "main"))
				return
			}
			if sha != base {
				t.Errorf("the cut is at %s, want its base %s", sha, base)
			}
			f.wantCompleted(t, h)
		})
	}
}
