package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const kitSync = "clusters/_template/sync.yaml" // a direct-pin manifest of the kit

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

// moveAt merges to main when the cut reaches step, one of the moves each time; it returns the count
// of the times the cut reached it.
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

// at is a file at a commit.
func (f *fixture) at(t *testing.T, commit, file string) string {
	t.Helper()
	mustGit(t, f.work, "fetch", "--quiet", "origin")
	return mustGit(t, f.work, "show", commit+":"+file)
}

// joined: main is a merge of now (its first parent) and the cut, and the cut sits on base.
func (f *fixture) joined(t *testing.T, sha, base, now string) (main string) {
	t.Helper()
	main = f.ref(t, "main")
	mustGit(t, f.work, "fetch", "--quiet", "origin")
	if got := mustGit(t, f.work, "log", "-1", "--format=%P", main); got != now+" "+sha {
		t.Errorf("the parents of main are %s, want main as it was merged (%s) and the cut (%s)", got, now, sha)
	}
	if got := mustGit(t, f.work, "rev-parse", sha+"^"); got != base {
		t.Errorf("the cut's parent is %s, want its base %s", got, base)
	}
	return main
}

// A merge to main during the cut, of code, of a chart the cut releases or of a chart it does not,
// never starts the cut again: the guards run once, each chart is published once, from the base, and
// main ends with both sides.
func TestMainMergesWhileACutRuns(t *testing.T) {
	t.Parallel()
	template := appDir + "/templates/app.yaml"
	for _, step := range []string{"guards", "push"} {
		for name, files := range map[string]map[string]string{
			"code":            {"core/cmd/app/main.go": "package main\n"},
			"the cut's chart": {template: "kind: ConfigMap\nmetadata: {name: two}\n"},
			"a new chart":     {"platform/new/chart/Chart.yaml": "apiVersion: v2\nname: bp-new\nversion: 1.0.0\n"},
		} {
			t.Run(name+" at "+step, func(t *testing.T) {
				f := cutFixture(t, appPR, "1.0.0")
				o := f.options(t)
				guards := guardLog(t, &o)
				f.moveAt(t, &o, step, files)
				var packed string
				f.reg.onPublish = func(worktree, dir string) {
					if dir == appDir {
						b, err := os.ReadFile(filepath.Join(filepath.Clean(worktree), template))
						if err != nil {
							t.Error(err)
						}
						packed = string(b)
					}
				}
				sha, err := cut(o)
				if err != nil {
					t.Fatal(err)
				}
				if n := guards(); n != 1 {
					t.Errorf("the guards ran %d times, want once", n)
				}
				f.wantPublishedOnce(t)
				if packed != appPR[template] {
					t.Errorf("the chart was packaged from %q, want the base's %q", packed, appPR[template])
				}
				main := f.joined(t, sha, f.p, mustGit(t, f.work, "rev-parse", "main"))
				for file, text := range files {
					if got := f.at(t, main, file); got+"\n" != text {
						t.Errorf("main holds %s as %q, want what was merged", file, got)
					}
				}
				if got := f.at(t, main, "clusters/kit.yaml"); got != "umbrella: 1.4.1" {
					t.Errorf("main's kit is %q, want the cut's umbrella 1.4.1", got)
				}
				if got := f.pins(t); len(got) != 0 {
					t.Errorf("release/pending holds %v after the cut, want nothing", got)
				}
			})
		}
	}
}

// What main merged behind a cut is released by the next one, and only that.
func TestTheNextCutReleasesWhatMainMergedBehindTheLast(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	f.moveAt(t, &o, "guards", map[string]string{appDir + "/templates/app.yaml": "kind: ConfigMap\nmetadata: {name: two}\n"})
	first, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, f.work, "push", "--quiet", "origin", first+":refs/heads/rc/20261219T000000Z-"+first[:7])
	base := f.ref(t, "main")
	second := f.cutAt(t, "20261219T020000Z")
	if got := mustGit(t, f.work, "rev-parse", second+"^"); got != base {
		t.Errorf("the second cut sits on %s, want the join %s", got, base)
	}
	if got, want := strings.Join(f.reg.order, ", "), appDir+" 1.0.1, "+umbrellaDir+" 1.4.1, "+appDir+" 1.0.2, "+umbrellaDir+" 1.4.2"; got != want {
		t.Errorf("published %s, want %s", got, want)
	}
}

// A line both the cut and main changed: main's file stays, with the cut's value set in it.
func TestJoinSetsTheCutsValuesInAFileMainChangedToo(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	f.moveAt(t, &o, "guards", map[string]string{
		"clusters/kit.yaml":         "umbrella: 1.4.0\nadded: beside the version\n",
		umbrellaDir + "/Chart.yaml": "apiVersion: v2\nname: bp-catalyst-platform\ndescription: new\nversion: 1.4.0\n",
	})
	if _, err := cut(o); err != nil {
		t.Fatal(err)
	}
	main := f.ref(t, "main")
	if got := f.at(t, main, "clusters/kit.yaml"); got != "umbrella: 1.4.1\nadded: beside the version" {
		t.Errorf("main's kit is %q", got)
	}
	if got := f.at(t, main, umbrellaDir+"/Chart.yaml"); !strings.Contains(got, "description: new\nversion: 1.4.1") {
		t.Errorf("main's umbrella is %q", got)
	}
}

// A file main deleted while the cut ran stays deleted, and the cut lands.
func TestJoinLeavesOutAFileMainDeleted(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	o := f.options(t)
	o.fail = func(step string) error {
		if step == "guards" {
			mustGit(t, f.work, "rm", "--quiet", "clusters/kit.yaml")
			f.onMain(t, "drop the kit", nil)
		}
		return nil
	}
	if _, err := cut(o); err != nil {
		t.Fatal(err)
	}
	mustGit(t, f.work, "fetch", "--quiet", "origin")
	if got := mustGit(t, f.work, "ls-tree", "--name-only", f.ref(t, "main"), "clusters/kit.yaml"); got != "" {
		t.Errorf("main holds %s again", got)
	}
}

// Merges that each land in the seconds before a push are joined one after another, a bounded number
// of times.
func TestJoinIsRepeatedWhenMainOutrunsThePush(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		moves, pushes int
		lands         bool
	}{{3, 4, true}, {pushTries, pushTries, false}} {
		t.Run(fmt.Sprint(c.moves), func(t *testing.T) {
			f := cutFixture(t, appPR, "1.0.0")
			o := f.options(t)
			guards := guardLog(t, &o)
			var moves []map[string]string
			for i := range c.moves {
				moves = append(moves, map[string]string{"core/x.go": fmt.Sprintf("package x // %d\n", i)})
			}
			pushes := f.moveAt(t, &o, "push", moves...)
			sha, err := cut(o)
			if (err == nil) != c.lands {
				t.Fatalf("cut = %v, want it to land: %v", err, c.lands)
			}
			if *pushes != c.pushes || guards() != 1 {
				t.Errorf("%d pushes and %d runs of the guards, want %d and 1", *pushes, guards(), c.pushes)
			}
			if c.lands {
				f.joined(t, sha, f.p, mustGit(t, f.work, "rev-parse", "main"))
			}
		})
	}
}

// Two cuts never land from bases that do not know each other.
func TestJoinRefusesWhenAnotherCutLanded(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	o := f.signed(t)
	o.fail = func(step string) error {
		if step == "push" {
			mustGit(t, f.work, "commit", "--quiet", "--allow-empty", "-S", "-m", "chore(release): cut\n\nCandidate-Cut: 20261219T001000Z")
			mustGit(t, f.work, "push", "--quiet", "origin", "main")
		}
		return nil
	}
	if _, err := cut(o); err == nil || !strings.Contains(err.Error(), "landed on main after the base") {
		t.Errorf("cut = %v, want a refusal that names the other cut", err)
	}
}

// The push check (P4) passes the join of a signed cut, and only that.
func TestPushCheckJudgesAJoin(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	o := f.signed(t)
	f.moveAt(t, &o, "guards", map[string]string{"core/x.go": "package x\n"})
	sha, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	now := mustGit(t, f.work, "rev-parse", "main")
	main := f.joined(t, sha, f.p, now)
	wantReleaseWriter(t, f.work, main, "the join")
	g := gitRepo{dir: f.work}
	signers, err := readSigners(g, now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(signers) }()
	msg := mustGit(t, f.work, "log", "-1", "--format=%B", main)
	tree := main + "^{tree}"
	forged := func(args ...string) string {
		return mustGit(t, f.work, append([]string{"commit-tree", tree, "-p", now}, args...)...)
	}
	plain := mustGit(t, f.work, "commit-tree", tree, "-p", f.p, "-m", "a commit")
	for _, c := range []struct {
		name, commit string
		pass         bool
	}{
		{"the join", main, true},
		{"not signed", forged("-p", sha, "-m", msg), false},
		{"another second parent", forged("-S", "-p", plain, "-m", msg), false},
		{"no second parent", forged("-S", "-m", msg), false},
		{"the join of a commit that is no cut", forged("-S", "-p", plain, "-m", "join\n\n"+joinTrailer+": "+plain), false},
	} {
		v, err := judgeCommit(g, c.commit, signers, func(string) (int, string, error) { return 0, "no pull request", nil })
		if err != nil {
			t.Fatal(err)
		}
		if (v.refused == "") != c.pass {
			t.Errorf("%s: %+v, want pass %v", c.name, v, c.pass)
		}
	}
}

// directPinned is the image writer (release-cut hold) moving the kit's direct pin to tag, an image
// built from source, while the checkout is at main's head; the writer's commit on main.
func (f *fixture) directPinned(t *testing.T, tag, source string) string {
	t.Helper()
	writeFile(t, f.work, kitSync, directManifest(tag))
	var out, errb bytes.Buffer
	if got := run([]string{"hold", "-workflow", testWorkflow, "-repo", f.work, "-message", "deploy: sync " + tag + " [skip ci]", "-source", source, "--", kitSync}, &out, &errb); got != 0 {
		t.Fatalf("hold = %d\n%s", got, errb.String())
	}
	mustGit(t, f.work, "fetch", "--quiet", "origin", "main")
	mustGit(t, f.work, "reset", "--hard", "--quiet", "FETCH_HEAD")
	return mustGit(t, f.work, "rev-parse", "HEAD")
}

// A cut with a base holds the batch that was built and not what main merged after it; a direct pin
// of the batch, which its build wrote to main behind that merge, is in the cut.
func TestCutIsMadeFromTheGivenBase(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	f.onMain(t, "a manifest of the kit", map[string]string{kitSync: directManifest("1.0.0")})
	base := mustGit(t, f.work, "rev-parse", "main")
	f.onMain(t, "merged while the images were built", map[string]string{"core/x.go": "package x\n", "platform/late/x.yaml": "image: ghcr.io/openova-io/openova/late:9\n"})
	now := f.directPinned(t, "1.0.1", base)

	o := f.signed(t)
	o.base = base
	sha, err := cut(o)
	if err != nil {
		t.Fatal(err)
	}
	main := f.joined(t, sha, base, now)
	if got := mustGit(t, f.work, "ls-tree", "--name-only", sha, "core/x.go", "platform/late/x.yaml"); got != "" {
		t.Errorf("the cut holds %s, merged after its base", got)
	}
	if got := f.at(t, sha, kitSync); !strings.Contains(got, "sync:1.0.1") {
		t.Errorf("the cut's kit does not name the image built from the batch: %s", got)
	}
	if got := f.at(t, main, kitSync) + f.at(t, main, "core/x.go"); !strings.Contains(got, "sync:1.0.1") || !strings.Contains(got, "package x") {
		t.Errorf("main lost what it had: %s", got)
	}
}

// A base that is not on main, or that does not hold the newest candidate or cut, is refused before
// anything is written.
func TestCutRefusesABaseThatForgetsARelease(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	f.writer(t)
	aside := mustGit(t, f.work, "commit-tree", f.p+"^{tree}", "-p", f.c0, "-m", "never merged")
	first, err := cut(f.signed(t))
	if err != nil {
		t.Fatal(err)
	}
	order := len(f.reg.order)
	refused := func(name, base, want string) {
		t.Helper()
		o := f.signed(t)
		o.base = base
		if _, err := cut(o); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: cut = %v, want %q", name, err, want)
		}
	}
	refused("no commit", "nothing", "is not a commit")
	refused("not on main", aside, "is not on main")
	refused("before a cut without its candidate", f.p, "landed on main after the base")
	mustGit(t, f.work, "push", "--quiet", "origin", first+":refs/heads/rc/20261219T000000Z-"+first[:7])
	refused("before the newest candidate", f.p, "is on main and not in the base")
	if len(f.reg.order) != order {
		t.Errorf("a refused cut published %v", f.reg.order[order:])
	}
}

// A cut takes no image built from a commit its base does not contain, held or direct: the cut of
// batch 1 repeated by hand after batch 2 was built would publish the charts of the first with the
// images of the second. The same pins are cut from a base that holds their commit.
func TestCutRefusesAnImageBuiltAfterItsBase(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		pin  func(t *testing.T, f *fixture, batch2 string)
	}{
		{"a held pin", func(t *testing.T, f *fixture, _ string) {
			f.pushPending(t, "2.0.0", "2026-12-18T12:00:00Z")
		}},
		{"a direct pin", func(t *testing.T, f *fixture, batch2 string) { f.directPinned(t, "2.0.0", batch2) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := cutFixture(t, appPR, "1.0.0")
			f.writer(t)
			f.onMain(t, "a manifest of the kit", map[string]string{kitSync: directManifest("1.0.0")})
			base := mustGit(t, f.work, "rev-parse", "main")
			f.onMain(t, "batch 2", map[string]string{"core/x.go": "package x\n"})
			batch2 := mustGit(t, f.work, "rev-parse", "main")
			c.pin(t, f, batch2)
			held, main := len(f.pins(t)), f.ref(t, "main")

			o := f.signed(t)
			o.base = base
			_, err := cut(o)
			if want := "was built from " + short(batch2) + ", which the base " + short(base) + " does not contain"; err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("cut from the old base = %v, want %q", err, want)
			}
			if len(f.reg.order) != 0 || len(f.pins(t)) != held || f.ref(t, "main") != main {
				t.Errorf("the refused cut published %v, left %d of %d pins, main %s -> %s", f.reg.order, len(f.pins(t)), held, main, f.ref(t, "main"))
			}
			o = f.signed(t)
			o.base = batch2
			if _, err := cut(o); err != nil {
				t.Errorf("cut from the commit the image was built from: %v", err)
			}
		})
	}
}

// A pin that cannot name its source on main is refused as well, unless a newer one of its line does.
func TestCutRefusesAnImageOfNoKnownCommit(t *testing.T) {
	t.Parallel()
	f := cutFixture(t, appPR, "1.0.0")
	g := gitRepo{dir: f.work}
	at := func(source, when string) pin {
		return pin{Site: "a.yaml", Key: "tag:", Value: "tag: " + when, Source: source, Time: when}
	}
	for source, want := range map[string]string{"": "does not say which commit", strings.Repeat("d", 40): "does not contain"} {
		if err := builtFromBase(g, f.p, []pin{at(source, "2026-12-18T00:00:00Z")}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("source %q: %v, want %q", source, err, want)
		}
		if err := builtFromBase(g, f.p, []pin{at(source, "2026-12-18T00:00:00Z"), at(f.c0, "2026-12-18T00:01:00Z")}); err != nil {
			t.Errorf("source %q under a newer pin of the line: %v", source, err)
		}
	}
}
